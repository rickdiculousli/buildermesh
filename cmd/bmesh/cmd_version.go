package main

import (
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/rickdiculousli/buildermesh/internal/selfupdate"
)

// readBuildInfo is debug.ReadBuildInfo; tests give the binary a revision.
var readBuildInfo = debug.ReadBuildInfo

func buildVersion() selfupdate.Version { return selfupdate.FromBuildInfo(readBuildInfo()) }

// buildTag is the release tag this binary was installed at when that is
// all it says of its commit (`go install <module>@vX.Y.Z`), else "".
func buildTag() string {
	if v := buildVersion(); v.Revision == "" {
		return v.Own()
	}
	return ""
}

// buildModule is the module this binary was built from, "" when it does not
// say.
func buildModule() string {
	if bi, ok := readBuildInfo(); ok && bi != nil {
		return bi.Main.Path
	}
	return ""
}

// cmdVersion prints `bmesh <rev8> <time> [modified]`, or `bmesh unknown`;
// a build stamped with a release prints `bmesh <release> (<rev8> <time>)`.
func (a *app) cmdVersion(args []string) error {
	fs := a.flags("version")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fail(exitUsage, "usage: bmesh version")
	}
	fmt.Fprintln(a.stdout, "bmesh "+buildVersion().String())
	return nil
}

// hostGOOS is the OS whose service manager the restart names; tests set
// another.
var hostGOOS = runtime.GOOS

// restartCommand restarts bmesh serve as the unit `init --service` writes
// on goos runs it: the systemd user unit, the launchd agent, or on Windows
// the logon task, whose supervisor runs detached, so every bmesh.exe is
// stopped before the task starts it again (in cmd). Another OS has no unit.
func restartCommand(goos string) string {
	switch goos {
	case "linux":
		return "systemctl --user restart bmesh"
	case "darwin":
		return "launchctl kickstart -k gui/$(id -u)/com.buildermesh.bmesh"
	case "windows":
		return "taskkill /F /IM bmesh.exe & schtasks /Run /TN buildermesh"
	}
	return "stop bmesh serve and start it again"
}

// restartLine prints, after update's own output, the restart this box's
// daemon needs to run rev: serve restarts itself onto a binary swapped in
// at its path within its update check.
func (a *app) restartLine(dir, rev string) {
	if rev == "" {
		return
	}
	fmt.Fprintf(a.stdout, "this box's daemon restarts onto %s at its next update check, or now: %s\n", selfupdate.Short(rev), restartCommand(hostGOOS))
}
