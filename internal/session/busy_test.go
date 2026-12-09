package session

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// busyCLI is fakeCLI whose claude, with FAKE_BG set, starts `sleep $FAKE_BG` in the background in a process group of
// its own (as Claude Code's run_in_background Bash does) right before its turn stops, and writes its pid to bg. With
// FAKE_NO_HOOKS its hooks never touch the idle files (hooks disabled): poimo-agent only has its output to go by.
var busyCLI = strings.NewReplacer(
	`  touch "$sdir/activity"
  printf 'Remote Control`,
	`  [ -n "$FAKE_NO_HOOKS" ] || touch "$sdir/activity"
  printf 'Remote Control`,
	`    touch "$sdir/idle"
    read -r cmd`,
	`    if [ -n "$FAKE_BG" ]; then
      if command -v setsid >/dev/null 2>&1; then
        setsid sleep "$FAKE_BG" >/dev/null 2>&1 < /dev/null &
      else
        perl -e 'setpgrp(0, 0); exec @ARGV' sleep "$FAKE_BG" >/dev/null 2>&1 < /dev/null &
      fi
      echo $! > "$out/bg"
    fi
    [ -n "$FAKE_NO_HOOKS" ] || touch "$sdir/idle"
    read -r cmd`,
).Replace(fakeCLI)

func busyEnv(t *testing.T) (*Manager, *fakeAPI, string, string, *syncBuffer) {
	t.Helper()
	m, api, repo, out := env(t)
	bin := filepath.Join(filepath.Dir(repo), "bin")
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(busyCLI), 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	m.Log = log.New(logs, "", 0)
	m.KillGrace = 500 * time.Millisecond
	m.ExitGrace = 500 * time.Millisecond
	t.Setenv("FAKE_IDLE", "1")
	return m, api, repo, out, logs
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// bgPid is the pid of the background command the fake agent started; the test's cleanup kills it.
func bgPid(t *testing.T, out string) int {
	t.Helper()
	var pid int
	waitUntil(t, "the background command to start", func() bool {
		b, err := os.ReadFile(filepath.Join(out, "claude", "bg"))
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	})
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// gone reports whether pid no longer runs (a zombie still answers kill 0, so its state is read on Linux).
func gone(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i > 0 && len(s) > i+2 && s[i+2] == 'Z'
}

func busyIDs(m *Manager) []int64 {
	var ids []int64
	for _, b := range m.Busy() {
		ids = append(ids, b.SessionID)
	}
	return ids
}

// G286 C1: an agent whose turn stopped while a background command it started still runs is not idle; once the command
// exits, the idle timeout runs again from then.
func TestAnIdleClaudeSessionWithALiveBackgroundCommandIsNotEnded(t *testing.T) {
	m, api, repo, out, logs := busyEnv(t)
	t.Setenv("FAKE_BG", "4") // four idle timeouts
	m.IdleTimeout = time.Second
	m.IdlePoll = 20 * time.Millisecond
	begin := time.Now()
	run(t, m, session(2861, "claude", repo, "auto"))
	took := time.Since(begin)
	pid, err := strconv.Atoi(read(t, filepath.Join(out, "claude", "bg")))
	if err != nil {
		t.Fatalf("no background pid: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if took < 4*time.Second {
		t.Errorf("the session was ended for idleness after %v while its background command (pid %d) still ran; log:\n%s", took.Round(100*time.Millisecond), pid, logs.String())
	} else if took < 4*time.Second+m.IdleTimeout {
		t.Errorf("the session ended %v after it started, before the idle timeout passed from when its command exited; log:\n%s", took.Round(100*time.Millisecond), logs.String())
	}
	if took > 4*time.Second+m.IdleTimeout+3*time.Second {
		t.Errorf("the session took %v to end: the idle timeout should run from when the command exited; log:\n%s", took.Round(100*time.Millisecond), logs.String())
	}
	if got := read(t, filepath.Join(out, "claude", "typed")); got != "/exit" {
		t.Errorf("typed %q, want /exit once the background command exited and the idle timeout passed", got)
	}
	if _, finished := api.snapshot(); len(finished) != 1 || finished[0] != 0 {
		t.Errorf("finished = %v, want 0", finished)
	}
	if !strings.Contains(logs.String(), "kept alive") {
		t.Errorf("no log line says the session was kept alive while busy; log:\n%s", logs.String())
	}
}

// While its background command runs the session is reported busy, since its turn stopped; once the command exits it
// is not.
func TestABusySessionIsReportedUntilItsCommandEnds(t *testing.T) {
	m, _, repo, out, _ := busyEnv(t)
	t.Setenv("FAKE_BG", "2")
	m.IdleTimeout = 10 * time.Second
	m.IdlePoll = 20 * time.Millisecond
	done := startSession(t, m, 2863, "claude", repo)
	pid := bgPid(t, out)
	waitUntil(t, "the session to be reported busy", func() bool { return len(m.Busy()) == 1 })
	b := m.Busy()[0]
	if b.SessionID != 2863 || b.Since.IsZero() || time.Since(b.Since) > 5*time.Second {
		t.Errorf("busy = %+v, want session 2863 since about now", b)
	}
	waitUntil(t, "the background command to exit", func() bool { return gone(pid) })
	waitUntil(t, "the session to stop being reported busy", func() bool { return len(m.Busy()) == 0 })
	if finishesWithin(done, 500*time.Millisecond) {
		t.Error("the session ended right after its command exited: the idle timeout should run from then")
	}
}

// A never-ending background command (a dev server, tail -f) does not hold a session forever: once its turn has been
// stopped for BusyCap, the session ends, its background command is killed and it is no longer reported busy.
func TestABusySessionEndsAtTheCapAndItsCommandIsKilled(t *testing.T) {
	m, _, repo, out, logs := busyEnv(t)
	t.Setenv("FAKE_BG", "300")
	m.IdleTimeout = 500 * time.Millisecond
	m.BusyCap = 2 * time.Second
	m.IdlePoll = 20 * time.Millisecond
	begin := time.Now()
	done := startSession(t, m, 2864, "claude", repo)
	pid := bgPid(t, out)
	waitUntil(t, "the session to be reported busy", func() bool { return len(m.Busy()) == 1 })
	if !finishesWithin(done, 10*time.Second) {
		t.Fatalf("the session still runs past the busy cap (%v); log:\n%s", m.BusyCap, logs.String())
	}
	if took := time.Since(begin); took < m.BusyCap {
		t.Errorf("the session ended after %v, before the busy cap (%v)", took, m.BusyCap)
	}
	if !gone(pid) {
		t.Errorf("the background command (pid %d) still runs after its session ended at the cap", pid)
	}
	if ids := busyIDs(m); len(ids) != 0 {
		t.Errorf("busy = %v after the session ended, want none", ids)
	}
	if !strings.Contains(logs.String(), "busy cap") {
		t.Errorf("no log line names the busy cap; log:\n%s", logs.String())
	}
}

// Busy never overrides done: a session collie marked done ends as soon as its turn stops, and its whole process tree
// (the background command, in a process group of its own) is killed.
func TestADoneSessionEndsAtOnceAndItsBackgroundCommandIsKilled(t *testing.T) {
	m, api, repo, out, logs := busyEnv(t)
	t.Setenv("FAKE_BG", "300")
	m.IdleTimeout = time.Minute
	m.IdlePoll = 20 * time.Millisecond
	done := startSession(t, m, 2865, "claude", repo)
	pid := bgPid(t, out)
	waitUntil(t, "the session to be reported busy", func() bool { return len(m.Busy()) == 1 })
	m.MarkDone(2865)
	if !finishesWithin(done, 5*time.Second) {
		t.Fatalf("a done session with a background command still runs; log:\n%s", logs.String())
	}
	if !gone(pid) {
		t.Errorf("the background command (pid %d) of a done session still runs", pid)
	}
	if got := read(t, filepath.Join(out, "claude", "typed")); got != "/exit" {
		t.Errorf("typed %q, want /exit", got)
	}
	if _, finished := api.snapshot(); len(finished) != 1 {
		t.Errorf("finished = %v, want one finished event", finished)
	}
	if ids := busyIDs(m); len(ids) != 0 {
		t.Errorf("busy = %v after the session ended, want none", ids)
	}
}

func TestBackgroundOfSkipsTheAgentsOwnGroup(t *testing.T) {
	table := []proc{
		{pid: 10, ppid: 1, pgid: 10},  // the agent
		{pid: 11, ppid: 10, pgid: 10}, // a stdio MCP server, in the agent's group
		{pid: 12, ppid: 10, pgid: 12}, // a background shell, in its own group
		{pid: 13, ppid: 12, pgid: 12}, // the command it runs
		{pid: 14, ppid: 11, pgid: 10}, // a child of the MCP server
		{pid: 20, ppid: 1, pgid: 20},  // not the agent's
	}
	var got []int
	for _, p := range backgroundOf(table, 10) {
		got = append(got, p.pid)
	}
	if len(got) != 2 || got[0] != 12 || got[1] != 13 {
		t.Errorf("background = %v, want [12 13]", got)
	}
	var all []int
	for _, p := range descendantsOf(table, 10) {
		all = append(all, p.pid)
	}
	if len(all) != 4 {
		t.Errorf("descendants = %v, want 11 12 13 14", all)
	}
}

// With its hooks off, an interactive agent counts as idle once its output stays quiet for the idle timeout: a
// background command it started still keeps it alive, and is reported busy, the same as with hooks.
func TestAnIdleClaudeSessionWithoutHooksAndALiveBackgroundCommandIsNotEnded(t *testing.T) {
	m, api, repo, out, logs := busyEnv(t)
	t.Setenv("FAKE_BG", "4")
	t.Setenv("FAKE_NO_HOOKS", "1")
	m.IdleTimeout = time.Second
	m.IdlePoll = 20 * time.Millisecond
	begin := time.Now()
	done := make(chan struct{})
	if err := m.Start(context.Background(), session(2865, "claude", repo, "auto"), func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	pid := bgPid(t, out)
	waitUntil(t, "the session to be reported busy", func() bool {
		select {
		case <-done:
			return true
		default:
		}
		return len(busyIDs(m)) == 1
	})
	select {
	case <-done:
		t.Fatalf("the session ended after %v while its background command (pid %d) still ran; log:\n%s", time.Since(begin).Round(100*time.Millisecond), pid, logs.String())
	default:
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the session did not end")
	}
	took := time.Since(begin)
	if took < 4*time.Second+m.IdleTimeout {
		t.Errorf("the session ended %v after it started, before the idle timeout passed from when its command exited; log:\n%s", took.Round(100*time.Millisecond), logs.String())
	}
	if got := read(t, filepath.Join(out, "claude", "typed")); got != "/exit" {
		t.Errorf("typed %q, want /exit", got)
	}
	if ids := busyIDs(m); len(ids) != 0 {
		t.Errorf("busy after it ended: %v", ids)
	}
	if _, finished := api.snapshot(); len(finished) != 1 || finished[0] != 0 {
		t.Errorf("finished = %v, want 0", finished)
	}
	if !strings.Contains(logs.String(), "kept alive") {
		t.Errorf("no log line says the session was kept alive while busy; log:\n%s", logs.String())
	}
}
