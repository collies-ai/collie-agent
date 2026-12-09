package session

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// stopCLI is busyCLI whose claude, with FAKE_BG set, starts its background command (in a process group of its own, as
// Claude Code's run_in_background Bash does) before its turn's work, not when the turn stops: with FAKE_BUSY_UNTIL the
// agent is then mid-turn with a background command running.
var stopCLI = strings.NewReplacer(
	`    if [ -n "$FAKE_BUSY_UNTIL" ]; then
      while`,
	`    if [ -n "$FAKE_BG" ]; then
      if command -v setsid >/dev/null 2>&1; then
        setsid sleep "$FAKE_BG" >/dev/null 2>&1 < /dev/null &
      else
        perl -e 'setpgrp(0, 0); exec @ARGV' sleep "$FAKE_BG" >/dev/null 2>&1 < /dev/null &
      fi
      echo $! > "$out/bg"
    fi
    if [ -n "$FAKE_BUSY_UNTIL" ]; then
      while`,
).Replace(fakeCLI)

// startReview starts a review session and returns a channel closed once it ended and was cleaned up.
func startReview(t *testing.T, m *Manager, id int64, agent, repo string) <-chan struct{} {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); m.Wait() })
	done := make(chan struct{})
	if err := m.Start(ctx, reviewSession(id, agent, repo), func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	return done
}

func finishedEvents(api *fakeAPI) ([]int, []string, []json.RawMessage, []int64) {
	api.mu.Lock()
	defer api.mu.Unlock()
	return append([]int(nil), api.finished...), append([]string(nil), api.reasons...), append([]json.RawMessage(nil), api.reviews...),
		append([]int64(nil), api.suspended...)
}

// G287 C1, the T2390 case: a codex exec reviewer has already written its verdict to review.json when collie cancels
// the review and asks to stop its session. The session ends at once (well within KillGrace), is reported finished
// with exit code -1 and collie's reason, and its review is not sent.
func TestAStoppedCodexReviewEndsAtOnceAndSendsNoReview(t *testing.T) {
	m, api, repo, _ := env(t)
	m.KillGrace = time.Second
	t.Setenv("FAKE_REVIEW", `{"verdict":"changes_requested","summary":"Read it.","reason":"","findings":[{"pr_number":762,"path":"x.go","line":3,"blocking":true,"severity":"major","origin":"new","body":"off by one"}]}`)
	t.Setenv("FAKE_SLEEP", "30") // the reviewer keeps working after it wrote its answer
	done := startReview(t, m, 2321, "codex", repo)
	waitUntil(t, "the reviewer to write its review", func() bool { return exists(sessionFile(m, 2321, ReviewFile)) })

	asked := time.Now()
	m.Stop(2321, "CI failed on 14c9e34")
	if !finishesWithin(done, m.KillGrace) {
		t.Fatalf("the stopped review session still runs %v after collie asked to stop it", m.KillGrace)
	}
	if took := time.Since(asked); took > m.KillGrace {
		t.Errorf("the stop took %v, want within KillGrace (%v)", took, m.KillGrace)
	}
	finished, reasons, reviews, suspended := finishedEvents(api)
	if len(finished) != 1 || finished[0] != -1 {
		t.Fatalf("finished = %v, want one finished event with exit code -1", finished)
	}
	if reasons[0] != "stopped by poimo: CI failed on 14c9e34" {
		t.Errorf("reason = %q", reasons[0])
	}
	if reviews[0] != nil {
		t.Errorf("the stopped session sent its review: %s", reviews[0])
	}
	if len(suspended) != 0 {
		t.Errorf("suspended = %v", suspended)
	}
	if exists(sessionFile(m, 2321, ReviewFile)) {
		t.Error("review.json is still there")
	}
}

// G287 C1: an interactive Claude Code session that is mid-turn (not idle, so done_session_ids would not end it) with
// a background command in a process group of its own is ended at once on a stop: the agent is stopped without its
// exit command being typed, and its background command is killed too.
func TestAStoppedClaudeSessionMidTurnEndsWithItsBackgroundCommand(t *testing.T) {
	m, api, repo, out := env(t)
	if err := os.WriteFile(filepath.Join(filepath.Dir(repo), "bin", "claude"), []byte(stopCLI), 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	m.Log = log.New(logs, "", 0)
	m.KillGrace = 500 * time.Millisecond
	m.IdleTimeout = time.Minute
	m.IdlePoll = 20 * time.Millisecond
	t.Setenv("FAKE_IDLE", "1")
	t.Setenv("FAKE_BUSY_UNTIL", filepath.Join(t.TempDir(), "never")) // the turn never ends on its own
	t.Setenv("FAKE_BG", "300")
	done := startReview(t, m, 2390, "claude", repo)
	pid := bgPid(t, out)
	waitUntil(t, "the agent to be mid-turn", func() bool { return exists(sessionFile(m, 2390, ActivityFile)) })
	if exists(sessionFile(m, 2390, IdleFile)) {
		t.Fatal("the agent is idle; the test needs it mid-turn")
	}

	m.Stop(2390, "the build was sent back")
	if !finishesWithin(done, 3*time.Second) {
		t.Fatalf("the stopped session still runs; log:\n%s", logs.String())
	}
	if !gone(pid) {
		t.Errorf("the background command (pid %d) of a stopped session still runs", pid)
	}
	if exists(filepath.Join(out, "claude", "typed")) {
		t.Errorf("typed %q into a stopped session: it is stopped, not asked to exit", read(t, filepath.Join(out, "claude", "typed")))
	}
	finished, reasons, reviews, suspended := finishedEvents(api)
	if len(finished) != 1 || finished[0] != -1 || reasons[0] != "stopped by poimo: the build was sent back" || reviews[0] != nil {
		t.Errorf("finished = %v, reasons = %q, reviews = %q", finished, reasons, reviews)
	}
	if len(suspended) != 0 {
		t.Errorf("suspended = %v", suspended)
	}
}

// A stop for a session that is not running here does nothing (collie keeps listing it until it hears finished, so a
// stop is never lost by being dropped), and a stop repeated by every heartbeat and the cable ends the session once.
func TestUnknownAndRepeatedStopsDoNothing(t *testing.T) {
	m, api, repo, _ := env(t)
	m.Stop(7, "not running here")
	t.Setenv("FAKE_SLEEP", "")
	run(t, m, reviewSession(7, "codex", repo)) // a later session with that id is not stopped by it
	if finished, reasons, _, _ := finishedEvents(api); len(finished) != 1 || finished[0] != 0 || reasons[0] != "" {
		t.Fatalf("finished = %v, reasons = %q: an earlier stop of a session that was not running reached it", finished, reasons)
	}

	t.Setenv("FAKE_SLEEP", "30")
	done := startReview(t, m, 8, "codex", repo)
	waitUntil(t, "the agent to start", func() bool { return exists(sessionFile(m, 8, "agent.log")) })
	for i := 0; i < 5; i++ {
		m.Stop(8, "CI failed on abc1234") // must never block
	}
	if !finishesWithin(done, 3*time.Second) {
		t.Fatal("the stopped session still runs")
	}
	m.Stop(8, "after the end")
	time.Sleep(50 * time.Millisecond)
	if finished, reasons, _, _ := finishedEvents(api); len(finished) != 2 || finished[1] != -1 || reasons[1] != "stopped by poimo: CI failed on abc1234" {
		t.Errorf("finished = %v, reasons = %q; want one more finished event, for the first stop", finished, reasons)
	}
}

// A stopped session is never suspended, even when poimo-agent shuts down while it is being stopped: collie cancelled
// its task, so there is nothing to resume.
func TestAStoppedSessionIsNeverSuspended(t *testing.T) {
	m, api, repo, _ := env(t)
	t.Setenv("FAKE_SLEEP", "30")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	if err := m.Start(ctx, session(51, "claude", repo, "auto"), func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the agent to be resumable", func() bool { s, _ := api.snapshot(); return len(s) >= 2 })
	m.Stop(51, "the goal was cancelled")
	cancel() // a shutdown at the same moment
	if !finishesWithin(done, 5*time.Second) {
		t.Fatal("the session was not stopped")
	}
	finished, reasons, _, suspended := finishedEvents(api)
	if len(suspended) != 0 || len(finished) != 1 || finished[0] != -1 || reasons[0] != "stopped by poimo: the goal was cancelled" {
		t.Errorf("suspended = %v, finished = %v, reasons = %q; want only finished", suspended, finished, reasons)
	}
	if _, err := os.Stat(filepath.Join(m.Dir, "51")); !os.IsNotExist(err) {
		t.Error("the stopped session's directory was kept for a resume")
	}
}

// A session whose token collie no longer renews (its task is gone) is stopped as before, and the review it may have
// written is not sent either: collie no longer holds that review for it.
func TestADeadTokenSendsNoReview(t *testing.T) {
	m, api, repo, _ := env(t)
	t.Setenv("FAKE_REVIEW", `{"verdict":"approve","summary":"Read it.","reason":"","findings":[]}`)
	t.Setenv("FAKE_SLEEP", "30")
	api.renewErr = machine.ErrGone
	m.RenewBefore = time.Hour
	s := reviewSession(13, "codex", repo)
	s.Accepted.ExpiresAt = time.Now().Add(2 * time.Second) // renewed once the review is written
	run(t, m, s)
	finished, _, reviews, _ := finishedEvents(api)
	if len(finished) != 1 || finished[0] != -1 {
		t.Fatalf("finished = %v", finished)
	}
	if reviews[0] != nil {
		t.Errorf("a session whose token died sent its review: %s", reviews[0])
	}
}
