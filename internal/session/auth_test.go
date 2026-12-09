package session

import (
	"strings"
	"testing"
	"time"
)

// G286 C3: a codex review whose agent cannot refresh its login is reported as failure kind auth naming codex, with
// codex's message, and not read as a review the agent wrote wrong.
func TestACodexReviewThatCannotLogInIsReportedAsAnAuthFailure(t *testing.T) {
	for _, mode := range []string{"rollout", "stdout"} {
		t.Run(mode, func(t *testing.T) {
			m, api, repo, _, logs := busyEnv(t)
			t.Setenv("FAKE_IDLE", "")
			t.Setenv("FAKE_AUTH", mode)
			var heard []string
			m.OnAuthFailure(func(agent, message string) { heard = append(heard, agent+": "+message) })
			run(t, m, reviewSession(2862, "codex", repo))
			if strings.Contains(logs.String(), "the review the agent wrote is not valid") {
				t.Errorf("an auth failure was read as an invalid review; log:\n%s", logs.String())
			}
			api.mu.Lock()
			defer api.mu.Unlock()
			if len(api.failures) != 1 || api.failures[0] == nil {
				t.Fatalf("finished failures = %v, want one auth failure; log:\n%s", api.failures, logs.String())
			}
			f := api.failures[0]
			if f.Kind != "auth" || f.Agent != "codex" || !strings.Contains(f.Message, "could not be refreshed") {
				t.Errorf("failure = %+v, want kind auth, agent codex and codex's message", *f)
			}
			if api.finished[0] != 1 || api.reviews[0] != nil {
				t.Errorf("finished exit %d with review %s, want exit 1 and no review", api.finished[0], api.reviews[0])
			}
			if !strings.Contains(logs.String(), "codex cannot log in on this machine") || !strings.Contains(logs.String(), "codex login") {
				t.Errorf("no log line names codex and says it needs a login; log:\n%s", logs.String())
			}
			if len(heard) != 1 || !strings.HasPrefix(heard[0], "codex: Your access token") {
				t.Errorf("auth failures heard = %q", heard)
			}
		})
	}
}

// An interactive Claude Code session whose login failed sits idle with the error in its transcript: it is ended at
// once, without waiting for the idle timeout, and reported as an auth failure naming claude.
func TestAClaudeSessionThatCannotLogInEndsAtOnceAsAnAuthFailure(t *testing.T) {
	m, api, repo, _, logs := busyEnv(t)
	t.Setenv("FAKE_TRANSCRIPT", `{"type":"assistant","isApiErrorMessage":true,"error":"authentication_failed","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"Failed to authenticate: OAuth session expired and could not be refreshed"}]}}`)
	m.IdleTimeout = time.Hour
	m.IdlePoll = 20 * time.Millisecond
	begin := time.Now()
	run(t, m, session(2863, "claude", repo, "auto"))
	if took := time.Since(begin); took > 10*time.Second {
		t.Errorf("the session took %v to end", took)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.failures) != 1 || api.failures[0] == nil {
		t.Fatalf("finished failures = %v, want one auth failure; log:\n%s", api.failures, logs.String())
	}
	if f := api.failures[0]; f.Kind != "auth" || f.Agent != "claude" || !strings.Contains(f.Message, "OAuth session expired") {
		t.Errorf("failure = %+v, want kind auth, agent claude and its message", *f)
	}
	if !strings.Contains(logs.String(), "claude cannot log in on this machine") {
		t.Errorf("no log line says claude needs a login; log:\n%s", logs.String())
	}
}

// A session that ran fine sends no failure.
func TestASessionThatLoggedInSendsNoFailure(t *testing.T) {
	m, api, repo, _, _ := busyEnv(t)
	t.Setenv("FAKE_IDLE", "")
	run(t, m, reviewSession(2864, "codex", repo))
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.failures) != 1 || api.failures[0] != nil {
		t.Errorf("failures = %v, want none", api.failures)
	}
}
