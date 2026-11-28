package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/hubclient"
)

func (a *app) cmdLease(args []string) error {
	return a.sub("lease", args, map[string]func([]string) error{
		"acquire": a.leaseAcquire, "renew": a.leaseRenew, "release": a.leaseRelease,
		"force-release": a.leaseForce, "run": a.leaseRun,
	})
}

// leaseArgs parses a lease command: its slot, and --ttl.
func (a *app) leaseArgs(name string, args []string) (slot string, ttl time.Duration, rest []string, c *hubclient.Client, err error) {
	fs := a.flags("lease " + name)
	t := fs.Duration("ttl", 10*time.Minute, "how long the lease lasts unless renewed (at most 30m)")
	pos, err := parse(fs, args)
	if err != nil {
		return "", 0, nil, nil, err
	}
	if len(pos) < 1 {
		return "", 0, nil, nil, fail(exitUsage, "usage: bmesh lease %s <slot> [--ttl D]", name)
	}
	if err := a.loadConfig(); err != nil {
		return "", 0, nil, nil, err
	}
	if c, err = a.hub(); err != nil {
		return "", 0, nil, nil, err
	}
	return pos[0], *t, pos[1:], c, nil
}

func (a *app) leaseAcquire(args []string) error {
	slot, ttl, _, c, err := a.leaseArgs("acquire", args)
	if err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	l, err := c.AcquireLease(ctx, slot, ttl)
	if errors.Is(err, hubclient.ErrLeaseHeld) {
		return fail(exitRefused, "%s is held: %v", slot, err)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s held by %s until %s\n", slot, l.Holder, l.ExpiresAt.UTC().Format(time.RFC3339))
	return nil
}

func (a *app) leaseRenew(args []string) error {
	slot, ttl, _, c, err := a.leaseArgs("renew", args)
	if err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	l, err := c.RenewLease(ctx, slot, ttl)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s held until %s\n", slot, l.ExpiresAt.UTC().Format(time.RFC3339))
	return nil
}

func (a *app) leaseRelease(args []string) error {
	slot, _, _, c, err := a.leaseArgs("release", args)
	if err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	if err := c.ReleaseLease(ctx, slot); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s released\n", slot)
	return nil
}

func (a *app) leaseForce(args []string) error {
	slot, _, _, _, err := a.leaseArgs("force-release", args)
	if err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, err := a.hub()
	if err != nil {
		return err
	}
	if err := c.ForceReleaseLease(ctx, slot); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s freed\n", slot)
	return nil
}

// leaseRun holds slot while a command runs, renewing it, and exits with
// the command's code.
func (a *app) leaseRun(args []string) error {
	slot, ttl, cmdArgs, c, err := a.leaseArgs("run", args)
	if err != nil {
		return err
	}
	if len(cmdArgs) == 0 {
		return fail(exitUsage, "usage: bmesh lease run <slot> [--ttl D] -- <cmd...>")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	for {
		_, err := c.AcquireLease(ctx, slot, ttl)
		if err == nil {
			break
		}
		if !errors.Is(err, hubclient.ErrLeaseHeld) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	work, stopRenew := renewEvery(ctx, c, slot, ttl)
	defer func() { stopRenew(); c.ReleaseLease(context.WithoutCancel(ctx), slot) }()
	cmd := exec.CommandContext(work, cmdArgs[0], cmdArgs[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.stdin, a.stdout, a.stderr
	err = cmd.Run()
	if cause := context.Cause(work); err != nil && errors.Is(cause, errLeaseLost) {
		return fail(exitRefused, "refused: %v; the command was stopped", cause)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return fail(ee.ExitCode(), "")
	}
	return err
}
