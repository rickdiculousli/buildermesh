// Command bmesh is the buildermesh CLI: it sets a box up, runs its daemon
// and hub (serve), dispatches and lands work, and is how agent sessions
// report to the hub.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/gitwork"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
)

// Exit codes.
const (
	exitOK      = 0
	exitError   = 1
	exitUsage   = 2
	exitRefused = 3
	exitTimeout = 5
	exitConfig  = 78 // EX_CONFIG: serve refused this box's config; its units don't restart on it
)

const usageText = `usage: bmesh [--config FILE] [--node PATH] [--json] <command> [args]

--config, --node and --json are accepted before or after the command; --version is version.

setup and run:
  init [--hub URL --invite CODE] [--role admin|worker|secure] [--name N] [--runner t3|claude] [--service] [--force] [--no-repo]
                                  set this box up: config.toml, its box key, and the repo it runs in on the
                                  registry; with --hub, join that hub with a one-time invite code (an approval
                                  key in the Keychain on an admin or secure box); --service writes the unit
                                  that runs bmesh serve (systemd, launchd, or the schtasks lines on Windows)
  serve [--hub] [--listen ADDR] [--console-listen ADDR] [--check] [--restart [--detach]]
                                  run this box's daemon, and the hub on [hub] listen when this box is the
                                  hub (one box, or --hub); the console on a loopback listener; imports a v1
                                  box on its first start; --check validates the config (exit 0 or 78);
                                  --restart runs serve as a child, started again after each exit but 78
  update [--latest] [--notice] [--write-plugin]
                                  build what [update] track follows over this binary; --notice prints the
                                  daemon's behind-main notice; --write-plugin writes the embedded plugin
  t3 login [--status] [--server URL] [--callback-port N] [--timeout D]
                                  sign bmesh in to this box's T3 (t3-token.json beside the config)
  version | help [command]

visibility:
  status [path] [--all] [--json]  the mesh: leads and their trees, boxes (online, CPU/RAM/disk, version, T3
                                  sign-in), approvals waiting, open operator steps, uncloned repos, plugin and
                                  scaffold drift; with a path, that node's state, inbox and recent events

workflow:
  ideate <repo> [--idea] [--model M] [--effort E] [--context T|-] [--force]
                                  run a proposal round on the repo's host (another box's through the hub)
  spec list|next-id|set|template|steps|verified|rulings ...
                                  the repo's specs (see bmesh help spec)
  build <repo> <NNN>... [--model M] [--effort E] [--family F] [--hold land|now] [--context T|-] [--force]
                                  start a lead per spec on the repo's host (another box's through the hub)
  land [--sync] [--cancel] [--spec NNN] [--size XS|S|M|L] [--text "<done line>"]
                                  a lead hands its landing to its box's daemon; --cancel withdraws it;
                                  --sync lands this worktree's branch here and now
  hold <path> [--gate land|now] --text T
                                  hold a lead: land refuses it (now: stop at its next inbox read)
  release <path> [--text T]       lift a lead's hold and wake it
  fix [--repo R] [--model M] [--effort E]
                                  start the fixer on the repo's pending feedback

fleet:
  repo list|show|add|edit|remove|import|export|sync|scaffold|prune|release ...
                                  the hub's repo registry and what acts on its checkouts
  box list|here|notes|invite|approve|deny|revoke ...
                                  the boxes on the mesh and the approvals waiting on this one

agent plumbing:
  node whoami|event|send|inbox|wait|stop|forget|executor|feedback|context|usage|setup ...
                                  what a session reports and reads, as its node
  routine list|status|run|queue|wait|result ...
                                  the repo's routine kinds: run inline, queue fresh, recorded results
  lease acquire|renew|release|force-release|run ...
                                  hub-clock mutex leases
`

// helpTopics are the per-command usage lines `help <command>` prints.
var helpTopics = map[string]string{
	"spec": `  spec list [--repo R] [--status S] [--json]
  spec next-id [--repo R] [--count N]
  spec set --id NNN[,NNN] --status S [--repo R] [--from A,B] [--field K=V]... [--land]
  spec template [--repo R]
  spec steps [NNN] [--repo R] [--tick N,N [--note W]]
  spec verified [--commit C]
  spec rulings
`,
	"repo": `  repo list [--json] | repo show <name> [--json]
  repo add <name> --path P [--mode M] [--remote U] [--host B] [--key value]...
  repo edit <name> [--path P] [--mode M] [--remote U] [--host B] [--key value]...
  repo remove <name>
  repo import <repos.toml> | repo export
  repo sync [<name>] [--dry-run]
  repo scaffold <name> [--check]
  repo prune [<name>] [--apply]
  repo release <name> [--minor|--patch] [--dry-run]
`,
	"box": `  box list [--json] | box here | box notes [<box>] [--json]
  box invite <name> [--role worker|secure|admin] [--ttl D]
  box approve [<id>] | box deny [<id>]
  box revoke <name>
`,
	"node": `  node whoami
  node event started|progress|ask|blocked|stopped|done [--text T] [--commit SHA]
  node send <path> <text|->
  node inbox [--peek] [--json]
  node wait [--for landing|inbox] [--timeout D] [--json]
  node stop <path>
  node forget <path>
  node executor new --name N [--base REF] [--model M] | executor list | executor remove <name> [--force]
  node feedback add "<text>" [--where W] [--fixed SHA] | feedback list [<family>] | feedback drain <family>
  node context [--json] | context compact [--state-file P] [--keep T] [--pause]
  node usage [<path>] [--since D] [--repo R] [--json]
  node setup [--check] [--force]
`,
	"routine": `  routine list [--json]
  routine status [<kind>] [--json]
  routine run <kind> [--commit C] [--model M] [-- args]
  routine queue <kind> [--commit C] [--model M] [-- args]
  routine wait <job> [--timeout D]
  routine result find <kind> [--commit C] [-- args] | result record <kind> --ok|--fail [--commit C] [--model M] [--output F|-]
`,
	"lease": `  lease acquire <slot> [--ttl D]
  lease renew <slot> [--ttl D]
  lease release <slot>
  lease force-release <slot>
  lease run <slot> [--ttl D] -- <cmd...>
`,
}

// exitErr carries an exit code and the message printed as "bmesh: <msg>".
type exitErr struct {
	code int
	msg  string
}

func (e *exitErr) Error() string { return e.msg }

func fail(code int, format string, a ...any) error {
	return &exitErr{code: code, msg: fmt.Sprintf(format, a...)}
}

// app is one invocation's shared state.
type app struct {
	stdin          io.Reader
	in             *bufio.Reader // stdin's one buffered reader (lines)
	stdout, stderr io.Writer
	configPath     string
	node           string
	json           bool
	cfg            *config.Config
	hc             *hubclient.Client // the operator's (or BMESH_TOKEN's) client, once made
	self           string            // the node identity resolved from this checkout, "" before or without one
	measure        bool              // the command ends with this session's context line when it is owed one
	ctx            context.Context   // what a box command the daemon runs in-process ends with; nil for none
}

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runCtx(nil, args, stdin, stdout, stderr)
}

// runCtx is run for a box command the daemon runs in-process: ctx ending
// (the daemon stopping) ends it.
func runCtx(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	a := &app{stdin: stdin, stdout: stdout, stderr: stderr, ctx: ctx}
	code := a.report(a.dispatch(args))
	if a.measure {
		if line := a.contextLine(); line != "" {
			fmt.Fprintln(stderr, line)
		}
	}
	return code
}

// baseCtx is the context a long command derives its own from.
func (a *app) baseCtx() context.Context {
	if a.ctx != nil {
		return a.ctx
	}
	return context.Background()
}

// report prints err as "bmesh: <msg>" on stderr and returns the exit code.
func (a *app) report(err error) int {
	if err == nil {
		return exitOK
	}
	var ee *exitErr
	if errors.As(err, &ee) {
		if ee.msg != "" {
			fmt.Fprintf(a.stderr, "bmesh: %s\n", ee.msg)
		}
		return ee.code
	}
	fmt.Fprintf(a.stderr, "bmesh: %s\n", err)
	switch {
	case errors.As(err, new(*gitwork.Refused)), errors.Is(err, hubclient.ErrForbidden), errors.Is(err, hubclient.ErrConflict):
		return exitRefused
	}
	return exitError
}

// commands is every top-level command.
func commands() map[string]func(a *app, args []string) error {
	return map[string]func(a *app, args []string) error{
		"init": (*app).cmdInit, "serve": (*app).cmdServe, "update": (*app).cmdUpdate, "t3": (*app).cmdT3,
		"version": (*app).cmdVersion, "help": (*app).cmdHelp, "status": (*app).cmdStatus,
		"ideate": (*app).cmdIdeate, "spec": (*app).cmdSpec, "build": (*app).cmdBuild, "land": (*app).cmdLand,
		"hold": (*app).cmdHold, "release": (*app).cmdRelease, "fix": (*app).cmdFix,
		"repo": (*app).cmdRepo, "box": (*app).cmdBox, "node": (*app).cmdNode, "routine": (*app).cmdRoutine,
		"lease": (*app).cmdLease,
	}
}

// needsNoSetup are the commands that run before or without a set-up box:
// the session hook's (box here, update --notice) and help requests never refuse.
func needsNoSetup(cmd string, rest []string) bool {
	if slices.Contains(rest, "-h") || slices.Contains(rest, "--help") || (len(rest) > 0 && rest[0] == "help") {
		return true
	}
	switch cmd {
	case "init", "help", "version", "t3":
		return true
	case "box":
		return len(rest) > 0 && rest[0] == "here"
	case "update":
		return slices.Contains(rest, "--notice") || slices.Contains(rest, "--write-plugin") || slices.Contains(rest, "--walk")
	case "node":
		return len(rest) > 0 && rest[0] == "context"
	case "serve":
		return slices.Contains(rest, "--check")
	}
	return false
}

func (a *app) dispatch(args []string) error {
	fs := a.flags("bmesh")
	version := fs.Bool("version", false, "print the version")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(a.stdout, usageText)
			return nil
		}
		return fail(exitUsage, "%v", err)
	}
	rest := fs.Args()
	if *version {
		return a.cmdVersion(nil)
	}
	if len(rest) == 0 {
		fmt.Fprint(a.stderr, usageText)
		return fail(exitUsage, "")
	}
	cmd, rest := rest[0], rest[1:]
	// Hidden v1->v2 upgrade bridge: v1's daemon auto-updater runs
	// `bmesh config check` on the new binary before swapping it in.
	if cmd == "config" && len(rest) == 1 && rest[0] == "check" {
		return a.checkV1UpgradeGate()
	}
	f, ok := commands()[cmd]
	if !ok {
		return fail(exitUsage, "unknown command %q (run `bmesh help`)", cmd)
	}
	hook := cmd == "box" && len(rest) > 0 && rest[0] == "here" || cmd == "update" && slices.Contains(rest, "--notice")
	a.measure = !hook && cmd != "serve" && !(cmd == "node" && len(rest) > 0 && rest[0] == "context")
	if !needsNoSetup(cmd, rest) {
		if err := a.ensureSetup(); err != nil {
			return err
		}
	}
	return f(a, rest)
}

// ensureSetup refuses (exit 3) a box bmesh init hasn't set up.
func (a *app) ensureSetup() error {
	p := a.configFile()
	if _, err := os.Stat(config.SetupFlag(p)); err == nil {
		return nil
	}
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	return fail(exitRefused, "this box isn't set up: run bmesh init")
}

// flags returns a FlagSet that reports errors through exit code 2 and has
// the global flags (--config, --node, --json) bound, so they are accepted
// before or after the subcommand.
func (a *app) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&a.configPath, "config", a.configPath, "config file (default $BMESH_CONFIG, else config.toml in the config dir)")
	fs.StringVar(&a.node, "node", a.node, "act as this node path")
	fs.BoolVar(&a.json, "json", a.json, "print JSON")
	return fs
}

// parse parses flags interleaved with positional arguments and returns the
// positionals; any parse error is a usage error.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, fail(exitUsage, "usage: bmesh %s%s (see `bmesh help`)%s", fs.Name(), ownFlags(fs), flagMeanings(fs))
			}
			return nil, fail(exitUsage, "%s: %v", fs.Name(), err)
		}
		rest := fs.Args()
		// fs.Parse drops a "--" that ends the flags; what follows it is
		// positional even when it looks like a flag.
		if n := len(args) - len(rest); n > 0 && args[n-1] == "--" {
			return append(pos, rest...), nil
		}
		args = rest
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// cmdHelp prints the usage text, or a command's own lines.
func (a *app) cmdHelp(words []string) error {
	if len(words) == 0 {
		fmt.Fprint(a.stdout, usageText)
		return nil
	}
	if t, ok := helpTopics[words[0]]; ok {
		if len(words) > 1 {
			prefix := strings.Join(words, " ")
			var filtered strings.Builder
			for _, line := range strings.SplitAfter(t, "\n") {
				if strings.HasPrefix(strings.TrimLeft(line, " "), prefix) {
					filtered.WriteString(line)
				}
			}
			if filtered.Len() > 0 {
				fmt.Fprint(a.stdout, filtered.String())
				return nil
			}
		}
		fmt.Fprint(a.stdout, t)
		return nil
	}
	var b strings.Builder
	in := false
	for _, line := range strings.SplitAfter(usageText, "\n") {
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") {
			f := strings.Fields(line)
			in = len(f) > 0 && slices.Contains(strings.Split(f[0], "|"), words[0])
		} else if !strings.HasPrefix(line, "   ") {
			in = false
		}
		if in {
			b.WriteString(line)
		}
	}
	if b.Len() == 0 {
		return fail(exitUsage, "unknown command %q (run `bmesh help`)", strings.Join(words, " "))
	}
	fmt.Fprint(a.stdout, b.String())
	return nil
}

func flagMeanings(fs *flag.FlagSet) string {
	var b strings.Builder
	fs.VisitAll(func(f *flag.Flag) {
		if f.Name != "config" && f.Name != "node" && f.Name != "json" {
			fmt.Fprintf(&b, "\n  --%s\t%s", f.Name, f.Usage)
		}
	})
	return b.String()
}

func ownFlags(fs *flag.FlagSet) string {
	var b strings.Builder
	fs.VisitAll(func(f *flag.Flag) {
		if f.Name != "config" && f.Name != "node" && f.Name != "json" {
			fmt.Fprintf(&b, " [--%s]", f.Name)
		}
	})
	return b.String()
}

// printJSON writes v as one line of JSON.
func (a *app) printJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, string(b))
	return nil
}

// sub dispatches a command's subcommands.
func (a *app) sub(name string, args []string, subs map[string]func([]string) error) error {
	if len(args) == 0 {
		return fail(exitUsage, "usage: bmesh %s <%s> (see `bmesh help %s`)", name, strings.Join(sortedKeys(subs), "|"), name)
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		return a.cmdHelp(strings.Fields(name))
	}
	f, ok := subs[args[0]]
	if !ok {
		return fail(exitUsage, "unknown %s command %q (want %s)", name, args[0], strings.Join(sortedKeys(subs), ", "))
	}
	return f(args[1:])
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// readWords is the operator's words a flag gives, trimmed; - reads them
// from stdin.
func (a *app) readWords(v string) (string, error) {
	if v == "-" {
		b, err := io.ReadAll(a.stdin)
		if err != nil {
			return "", fmt.Errorf("read stdin: %w", err)
		}
		v = string(b)
	}
	return strings.TrimSpace(v), nil
}
