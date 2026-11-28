package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/migrate"
	"github.com/rickdiculousli/buildermesh/internal/plugin"
	"github.com/rickdiculousli/buildermesh/internal/selfupdate"
)

// userCacheDir and executable are config.CacheDir and os.Executable; tests
// point them into their temp dir.
var (
	userCacheDir = config.CacheDir
	executable   = os.Executable
)

const updateUsage = "usage: bmesh update [--repo R] [--latest] | update --notice | update --write-plugin"

// cmdUpdate builds what [update] track follows on the update repo's main
// (the newest release, or the code head) over this binary, as the daemon's
// [update] does, without a daemon; --latest goes to the code head this
// once. With no repo to build from it installs from the module's main.
// --notice prints the daemon's notice and nothing else. --write-plugin is
// what update runs on the new binary after the swap.
func (a *app) cmdUpdate(args []string) error {
	// Hidden v1->v2 upgrade bridge: v1's `bmesh update` invokes
	// `update --walk --before-swap` before swapping and `update --walk`
	// after swapping. Single-box v1 installs pass through so v2's
	// migrate.AutoImport upgrades them on the next serve start; multi-box
	// installs refuse so they cut over together.
	if slices.Contains(args, "--walk") {
		if slices.Contains(args, "--before-swap") {
			return a.checkV1UpgradeGate()
		}
		lines, err := plugin.EnsureEmbedded(context.Background(), plugin.Dir(config.StateDir()), buildVersion().String())
		for _, l := range lines {
			fmt.Fprintln(a.stdout, "plugin: "+l)
		}
		if err != nil {
			fmt.Fprintf(a.stderr, "bmesh: plugin: %v\n", err)
		}
		fmt.Fprintln(a.stdout, "v2 installed: restart bmesh serve to import your v1 config and repos automatically")
		return nil
	}
	fs := a.flags("update")
	repoFlag := fs.String("repo", "", "registry name of the repo to build from (default [update] repo)")
	latest := fs.Bool("latest", false, "go to main's code head this once, whatever [update] track says")
	notice := fs.Bool("notice", false, "print the daemon's notice (<state dir>/update.txt) and never touch the network")
	writeOnly := fs.Bool("write-plugin", false, "write the plugin this binary carries (what update runs on the new binary after the swap)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || (*notice || *writeOnly) && (*repoFlag != "" || *latest) || *notice && *writeOnly {
		return fail(exitUsage, updateUsage)
	}
	if *notice {
		if line := selfupdate.ReadNotice(config.StateDir()); line != "" {
			fmt.Fprintln(a.stdout, line)
		}
		return nil
	}
	if *writeOnly {
		lines, err := plugin.EnsureEmbedded(context.Background(), plugin.Dir(config.StateDir()), buildVersion().String())
		for _, l := range lines {
			fmt.Fprintln(a.stdout, "plugin: "+l)
		}
		return err
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	track := a.cfg.Update.Track
	if *latest {
		track = selfupdate.TrackLatest
	}
	exe, err := executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	src, unlock, err := a.updateSource(*repoFlag)
	if err != nil {
		return err
	}
	defer unlock()
	t, err := selfupdate.Follow(src.dir, src.ref, track, src.code)
	if err != nil {
		return err
	}
	install := func(gate selfupdate.Gate) error {
		return selfupdate.Install(context.Background(), src.dir, exe, t.Commit, gate)
	}
	if src.module != "" {
		// No registry row: go install it from the module's main, whose
		// tags the bare repo has, so a target without this binary's
		// revision is refused as a row's is.
		install = func(gate selfupdate.Gate) error {
			return selfupdate.InstallModule(context.Background(), src.dir, src.module, exe, t, gate)
		}
	}
	return a.updateTo(exe, src.dir, src.name, t, install)
}

// updateTo compares this binary with t in dir and runs install when it is
// behind (or of unknown commit, a tag dir doesn't know included), printing
// `<old> -> <new>` (selfupdate.Label); the binary that is t prints `up to
// date`, one with t in its history `ahead of <t>, up to date`, and one t
// doesn't contain is refused. The build is gated by its own `config check`,
// which keeps this binary when it fails; after the swap the new binary
// writes the plugin it carries (`update --write-plugin`). It holds
// <state dir>/update.lock throughout, so the daemon never restarts onto
// the binary mid-swap.
func (a *app) updateTo(exe, dir, from string, t selfupdate.Target, install func(selfupdate.Gate) error) error {
	unlock, err := selfupdate.LockUpdate(config.StateDir())
	if err != nil {
		return err
	}
	defer unlock()
	tagged := buildVersion().Own()
	own := selfupdate.OwnCommit(dir, tagged)
	label := selfupdate.Label(dir, own)
	if own == "" && tagged != "" {
		label = tagged
	}
	stand := selfupdate.Stand(dir, own, t.Commit)
	if stand == selfupdate.Apart && own != "" {
		return fail(exitRefused, "%s's main (%s) does not contain this binary's %s; left alone", from,
			selfupdate.Label(dir, t.Commit), label)
	}
	if stand == selfupdate.Current || stand == selfupdate.Ahead {
		if stand == selfupdate.Current {
			fmt.Fprintln(a.stdout, "up to date")
		} else {
			fmt.Fprintf(a.stdout, "ahead of %s, up to date\n", selfupdate.Label(dir, t.Commit))
		}
		return clearNotice()
	}
	gate := func(built string) error {
		if err := a.runNew(built, io.Discard, "serve", "--check"); err != nil {
			return fail(exitRefused, "keeping this binary")
		}
		return nil
	}
	var refused *selfupdate.Refused
	if err := install(gate); errors.As(err, &refused) {
		return fail(exitRefused, "update: %v", err)
	} else if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s -> %s\n", label, selfupdate.Label(dir, t.Commit))
	if err := a.runNew(exe, a.stdout, "update", "--write-plugin"); err != nil {
		// The swap stands; the daemon writes the plugin at its restart.
		fmt.Fprintf(a.stderr, "bmesh: write the plugin: %v\n", err)
	}
	a.restartLine(dir, t.Commit)
	return clearNotice()
}

// runNew runs bin (the binary being installed) with this config and args,
// its stdout to stdout, its stdin and stderr through this process's.
func (a *app) runNew(bin string, stdout io.Writer, args ...string) error {
	pre := []string{}
	if a.configPath != "" {
		pre = append(pre, "--config", a.configPath)
	}
	cmd := exec.Command(bin, append(pre, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.stdin, stdout, a.stderr
	return cmd.Run()
}

// clearNotice removes the daemon's notice once this box's binary is
// current, so the next session opens without it.
func clearNotice() error { return selfupdate.WriteNotice(config.StateDir(), "") }

// updateSrc is where update reads main.
type updateSrc struct {
	name   string // the registry row, or the module
	dir    string // its main checkout, or the bare upstream repo
	ref    string // main there
	module string // set when dir is the module's upstream
	code   []string
}

// checkV1UpgradeGate lets a single-box v1 install cross into v2 through
// v1's `bmesh update` or daemon auto-update, while refusing a multi-box
// mesh so its boxes cut over together.
func (a *app) checkV1UpgradeGate() error {
	multi, err := migrate.MultiBox(a.configFile(), stateDir())
	if err != nil {
		return fail(exitConfig, "config check failed: %v", err)
	}
	if multi {
		return fail(exitRefused, "v1 -> v2 on a multi-box mesh needs a coordinated cutover (stop every box, swap binaries, start the hub first); keeping the v1 binary")
	}
	return nil
}

// updateSource is where update reads main: repo's registry row (default
// [update] repo, else the row this binary's module is from), its
// bmesh-owned main checkout, else the module's main fetched into the bare
// upstream repo; locked until unlock.
func (a *app) updateSource(repo string) (src updateSrc, unlock func(), err error) {
	if err := a.loadConfig(); err != nil {
		return src, nil, err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	name := repo
	if name == "" {
		name = a.cfg.Update.Repo
	}
	if name == "" {
		name = a.ownRepo(ctx)
	}
	if name == "" {
		module := buildModule()
		if module == "" {
			return src, nil, fail(exitRefused, "no repo to update from: pass --repo or set [update] repo")
		}
		cache, err := userCacheDir()
		if err != nil {
			return src, nil, fmt.Errorf("no cache dir for %s's main: %w", module, err)
		}
		src = updateSrc{name: module, dir: selfupdate.UpstreamDir(cache), ref: "refs/heads/main", module: module}
		if _, unlock, err = selfupdate.FetchUpstream(src.dir, module); err != nil {
			return src, nil, fmt.Errorf("read %s's main: %w", module, err)
		}
		return src, unlock, nil
	}
	row, err := a.repo(ctx, name)
	if err != nil {
		return src, nil, err
	}
	repoPath := repoDir(row)
	clones := ""
	if cache, err := userCacheDir(); err == nil {
		clones = filepath.Join(cache, "bmesh", "update")
	} else if a.cfg.Runner.Checkouts == "" {
		return src, nil, fmt.Errorf("no checkouts root and no cache dir: %w", err)
	}
	dir, unlock, err := selfupdate.MainCheckout(repoPath, a.cfg.Expand(a.cfg.Runner.Checkouts), clones, name)
	if err != nil {
		return src, nil, err
	}
	return updateSrc{name: name, dir: dir, ref: "HEAD", code: codePaths(row, a.cfg.Spec.Glob)}, unlock, nil
}
