package session

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// startSession starts s and returns a channel closed when it finishes; the test's cleanup stops what is left.
func startSession(t *testing.T, m *Manager, id int64, agent, repo string) <-chan struct{} {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); m.Wait() })
	done := make(chan struct{})
	if err := m.Start(ctx, session(id, agent, repo, "auto"), func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	return done
}

func sessionFile(m *Manager, id int64, name string) string {
	return filepath.Join(m.Dir, strconv.FormatInt(id, 10), name)
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func finishesWithin(done <-chan struct{}, d time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// Goal #193: an interactive session collie marked as done ends as soon as its agent is idle, through the same exit
// path as the idle timeout (/exit typed, then a stop after the grace), not when IdleTimeout runs out.
func TestASessionMarkedDoneEndsWhenIdleNotAtIdleTimeout(t *testing.T) {
	m, api, repo, out := env(t)
	t.Setenv("FAKE_IDLE", "1") // the agent stops (its Stop hook touches the idle file) and waits for input
	m.IdleTimeout = 10 * time.Second
	m.IdlePoll = 20 * time.Millisecond
	done := startSession(t, m, 193, "claude", repo)
	waitUntil(t, "the agent to go idle", func() bool { return exists(sessionFile(m, 193, IdleFile)) })
	m.MarkDone(193)
	if !finishesWithin(done, 3*time.Second) {
		t.Fatalf("the session is still running after it was marked done and went idle: it only ends at IdleTimeout (%v)", m.IdleTimeout)
	}
	if got := read(t, filepath.Join(out, "claude", "typed")); got != "/exit" {
		t.Errorf("typed %q, want /exit: the same exit path as the idle timeout", got)
	}
	if _, finished := api.snapshot(); len(finished) != 1 || finished[0] != 0 {
		t.Errorf("finished = %v, want 0 for an agent that exited when told", finished)
	}
}

// A session marked done while its agent works is not cut off: it ends when the agent stops.
func TestASessionMarkedDoneWhileBusyEndsOnlyWhenIdle(t *testing.T) {
	m, api, repo, out := env(t)
	busy := filepath.Join(t.TempDir(), "stop-working")
	t.Setenv("FAKE_IDLE", "1")
	t.Setenv("FAKE_BUSY_UNTIL", busy)
	m.IdleTimeout = 10 * time.Second
	m.IdlePoll = 20 * time.Millisecond
	done := startSession(t, m, 194, "claude", repo)
	waitUntil(t, "the agent to start working", func() bool { return exists(sessionFile(m, 194, ActivityFile)) })
	m.MarkDone(194)
	if finishesWithin(done, time.Second) {
		t.Fatal("a session marked done was ended while its agent was working")
	}
	if err := os.WriteFile(busy, nil, 0o600); err != nil { // the agent stops: its Stop hook touches the idle file
		t.Fatal(err)
	}
	if !finishesWithin(done, 3*time.Second) {
		t.Fatal("the session did not end once its agent went idle")
	}
	if got := read(t, filepath.Join(out, "claude", "typed")); got != "/exit" {
		t.Errorf("typed %q, want /exit", got)
	}
	if _, finished := api.snapshot(); len(finished) != 1 || finished[0] != 0 {
		t.Errorf("finished = %v", finished)
	}
}

// A session collie never marks keeps the idle timeout as its safety net.
func TestASessionNotMarkedDoneEndsOnlyAtIdleTimeout(t *testing.T) {
	m, _, repo, out := env(t)
	t.Setenv("FAKE_IDLE", "1")
	m.IdleTimeout = 3 * time.Second
	m.IdlePoll = 20 * time.Millisecond
	done := startSession(t, m, 195, "claude", repo)
	waitUntil(t, "the agent to go idle", func() bool { return exists(sessionFile(m, 195, IdleFile)) })
	m.MarkDone(196) // another session's mark changes nothing here
	if finishesWithin(done, 1500*time.Millisecond) {
		t.Fatal("a session nobody marked done ended before the idle timeout")
	}
	if !finishesWithin(done, 5*time.Second) {
		t.Fatal("the session did not end at the idle timeout")
	}
	if got := read(t, filepath.Join(out, "claude", "typed")); got != "/exit" {
		t.Errorf("typed %q, want /exit", got)
	}
}

// Headless agents (Codex exec here; the coordinator and loops have no idle files either) exit on their own: a done mark
// does not stop them.
func TestADoneMarkDoesNotEndAHeadlessAgent(t *testing.T) {
	m, api, repo, _ := env(t)
	t.Setenv("FAKE_SLEEP", "1")
	m.IdleTimeout = 10 * time.Millisecond
	m.IdlePoll = 10 * time.Millisecond
	m.DoneQuiet = 10 * time.Millisecond
	done := startSession(t, m, 197, "codex", repo)
	m.MarkDone(197)
	if !finishesWithin(done, 10*time.Second) {
		t.Fatal("the session did not finish")
	}
	if _, finished := api.snapshot(); len(finished) != 1 || finished[0] != 0 {
		t.Errorf("finished = %v, want the agent's own exit 0", finished)
	}
}

func TestIdleForASessionMarkedDone(t *testing.T) {
	m := &Manager{IdleTimeout: time.Hour, DoneQuiet: time.Minute}
	now := time.Now()
	touch := func(dir, name string, at time.Time) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name           string
		act, idle      time.Duration // ago; 0 = no file
		lastOutput     time.Duration // ago
		done, wantIdle bool
	}{
		{"stopped a second ago, marked done", 10 * time.Second, time.Second, time.Second, true, true},
		{"stopped a second ago, not marked", 10 * time.Second, time.Second, time.Second, false, false},
		{"stopped two hours ago, not marked", 3 * time.Hour, 2 * time.Hour, 2 * time.Hour, false, true},
		{"working again after it stopped, marked done", time.Second, 10 * time.Second, 0, true, false},
		{"working, never stopped, marked done", time.Second, 0, 0, true, false},
		{"no hooks, quiet for two minutes, marked done", 0, 0, 2 * time.Minute, true, true},
		{"no hooks, writing, marked done", 0, 0, time.Second, true, false},
		{"no hooks, quiet for two minutes, not marked", 0, 0, 2 * time.Minute, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.act > 0 {
				touch(dir, ActivityFile, now.Add(-c.act))
			}
			if c.idle > 0 {
				touch(dir, IdleFile, now.Add(-c.idle))
			}
			if got := m.idle(dir, now.Add(-3*time.Hour), now.Add(-c.lastOutput), c.done); got != c.wantIdle {
				t.Errorf("idle = %v, want %v", got, c.wantIdle)
			}
		})
	}
}

func TestMarkDoneIgnoresSessionsThatAreNotRunning(t *testing.T) {
	m := &Manager{}
	m.MarkDone(5)
	if m.isDone(5) {
		t.Error("a session that is not running was marked done")
	}
}
