package agent

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// authSessions is a dispatch.Sessions that runs nothing and hands out the runner's auth failure callback.
type authSessions struct {
	dispatch.Unsupported
	mu sync.Mutex
	cb func(agent, message string)
}

func (a *authSessions) OnAuthFailure(f func(agent, message string)) {
	a.mu.Lock()
	a.cb = f
	a.mu.Unlock()
}

func (a *authSessions) callback() func(agent, message string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cb
}

func (r *recordingHeartbeats) lastAuth() []machine.AgentAuth {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sent) == 0 {
		return nil
	}
	return r.sent[len(r.sent)-1].AgentAuth
}

// shortSleeps sleeps at most 10ms, so heartbeats and login checks come quickly; the check intervals are compared
// with the real clock.
func shortSleeps(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(min(d, 10*time.Millisecond))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// G286 C4: after a session's codex could not log in, the heartbeat reports codex failed and its login is re-checked on
// the fast beat. `codex login status` answers ok even with an expired login, so it stays failed until a login is
// stored after the failure (a `codex login` done outside poimo-agent); the next heartbeat then reports it ok, with no
// session run.
func TestACodexLoginFixedOutsideTurnsTheAgentOKOnTheNextCheck(t *testing.T) {
	p := testProfile(t, "")
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	sessions := &authSessions{}
	api := &recordingHeartbeats{}
	var checks atomic.Int32
	r := &Runner{
		Profile: p, MachineID: "1", API: api, Sessions: sessions, Sleep: shortSleeps,
		CheckLogin: func(_ context.Context, agent string) discovery.LoginCheck {
			if agent != "codex" {
				t.Errorf("checked %s's login", agent)
			}
			checks.Add(1)
			return discovery.LoginCheck{Status: discovery.LoginOK}
		},
		AuthRecheckFailed: 50 * time.Millisecond,
		AuthRecheckOK:     time.Hour,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Loop(ctx) }()

	until(t, "the runner to listen for auth failures", func() bool { return sessions.callback() != nil })
	msg := "Your access token could not be refreshed because your refresh token has expired."
	sessions.callback()("codex", msg)
	until(t, "a heartbeat with codex failed", func() bool {
		a := api.lastAuth()
		return len(a) == 1 && a[0].Agent == "codex" && a[0].Status == "failed" && a[0].Message == msg
	})
	failedAt := api.lastAuth()[0].At
	until(t, "two re-checks on the fast beat", func() bool { return checks.Load() >= 2 })
	if a := api.lastAuth(); len(a) != 1 || a[0].Status != "failed" || !a[0].At.Equal(failedAt) {
		t.Fatalf("an ok check with no login stored since the failure turned codex %+v, want still failed", a)
	}

	// The person runs `codex login`: codex stores a new login.
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	until(t, "a heartbeat with codex ok", func() bool {
		a := api.lastAuth()
		return len(a) == 1 && a[0].Status == "ok" && a[0].At.After(failedAt)
	})
	n := checks.Load()
	time.Sleep(200 * time.Millisecond)
	if extra := checks.Load() - n; extra > 0 {
		t.Errorf("%d more checks once codex was ok, want the slow beat", extra)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Loop = %v", err)
	}
}

// claude's first check after a failed refresh still answers ok: it is back only after 2 ok checks in a row. A failed
// check turns it failed with no session run, and another agent found on the machine is checked on the slow beat.
func TestClaudeNeedsTwoOKChecksAndAFailedCheckMarksIt(t *testing.T) {
	var mu sync.Mutex
	answers := []string{discovery.LoginFailed, discovery.LoginOK, discovery.LoginFailed, discovery.LoginOK, discovery.LoginOK}
	r := &Runner{CheckLogin: func(context.Context, string) discovery.LoginCheck {
		mu.Lock()
		defer mu.Unlock()
		s := answers[0]
		answers = answers[1:]
		if s == discovery.LoginFailed {
			return discovery.LoginCheck{Status: s, Message: "claude is not logged in (claude auth status)"}
		}
		return discovery.LoginCheck{Status: s}
	}}
	ctx := context.Background()
	state := func() string { return r.auth.snapshot()[0].Status }
	if r.checkLogin(ctx, "claude") || state() != "failed" {
		t.Fatalf("a failed check: %+v", r.auth.snapshot())
	}
	if again := r.checkLogin(ctx, "claude"); !again || state() != "failed" {
		t.Fatalf("one ok check after a failure: again %v, %+v; want still failed and checked again", again, r.auth.snapshot())
	}
	if r.checkLogin(ctx, "claude") || state() != "failed" {
		t.Fatalf("ok then failed: %+v", r.auth.snapshot())
	}
	r.checkLogin(ctx, "claude")
	if again := r.checkLogin(ctx, "claude"); again || state() != "ok" {
		t.Fatalf("two ok checks in a row: again %v, %+v; want ok", again, r.auth.snapshot())
	}
}
