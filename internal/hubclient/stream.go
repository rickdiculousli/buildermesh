package hubclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// handlerError carries the handler's own error out of a stream.
type handlerError struct{ err error }

func (h handlerError) Error() string { return h.err.Error() }

// maxFrame bounds one SSE line (an event's JSON).
const maxFrame = 16 << 20

// Subscribe follows the hub's event log from after afterSeq (or from the
// current tail when afterSeq < 0, skipping historical replay), calling handle
// with each event once, in seq order. A dropped or silent stream is
// reconnected with exponential backoff from the last seq handle took, so
// nothing is missed or repeated. It returns ctx's error when ctx ends,
// handle's error when handle fails (that event is offered again on the next
// Subscribe from the same seq), or the hub's refusal when it answers 4xx;
// except that a box-signed stream retries a 401 with the backoff, as a
// laptop waking with a skewed clock or a full replay cache recovers.
// When afterSeq is past the hub's log (its database was recreated), handle
// first gets a hub.StreamReset event with Seq 0, then the log from its start.
func (c *Client) Subscribe(ctx context.Context, afterSeq int64, handle func(store.Event) error) error {
	minB, maxB := c.MinBackoff, c.MaxBackoff
	if minB <= 0 {
		minB = 250 * time.Millisecond
	}
	if maxB < minB {
		maxB = max(minB, 30*time.Second)
	}
	last, backoff := afterSeq, minB
	for {
		connected, boxSigned, err := c.streamOnce(ctx, &last, handle)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var he handlerError
		if errors.As(err, &he) {
			return he.err
		}
		var ae *Error
		if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 && ae.Status != http.StatusTooManyRequests &&
			!(ae.Status == http.StatusUnauthorized && boxSigned) {
			return err
		}
		if connected {
			backoff = minB
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		backoff = min(backoff*2, maxB)
	}
}

// streamOnce reads one connection until it ends; connected is whether the
// hub accepted it, boxSigned whether c.Auth signed it with a box key.
func (c *Client) streamOnce(ctx context.Context, last *int64, handle func(store.Event) error) (connected, boxSigned bool, err error) {
	idle := c.IdleTimeout
	if idle <= 0 {
		idle = 60 * time.Second
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	q := url.Values{}
	if *last < 0 {
		q.Set("tail", "1")
	} else {
		q.Set("after_seq", strconv.FormatInt(*last, 10))
	}
	req, err := c.request(ctx, "GET", "/v1/stream", q, nil, true)
	if err != nil {
		return false, false, err
	}
	boxSigned = req.Header.Get(auth.HeaderSignature) != ""
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return false, boxSigned, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return false, boxSigned, apiError(resp.StatusCode, data)
	}
	// A stream silent past idle (a sleeping laptop, a dead route) is dropped.
	timer := time.AfterFunc(idle, cancel)
	defer timer.Stop()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), maxFrame)
	var data strings.Builder
	for sc.Scan() {
		timer.Reset(idle)
		line := sc.Text()
		if line == "" {
			if data.Len() > 0 {
				if err := dispatch(data.String(), last, handle); err != nil {
					return true, boxSigned, err
				}
			}
			data.Reset()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		if field == "data" {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(value, " "))
		}
	}
	if err := sc.Err(); err != nil {
		return true, boxSigned, err
	}
	return true, boxSigned, io.ErrUnexpectedEOF
}

func dispatch(data string, last *int64, handle func(store.Event) error) error {
	var e store.Event
	if err := json.Unmarshal([]byte(data), &e); err != nil {
		return fmt.Errorf("hub stream: bad event: %w", err)
	}
	if e.Seq == 0 && e.Kind == hub.StreamReset {
		if err := handle(e); err != nil {
			return handlerError{err}
		}
		*last = 0
		return nil
	}
	if e.Seq <= *last {
		return nil
	}
	if err := handle(e); err != nil {
		return handlerError{err}
	}
	*last = e.Seq
	return nil
}
