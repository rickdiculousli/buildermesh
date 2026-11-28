package web

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/usage"
)

// quotaOK is one reading in the quota command's output format.
const quotaOK = `[{"reading":{"provider":"claude","five_hour":42.5,"week":17,` +
	`"five_reset":"2026-10-15T10:59:59.986712+00:00","week_reset":"2026-10-20T08:00:00+02:00"}}]`

func TestQuotaKeepsLastReadingOnError(t *testing.T) {
	ctx := context.Background()
	counter := filepath.Join(t.TempDir(), "runs")
	// Succeeds on the first run, exits 1 after.
	cmd := `n=$(cat ` + counter + ` 2>/dev/null || echo 0); echo $((n+1)) > ` + counter + `; ` +
		`[ "$n" -eq 0 ] || exit 1; echo '` + quotaOK + `'`
	runs := func() string {
		b, _ := os.ReadFile(counter)
		return strings.TrimSpace(string(b))
	}
	start := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	q := &Quota{Command: cmd}
	want := usage.QuotaReading{Provider: "claude", FiveHour: new(42.5), Week: 17, FiveReset: "2026-10-15T10:59:59Z",
		WeekReset: "2026-10-20T06:00:00Z", ReadAt: "2026-10-15T09:00:00Z"}
	if got := q.Get(ctx, start); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("first reading %+v", got)
	}
	// inside 5 minutes: no run
	if got := q.Get(ctx, start.Add(time.Minute)); runs() != "1" || len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("cached reading %+v, runs %s", got, runs())
	}
	// the command fails: the good reading stays
	if got := q.Get(ctx, start.Add(6*time.Minute)); runs() != "2" || len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("reading after a failure %+v, runs %s", got, runs())
	}
	// the failure counts as a poll: no run yet
	if got := q.Get(ctx, start.Add(8*time.Minute)); runs() != "2" || len(got) != 1 || got[0].ReadAt != want.ReadAt {
		t.Fatalf("reading %+v, runs %s", got, runs())
	}
}

func TestQuotaWithoutCommandOrGoodRun(t *testing.T) {
	ctx := context.Background()
	if got := (&Quota{}).Get(ctx, time.Now()); got == nil || len(got) != 0 {
		t.Fatalf("no command: %#v", got)
	}
	q := &Quota{Command: "exit 1"}
	if got := q.Get(ctx, time.Now()); got == nil || len(got) != 0 {
		t.Fatalf("failing command with no good run: %#v", got)
	}
	q = &Quota{Command: "echo not json"}
	if got := q.Get(ctx, time.Now()); len(got) != 0 {
		t.Fatalf("bad json: %#v", got)
	}
}

// A dropped request does not spend the slot, and a caller arriving while the
// command runs gets the last good readings without starting another run.
func TestQuotaRunIsDetachedAndUnlocked(t *testing.T) {
	dir := t.TempDir()
	counter, gate := filepath.Join(dir, "runs"), filepath.Join(dir, "gate")
	cmd := `n=$(cat ` + counter + ` 2>/dev/null || echo 0); echo $((n+1)) > ` + counter + `; ` +
		`while [ ! -e ` + gate + ` ]; do sleep 0.05; done; echo '` + quotaOK + `'`
	q := &Quota{Command: cmd}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the request is already gone
	now := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	done := make(chan []usage.QuotaReading, 1)
	go func() { done <- q.Get(ctx, now) }()
	for i := 0; ; i++ {
		if _, err := os.Stat(counter); err == nil {
			break
		}
		if i > 200 {
			t.Fatal("command did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := make(chan []usage.QuotaReading, 1)
	go func() { got <- q.Get(context.Background(), now.Add(time.Second)) }()
	select {
	case rs := <-got:
		if len(rs) != 0 {
			t.Fatalf("mid-run caller %+v", rs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a caller waited on the running command")
	}
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if rs := <-done; len(rs) != 1 || rs[0].ReadAt != "2026-10-15T09:00:00Z" {
		t.Fatalf("cancelled request's run %+v", rs)
	}
	if b, _ := os.ReadFile(counter); strings.TrimSpace(string(b)) != "1" {
		t.Fatalf("runs %q", b)
	}
}

// A good run's readings go to bm-usage; a failed run publishes nothing, and
// a host that is no subject token never publishes.
func TestQuotaPublishesGoodRuns(t *testing.T) {
	ctx, c := connect(t)
	counter := filepath.Join(t.TempDir(), "runs")
	cmd := `n=$(cat ` + counter + ` 2>/dev/null || echo 0); echo $((n+1)) > ` + counter + `; ` +
		`[ "$n" -eq 0 ] || exit 1; echo '` + quotaOK + `'`
	start := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	q := &Quota{Command: cmd, Client: c, Host: "box"}
	q.Get(ctx, start)
	q.Get(ctx, start.Add(6*time.Minute))
	(&Quota{Command: `echo '` + quotaOK + `'`, Client: c, Host: "a.b"}).Get(ctx, start.Add(time.Minute))
	rs, err := usage.ReadQuota(ctx, c, start.Add(-time.Hour))
	want := usage.QuotaReading{Provider: "claude", FiveHour: new(42.5), Week: 17, FiveReset: "2026-10-15T10:59:59Z",
		WeekReset: "2026-10-20T06:00:00Z", ReadAt: "2026-10-15T09:00:00Z"}
	if err != nil || len(rs) != 1 || !reflect.DeepEqual(rs[0], want) {
		t.Fatalf("published %+v, %v", rs, err)
	}
}

// A plan with no five-hour window reads null, not 0, on the strip and the stream.
func TestQuotaNoFiveHourWindow(t *testing.T) {
	ctx, c := connect(t)
	cmd := `echo '[{"reading":{"provider":"claude","five_hour":null,"week":17,"five_reset":null,"week_reset":"2026-10-20T06:00:00Z"}}]'`
	start := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	got := (&Quota{Command: cmd, Client: c, Host: "box"}).Get(ctx, start)
	if len(got) != 1 || got[0].FiveHour != nil || got[0].FiveReset != "" || got[0].Week != 17 {
		t.Fatalf("strip %+v", got)
	}
	b, err := json.Marshal(got[0])
	if err != nil || !strings.Contains(string(b), `"five_hour":null`) {
		t.Fatalf("strip JSON %s, %v", b, err)
	}
	rs, err := usage.ReadQuota(ctx, c, start.Add(-time.Hour))
	if err != nil || len(rs) != 1 || rs[0].FiveHour != nil {
		t.Fatalf("published %+v, %v", rs, err)
	}
}
