package service

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An update that changes the service's definition (Interactive instead of Standard) applies it to a machine that
// already has the service: run --service calls Refresh.

func TestLaunchdRefreshRewritesAnOutdatedPlistAndReloadsItThroughAHelperJob(t *testing.T) {
	p := profile(t, "")
	home := filepath.Join(t.TempDir(), "Ana Home") // a space: the helper's script must quote paths
	f := &fakeRun{}
	l := &Launchd{Home: home, UID: 501, Run: f.run, Profile: p, Sleep: func(time.Duration) {}}

	// Nothing installed: nothing to refresh.
	if changed, err := l.Refresh(spec(p)); changed || err != nil || len(f.calls) > 0 {
		t.Fatalf("Refresh without a plist = %v, %v, calls %v", changed, err, f.calls)
	}

	// Installed by an earlier version, through a symlinked binary: the plist says Standard.
	installed := spec(p)
	installed.Executable = "/Users/ana/.local/bin/poimo agent" // the path the plist names stays
	current, _ := l.Render(installed)
	old := strings.Replace(current, "<string>Interactive</string>", "<string>Standard</string>", 1)
	if old == current {
		t.Fatal("the plist does not say Interactive")
	}
	if err := writeFile(l.Path(), old); err != nil {
		t.Fatal(err)
	}
	running := spec(p) // what run --service resolved: another path for the same binary
	running.Executable = "/opt/homebrew/Cellar/poimo-agent/0.25.0/bin/poimo-agent"
	changed, err := l.Refresh(running)
	if !changed || err != nil {
		t.Fatalf("Refresh = %v, %v", changed, err)
	}
	if got, _ := os.ReadFile(l.Path()); string(got) != current {
		t.Errorf("plist after Refresh:\n%s\nwant:\n%s", got, current)
	}
	helper := "gui/501/ai.poimo.poimo-agent.reload"
	helperPlist := filepath.Join(p.Dir, "ai.poimo.poimo-agent.reload.plist") // launchd ends a job whose plist leaves LaunchAgents
	want := []string{"launchctl bootout " + helper, "launchctl bootstrap gui/501 " + helperPlist, "launchctl kickstart " + helper}
	if strings.Join(f.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
	doc, err := os.ReadFile(helperPlist)
	if err != nil {
		t.Fatal(err)
	}
	v := decodePlist(t, string(doc))
	args, _ := v["ProgramArguments"].([]any)
	if v["Label"] != "ai.poimo.poimo-agent.reload" || len(args) != 3 || args[0] != "/bin/sh" || args[1] != "-c" {
		t.Fatalf("helper plist: %v", v)
	}
	if v["StandardErrorPath"] != l.LogPath() || v["KeepAlive"] != nil {
		t.Errorf("helper logs to %v, KeepAlive %v: want the agent's log and no KeepAlive", v["StandardErrorPath"], v["KeepAlive"])
	}
	lintPlist(t, string(doc))
	if strings.Contains(args[2].(string), "\n") {
		t.Errorf("the script has more than one line: launchd runs only the first\n%s", args[2])
	}

	// The script runs: against a fake launchctl it reloads the agent, removes its own plist and boots itself out.
	log := runReloadScript(t, args[2].(string))
	wantLog := []string{
		"bootout gui/501/ai.poimo.poimo-agent",
		"print gui/501/ai.poimo.poimo-agent",
		"bootstrap gui/501 " + l.Path(),
		"kickstart gui/501/ai.poimo.poimo-agent",
		"bootout " + helper,
	}
	if log != strings.Join(wantLog, "\n") {
		t.Errorf("launchctl calls of the helper:\n%s\nwant:\n%s", log, strings.Join(wantLog, "\n"))
	}
	if _, err := os.Stat(helperPlist); !os.IsNotExist(err) {
		t.Error("the helper left its plist behind")
	}

	// Current now: a second Refresh does nothing.
	f.calls = nil
	if changed, err := l.Refresh(running); changed || err != nil || len(f.calls) > 0 {
		t.Errorf("Refresh of a current plist = %v, %v, calls %v", changed, err, f.calls)
	}
}

func TestLaunchdRefreshThatCannotLoadTheHelperSaysSo(t *testing.T) {
	p := profile(t, "")
	home := t.TempDir()
	helperPlist := filepath.Join(p.Dir, "ai.poimo.poimo-agent.reload.plist")
	f := &fakeRun{fail: map[string]bool{"launchctl bootstrap gui/501 " + helperPlist: true}}
	l := &Launchd{Home: home, UID: 501, Run: f.run, Profile: p}
	if err := writeFile(l.Path(), "<plist/>"); err != nil {
		t.Fatal(err)
	}
	changed, err := l.Refresh(spec(p))
	if !changed || err == nil {
		t.Fatalf("Refresh = %v, %v; want the plist rewritten and the error", changed, err)
	}
	if _, err := os.Stat(helperPlist); !os.IsNotExist(err) {
		t.Error("a helper that never loaded left its plist behind")
	}
}

func TestSystemdRefreshRewritesAnOutdatedUnitAndQueuesARestart(t *testing.T) {
	p := profile(t, "")
	f := &fakeRun{}
	d := &Systemd{ConfigHome: t.TempDir(), UID: 1000, Run: f.run, Profile: p}
	if changed, err := d.Refresh(spec(p)); changed || err != nil || len(f.calls) > 0 {
		t.Fatalf("Refresh without a unit = %v, %v, calls %v", changed, err, f.calls)
	}

	installed := spec(p)
	installed.Executable = `/home/ana/bin/poimo "agent" 100%`
	current, _ := d.Render(installed)
	if err := writeFile(d.Path(), strings.Replace(current, "RestartSec=10", "RestartSec=5", 1)); err != nil {
		t.Fatal(err)
	}
	changed, err := d.Refresh(spec(p))
	if !changed || err != nil {
		t.Fatalf("Refresh = %v, %v", changed, err)
	}
	if got, _ := os.ReadFile(d.Path()); string(got) != current {
		t.Errorf("unit after Refresh:\n%s\nwant (the binary it named kept):\n%s", got, current)
	}
	want := "systemctl --user daemon-reload\nsystemctl --user restart --no-block poimo-agent.service"
	if strings.Join(f.calls, "\n") != want {
		t.Errorf("calls:\n%s", strings.Join(f.calls, "\n"))
	}

	f.calls = nil
	if changed, err := d.Refresh(spec(p)); changed || err != nil || len(f.calls) > 0 {
		t.Errorf("Refresh of a current unit = %v, %v, calls %v", changed, err, f.calls)
	}
}

func TestInstalledExecutableRoundTrips(t *testing.T) {
	p := profile(t, "work")
	for _, exe := range []string{"/usr/local/bin/poimo-agent", "/Users/a & b/<x>/poimo-agent", `/home/a/"q"/100%/$HOME\x`} {
		s := spec(p)
		s.Executable = exe
		plist, _ := (&Launchd{Home: "/Users/ana", UID: 501, Profile: p}).Render(s)
		if got := plistExecutable(plist); got != exe {
			t.Errorf("plistExecutable = %q, want %q", got, exe)
		}
		unit, _ := (&Systemd{ConfigHome: "/home/ana/.config", Profile: p}).Render(s)
		if got := unitExecutable(unit); got != exe {
			t.Errorf("unitExecutable = %q, want %q", got, exe)
		}
	}
	if plistExecutable("<plist/>") != "" || unitExecutable("[Service]\n") != "" {
		t.Error("a file without the executable must give \"\"")
	}
}

// runReloadScript runs the helper's script with a fake launchctl that logs its arguments, reports the agent gone
// and succeeds otherwise. It returns the log.
func runReloadScript(t *testing.T, script string) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "launchctl.log")
	fake := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\n[ \"$1\" = print ] && exit 113\nexit 0\n", log)
	if err := os.WriteFile(filepath.Join(bin, "launchctl"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script: %v: %s\n%s", err, out, script)
	}
	b, _ := os.ReadFile(log)
	return strings.TrimSpace(string(b))
}

// lintPlist has plutil check doc on a Mac.
func lintPlist(t *testing.T, doc string) {
	t.Helper()
	plutil, err := exec.LookPath("plutil")
	if err != nil {
		return
	}
	f := filepath.Join(t.TempDir(), "job.plist")
	_ = os.WriteFile(f, []byte(doc), 0o644)
	if out, err := exec.Command(plutil, "-lint", f).CombinedOutput(); err != nil {
		t.Errorf("plutil -lint: %v: %s", err, out)
	}
}
