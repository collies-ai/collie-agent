package session

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary stands in for `git ... fsmonitor--daemon run` when started under the name git: a real executable,
// so its command line is what the wrapper was given (a script would show its interpreter).
func init() {
	if filepath.Base(os.Args[0]) == "git" && slices.Contains(os.Args, "fsmonitor--daemon") {
		time.Sleep(2 * time.Minute)
		os.Exit(0)
	}
}

// watcherScript is the script of the shell Claude Code 2.1.355 runs git's fsmonitor daemon under, byte for byte.
const watcherScript = `exec 3<&0; "$@" & watcher=$!; (read -r _ <&3; kill 0) & stopper=$!; wait $watcher; kill $stopper`

// alternateRefs is one of the git options Claude Code gives the daemon, as one argument: it has spaces, quotes and
// semicolons.
const alternateRefs = `core.alternateRefsCommand=f() { git --git-dir="$1" for-each-ref --format='%(objectname)'; }; f`

// helperArgs are the stand-in git's arguments, as helperCLI passes them.
const helperArgs = `-c protocol.ext.allow=never -c ` + alternateRefs + ` -c core.safecrlf=false fsmonitor--daemon run`

// helperCLI is busyCLI whose claude, with FAKE_HELPER set, also runs that tree in a process group of its own. The tree
// holds its pipe open itself (0<>), so it never ends on its own: only poimo-agent can stop it.
var helperCLI = strings.Replace(busyCLI, `    if [ -n "$FAKE_BG" ]; then`, `    if [ -n "$FAKE_HELPER" ]; then
      mkfifo "$out/pipe"
      if command -v setsid >/dev/null 2>&1; then own="setsid"; else own="perl -e setpgrp(0,0);exec(@ARGV)"; fi
      $own /bin/sh -c "$FAKE_WATCHER" sh "$FAKE_GIT" -c protocol.ext.allow=never -c "$FAKE_ALTERNATE_REFS" -c core.safecrlf=false fsmonitor--daemon run 0<>"$out/pipe" >/dev/null 2>&1 &
      echo $! > "$out/helper"
    fi
    if [ -n "$FAKE_BG" ]; then`, 1)

func helperEnv(t *testing.T) (*Manager, *fakeAPI, string, string, *syncBuffer) {
	t.Helper()
	m, api, repo, out, logs := busyEnv(t)
	base := filepath.Dir(repo)
	if err := os.WriteFile(filepath.Join(base, "bin", "claude"), []byte(helperCLI), 0o755); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	git := filepath.Join(base, "helper", "git") // not in PATH
	if err := os.MkdirAll(filepath.Dir(git), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, git); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_HELPER", "1")
	t.Setenv("FAKE_GIT", git)
	t.Setenv("FAKE_WATCHER", watcherScript)
	t.Setenv("FAKE_ALTERNATE_REFS", alternateRefs)
	return m, api, repo, out, logs
}

// helperTree waits for the helper's three processes and returns them, with their command lines.
func helperTree(t *testing.T, out string) []proc {
	t.Helper()
	var tree []proc
	waitUntil(t, "the helper's three processes", func() bool {
		b, err := os.ReadFile(filepath.Join(out, "claude", "helper"))
		if err != nil {
			return false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil {
			return false
		}
		tree = nil
		git := false
		for _, p := range withCommandLines(context.Background(), processTable(context.Background())) {
			if p.pgid == pid {
				tree = append(tree, p)
				git = git || strings.HasSuffix(p.command, "/git "+helperArgs) && !strings.HasPrefix(p.command, "/bin/sh")
			}
		}
		return len(tree) == 3 && git
	})
	t.Cleanup(func() {
		for _, p := range tree {
			if !gone(p.pid) {
				_ = syscall.Kill(p.pid, syscall.SIGKILL)
			}
		}
	})
	return tree
}

func helperGone(t *testing.T, tree []proc) {
	t.Helper()
	for _, p := range tree {
		if !gone(p.pid) {
			t.Errorf("helper process %+v still runs after its session ended", p)
		}
	}
}

// G450 C1, C4
func TestAnIdleSessionWithOnlyTheAgentsHelperEnds(t *testing.T) {
	for _, hooks := range []bool{true, false} {
		t.Run("hooks="+strconv.FormatBool(hooks), func(t *testing.T) {
			m, _, repo, out, logs := helperEnv(t)
			if !hooks {
				t.Setenv("FAKE_NO_HOOKS", "1")
			}
			m.IdleTimeout = time.Second
			m.IdlePoll = 20 * time.Millisecond
			done := startSession(t, m, 4501, "claude", repo)
			tree := helperTree(t, out)
			if !finishesWithin(done, 5*time.Second) {
				t.Fatalf("the session still runs 5 idle timeouts after its turn stopped; log:\n%s", logs.String())
			}
			helperGone(t, tree)
		})
	}
}

// G450 C2
func TestTheAgentsHelperIsNotReportedBusy(t *testing.T) {
	m, _, repo, out, logs := helperEnv(t)
	m.IdleTimeout = time.Minute
	m.IdlePoll = 20 * time.Millisecond
	startSession(t, m, 4502, "claude", repo)
	helperTree(t, out)
	time.Sleep(500 * time.Millisecond) // 25 idle polls
	if ids := busyIDs(m); len(ids) != 0 {
		t.Errorf("busy = %v with only the agent's helper running; log:\n%s", ids, logs.String())
	}
}

// G450 C3
func TestABackgroundCommandCountsWithAndWithoutTheHelper(t *testing.T) {
	for _, helper := range []string{"", "1"} {
		t.Run("helper="+helper, func(t *testing.T) {
			m, _, repo, out, _ := helperEnv(t)
			t.Setenv("FAKE_HELPER", helper)
			t.Setenv("FAKE_BG", "300")
			m.IdleTimeout = 300 * time.Millisecond
			m.IdlePoll = 20 * time.Millisecond
			done := startSession(t, m, 4503, "claude", repo)
			pid := bgPid(t, out)
			var tree []proc
			if helper != "" {
				tree = helperTree(t, out)
			}
			waitUntil(t, "the session to be reported busy", func() bool { return len(m.Busy()) == 1 })
			if finishesWithin(done, 2*time.Second) {
				t.Fatal("the session ended while its background command still ran")
			}
			if len(m.Busy()) != 1 {
				t.Error("no longer busy while its background command still runs")
			}
			m.MarkDone(4503)
			if !finishesWithin(done, 5*time.Second) {
				t.Fatal("the done session still runs")
			}
			if !gone(pid) {
				t.Error("the background command still runs")
			}
			helperGone(t, tree)
		})
	}
}

// G450 C4
func TestTheHelperEndsWithItsSession(t *testing.T) {
	for how, end := range map[string]func(*Manager){
		"done":    func(m *Manager) { m.MarkDone(4504) },
		"stopped": func(m *Manager) { m.Stop(4504, "cancelled") },
	} {
		t.Run(how, func(t *testing.T) {
			m, _, repo, out, logs := helperEnv(t)
			m.IdleTimeout = time.Minute
			m.IdlePoll = 20 * time.Millisecond
			done := startSession(t, m, 4504, "claude", repo)
			tree := helperTree(t, out)
			end(m)
			if !finishesWithin(done, 10*time.Second) {
				t.Fatalf("the session still runs; log:\n%s", logs.String())
			}
			helperGone(t, tree)
		})
	}
}

// A helper whose script is not the known one (a Claude Code update) counts as the agent's command, and the log says so
// once, without its command line.
func TestAHelperWithAnotherScriptCountsAndIsLogged(t *testing.T) {
	m, _, repo, out, logs := helperEnv(t)
	t.Setenv("FAKE_WATCHER", watcherScript+"; : changed")
	t.Setenv("FAKE_ALTERNATE_REFS", "http.extraHeader=s3cret")
	m.IdleTimeout = 300 * time.Millisecond
	m.IdlePoll = 20 * time.Millisecond
	done := startSession(t, m, 4505, "claude", repo)
	var wrapper int
	waitUntil(t, "the helper to start", func() bool {
		b, _ := os.ReadFile(filepath.Join(out, "claude", "helper"))
		wrapper, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return wrapper > 0
	})
	t.Cleanup(func() { _ = syscall.Kill(-wrapper, syscall.SIGKILL) })
	waitUntil(t, "the session to be reported busy", func() bool { return len(m.Busy()) == 1 })
	if finishesWithin(done, time.Second) {
		t.Fatalf("the session ended while a process that is not the known helper still ran; log:\n%s", logs.String())
	}
	log := logs.String()
	const note = "is not the helper poimo-agent knows"
	if n := strings.Count(log, note); n == 0 || n > 3 { // at most one per process, not one per poll
		t.Errorf("%d log lines say the helper was not recognised, want 1 to 3; log:\n%s", n, log)
	}
	if strings.Contains(log, "s3cret") || strings.Contains(log, "watcher=") {
		t.Errorf("the log holds a command line:\n%s", log)
	}
}
