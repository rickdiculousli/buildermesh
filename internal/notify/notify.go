// Package notify posts a notification to an ntfy URL over HTTP.
package notify

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"time"
)

const timeout = 10 * time.Second

// Headers are a notification's ntfy headers; empty ones are not sent.
type Headers struct {
	Title, Priority, Click, Actions string
}

// Title is a notification's title, status first so a phone reads it at a
// glance: `<emoji> <status> • <subject>` (`✅ Landed • demo-build-3: 2/2`).
// The emoji is in the text, not an ntfy tag, so any receiver of the POST shows it.
func Title(emoji, status, subject string) string {
	return emoji + " " + status + " • " + subject
}

// Target is where a notification goes: an ntfy URL with its topic.
type Target struct{ Ntfy string }

// Post POSTs body to t.Ntfy with the non-empty headers, within 10 s.
func (t Target) Post(ctx context.Context, h Headers, body string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.Ntfy, bytes.NewReader([]byte(body)))
	if err != nil {
		return err
	}
	for k, v := range map[string]string{"Title": h.Title, "Priority": h.Priority,
		"Click": h.Click, "Actions": h.Actions} {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("ntfy: %s", resp.Status)
	}
	return nil
}
