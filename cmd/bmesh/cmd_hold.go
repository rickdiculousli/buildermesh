package main

import (
	"fmt"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
)

// cmdHold puts a lead hold on path: land refuses it (gate land), or it
// stops at its next inbox read (gate now); the lead hears why.
func (a *app) cmdHold(args []string) error {
	fs := a.flags("hold")
	gate := fs.String("gate", "land", "land: refuse its landing; now: stop at its next inbox read")
	text := fs.String("text", "", "why, as the lead reads it")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || *text == "" || *gate != "land" && *gate != "now" {
		return fail(exitUsage, "usage: bmesh hold <path> [--gate land|now] --text T")
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, err := a.hub()
	if err != nil {
		return err
	}
	n, err := c.GetNode(ctx, pos[0])
	if err != nil {
		return err
	}
	if n.Role != auth.RoleLead {
		return fail(exitRefused, "refused: %s is a %s; only a lead is held", n.Path, n.Role)
	}
	if err := c.Hold(ctx, n.Path, *gate, *text); err != nil {
		return err
	}
	body := fmt.Sprintf("held at %s: %s. Run bmesh node event progress --text \"held\" and end your turn; bmesh release wakes you.", *gate, *text)
	if _, err := c.Send(ctx, n.Path, hub.InboxRequest{Kind: "message", Body: body}); err != nil {
		fmt.Fprintf(a.stderr, "bmesh: %s is held, but the hold message failed: %v\n", n.Path, err)
	}
	fmt.Fprintf(a.stdout, "held %s at %s\n", n.Path, *gate)
	return nil
}

// cmdRelease lifts a lead's hold and wakes it with a release message.
func (a *app) cmdRelease(args []string) error {
	fs := a.flags("release")
	text := fs.String("text", "", "what the lead reads with the release")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fail(exitUsage, "usage: bmesh release <path> [--text T]")
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, err := a.hub()
	if err != nil {
		return err
	}
	n, err := c.GetNode(ctx, pos[0])
	if err != nil {
		return err
	}
	if n.HoldGate == "" {
		fmt.Fprintf(a.stdout, "%s: not held\n", n.Path)
		return nil
	}
	if err := c.Release(ctx, n.Path); err != nil {
		return err
	}
	body := "released" + prefixed(": ", *text)
	if _, err := c.Send(ctx, n.Path, hub.InboxRequest{Kind: "release", Body: body}); err != nil {
		fmt.Fprintf(a.stderr, "bmesh: %s is released, but the release message failed: %v\n", n.Path, err)
	}
	fmt.Fprintf(a.stdout, "released %s\n", n.Path)
	return nil
}
