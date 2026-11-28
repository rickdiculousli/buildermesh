package plugin

import (
	"context"
	"errors"
	"fmt"
)

// EnsureEmbedded writes the plugin this binary carries to dir (an atomic
// swap) and points every harness on the box at it: Claude Code, Codex and
// Antigravity, whichever are present. Each install is a no-op once the
// harness reads the dir at its version.
func EnsureEmbedded(ctx context.Context, dir, label string) ([]string, error) {
	wrote, err := Ensure(dir, label)
	if err != nil {
		return nil, err
	}
	var lines []string
	if wrote {
		lines = append(lines, fmt.Sprintf("wrote %s (%s)", dir, label))
	}
	var errs []error
	add := func(what string, l []string, err error) {
		lines = append(lines, l...)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
		}
	}
	if ClaudeCommand() != nil {
		l, err := Install(ctx, dir)
		add("claude", l, err)
	}
	if CodexCommand() != nil {
		l, err := InstallCodex(ctx, dir)
		add("codex", l, err)
	}
	if AntigravityAvailable() {
		l, err := InstallAntigravity(dir)
		add("antigravity", l, err)
	}
	return lines, errors.Join(errs...)
}
