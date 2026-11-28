// Package hub is v2's control plane: the HTTP/JSON API over internal/store,
// every request authenticated and authorised through internal/auth, one SSE
// stream replaying and following the event log, and an OpenMetrics page.
package hub

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// Config is a hub's settings. Only Store is required.
type Config struct {
	Store *store.Store

	// HubKey is the hub's public key, handed to each box that joins.
	HubKey ed25519.PublicKey

	// LocalToken, when set, accepts loopback requests carrying it as the
	// operator acting on LocalBox (single-box mode). It is refused once the
	// hub serves several boxes: MultiBox set, Listen not loopback, or more
	// than one box joined.
	LocalToken string
	LocalBox   string
	MultiBox   bool

	// Listen is ListenAndServe's "host:port"; plain HTTP only on loopback or
	// Tailscale addresses unless TLSCert and TLSKey are set.
	Listen           string
	TLSCert, TLSKey  string
	AllowedHosts     []string // Host headers accepted besides loopback and Listen's host
	Now              func() time.Time
	OfflineAfter     time.Duration // a box unseen this long is marked offline; default 90 s
	SweepEvery       time.Duration // default 15 s
	PruneEvery       time.Duration // default 1 h
	Retention        *store.RetentionPolicy
	KeepAlive        time.Duration // SSE ping interval; default 15 s
	MaxBodyBytes     int64         // default 8 MiB
	StaleAfter       time.Duration // a running job unheartbeated this long is reclaimed; default 5 min, at least 1 min
	Logf             func(format string, a ...any)
	DefaultInviteTTL time.Duration // default 1 h
}

// Server is a hub. Make one with New.
type Server struct {
	cfg      Config
	st       *store.Store
	verifier *auth.Verifier
	keys     auth.BoxKeys
	mux      *http.ServeMux
	handler  http.Handler
	bc       broadcaster

	mu      sync.Mutex
	invites map[string]*auth.Invite // by box name

	// boxMu makes the hub the one writer of box rows: the store's upsert
	// rewrites a whole row, so a sweep racing a revoke would bring the box
	// back, and one racing a heartbeat would lose it.
	boxMu sync.Mutex
}

// New is a hub over cfg.Store.
func New(cfg Config) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("hub: no store")
	}
	if cfg.LocalToken != "" && !auth.ValidBoxName(cfg.LocalBox) {
		return nil, fmt.Errorf("hub: local token needs a valid local box name, not %q", cfg.LocalBox)
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&cfg.OfflineAfter, 90*time.Second)
	def(&cfg.SweepEvery, 15*time.Second)
	def(&cfg.PruneEvery, time.Hour)
	def(&cfg.KeepAlive, 15*time.Second)
	def(&cfg.DefaultInviteTTL, time.Hour)
	def(&cfg.StaleAfter, 5*time.Minute)
	cfg.StaleAfter = max(cfg.StaleAfter, minStaleAfter)
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 8 << 20
	}
	if cfg.Retention == nil {
		r := store.DefaultRetention
		cfg.Retention = &r
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	s := &Server{cfg: cfg, st: cfg.Store, mux: http.NewServeMux(), invites: map[string]*auth.Invite{}}
	s.keys = auth.BoxKeysFunc(func(box string) (ed25519.PublicKey, string, bool) {
		b, err := s.st.GetBox(context.Background(), box)
		if err != nil {
			return nil, "", false
		}
		return ed25519.PublicKey(b.Pubkey), b.Role, true
	})
	s.verifier = auth.NewVerifier(s.keys)
	s.verifier.Now = s.now
	s.verifier.ApprovalKey = func(box string) (ed25519.PublicKey, bool) {
		b, err := s.st.GetBox(context.Background(), box)
		return ed25519.PublicKey(b.ApprovalPubkey), err == nil && len(b.ApprovalPubkey) > 0
	}
	s.bc.subs = map[chan struct{}]struct{}{}
	s.routes()
	hosts := append([]string(nil), cfg.AllowedHosts...)
	if h, _, err := net.SplitHostPort(cfg.Listen); err == nil && h != "" {
		hosts = append(hosts, h)
	}
	s.handler = auth.HostAllowlistMiddleware(hosts, s.mux)
	return s, nil
}

func (s *Server) now() time.Time {
	if s.cfg.Now != nil {
		return s.cfg.Now()
	}
	return time.Now()
}

// Handler serves the whole API behind the Host allowlist.
func (s *Server) Handler() http.Handler { return s.handler }

// ListenAndServe checks cfg.Listen, serves on it and runs the maintenance
// loop until ctx ends, then shuts down.
func (s *Server) ListenAndServe(ctx context.Context) error {
	tls := s.cfg.TLSCert != "" && s.cfg.TLSKey != ""
	if err := auth.ValidateBindAddr(s.cfg.Listen, tls); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	// No WriteTimeout: the SSE stream is one long write.
	srv := &http.Server{Handler: s.handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	go func() {
		<-ctx.Done()
		sctx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		srv.Shutdown(sctx)
	}()
	if tls {
		err = srv.ServeTLS(ln, s.cfg.TLSCert, s.cfg.TLSKey)
	} else {
		err = srv.Serve(ln)
	}
	cancel()
	<-done
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Run is the maintenance loop, until ctx ends: every SweepEvery it marks
// boxes unseen for OfflineAfter offline, and every PruneEvery it prunes
// rows past their retention.
func (s *Server) Run(ctx context.Context) {
	sweep := time.NewTicker(s.cfg.SweepEvery)
	defer sweep.Stop()
	prune := time.NewTicker(s.cfg.PruneEvery)
	defer prune.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sweep.C:
			if err := s.sweepOffline(ctx); err != nil && ctx.Err() == nil {
				s.cfg.Logf("hub: offline sweep: %v", err)
			}
		case <-prune.C:
			if _, err := s.st.PruneRetention(ctx, *s.cfg.Retention); err != nil && ctx.Err() == nil {
				s.cfg.Logf("hub: retention prune: %v", err)
			}
		}
	}
}

// sweepOffline marks online boxes unseen for OfflineAfter offline.
func (s *Server) sweepOffline(ctx context.Context) error {
	boxes, err := s.st.ListBoxes(ctx)
	if err != nil {
		return err
	}
	for _, b := range boxes {
		if !b.Online {
			continue
		}
		swept, err := s.markOffline(ctx, b.Name)
		if err != nil {
			return err
		}
		if swept {
			if err := s.emit(ctx, "hub", "box.offline", "", map[string]any{"box": b.Name}); err != nil {
				return err
			}
		}
	}
	return nil
}

// markOffline marks box offline if it is still online and stale, rereading
// it under boxMu so a revoke or heartbeat since the list stands.
func (s *Server) markOffline(ctx context.Context, name string) (bool, error) {
	s.boxMu.Lock()
	defer s.boxMu.Unlock()
	b, err := s.st.GetBox(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil || !b.Online || !b.LastSeen.Before(s.now().Add(-s.cfg.OfflineAfter)) {
		return false, err
	}
	b.Online = false
	return true, s.st.UpsertBox(ctx, b)
}
