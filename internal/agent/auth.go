package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// Login re-checks (G286): how often each agent's login is checked while it is failed, and otherwise.
const (
	AuthRecheckFailed = 3 * time.Minute
	AuthRecheckOK     = 30 * time.Minute
)

// AuthFailureNotifier is what Sessions implements (session.Manager) to tell the runner a session's agent could not log in.
type AuthFailureNotifier interface {
	OnAuthFailure(func(agent, message string))
}

// agentLogin is what poimo-agent knows of one agent's login.
type agentLogin struct {
	status  string    // "ok" or "failed"; "" until known
	message string    // what the agent or its check said, when failed
	at      time.Time // when that was last seen: for failed, the latest evidence of the failure
	// failedAt is when the agent was last seen failing: codex is back only with a login stored after it.
	failedAt time.Time
	checked  time.Time // the last login check that answered
	// okStreak counts the checks in a row that answered ok while failed: claude needs 2.
	okStreak int
	// stuck is the reason a failed agent's ok check is not trusted, once logged.
	stuck string
}

// authWatch holds the agents' login states, reported in every heartbeat's agent_auth.
type authWatch struct {
	mu     sync.Mutex
	agents map[string]*agentLogin
	kick   chan struct{}
}

func (w *authWatch) get(agent string) *agentLogin {
	if w.agents == nil {
		w.agents = map[string]*agentLogin{}
	}
	a := w.agents[agent]
	if a == nil {
		a = &agentLogin{}
		w.agents[agent] = a
	}
	return a
}

// snapshot is the heartbeat's agent_auth: each agent whose login is known, by name.
func (w *authWatch) snapshot() []machine.AgentAuth {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []machine.AgentAuth
	for name, a := range w.agents {
		if a.status == "" {
			continue
		}
		out = append(out, machine.AgentAuth{Agent: name, Status: a.status, Message: a.message, At: a.at})
	}
	slices.SortFunc(out, func(x, y machine.AgentAuth) int {
		switch {
		case x.Agent < y.Agent:
			return -1
		case x.Agent > y.Agent:
			return 1
		}
		return 0
	})
	return out
}

// authLoginCommand is how a person logs the agent's CLI in again.
func authLoginCommand(agent string) string {
	if agent == "claude" {
		return "claude auth login"
	}
	return agent + " login"
}

// authFailed records that a session's agent could not log in: it is reported failed from the next heartbeat (sent now)
// and its login is re-checked on the fast beat.
func (r *Runner) authFailed(agent, message string) {
	now := r.now()
	r.auth.mu.Lock()
	a := r.auth.get(agent)
	a.status, a.message, a.at, a.failedAt, a.okStreak, a.stuck = "failed", message, now, now, 0, ""
	a.checked = now // the next check is a fast beat from now: the login was just seen failing
	r.auth.mu.Unlock()
	r.kickAuth()
	select {
	case r.beat <- struct{}{}:
	default:
	}
}

func (r *Runner) kickAuth() {
	if r.auth.kick == nil {
		return
	}
	select {
	case r.auth.kick <- struct{}{}:
	default:
	}
}

// codexLoginStoredAfter says whether codex stored a login (its auth.json, $CODEX_HOME or ~/.codex) after t: a person
// ran `codex login` since the failure. With keyring storage there is no file, and the answer is no.
func codexLoginStoredAfter(t time.Time) bool {
	dir := os.Getenv("CODEX_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".codex")
	}
	st, err := os.Stat(filepath.Join(dir, "auth.json"))
	return err == nil && st.ModTime().After(t)
}

// checkLogin runs one agent's login check and applies what it says. A failed agent is back to ok only when the check
// can be trusted: claude after 2 ok checks in a row (its first check after a failed refresh still answers ok), codex
// when it also stored a login after the failure (its check never refreshes, so an expired login still answers ok).
// It returns whether to check again right away (claude's first ok).
func (r *Runner) checkLogin(ctx context.Context, agent string) bool {
	c := r.CheckLogin(ctx, agent)
	now := r.now()
	r.auth.mu.Lock()
	defer r.auth.mu.Unlock()
	a := r.auth.get(agent)
	if c.Status == discovery.LoginUnknown {
		if c.Message != a.stuck {
			a.stuck = c.Message
			r.logger().Printf("checking %s's login: %s", agent, c.Message)
		}
		a.checked = now
		return false
	}
	a.checked = now
	if c.Status == discovery.LoginFailed {
		if a.status != "failed" {
			r.logger().Printf("%s cannot log in on this machine: %s (run `%s` as the user poimo-agent runs as; collie sends this machine no %s work until it can)",
				agent, c.Message, authLoginCommand(agent), agent)
		}
		a.status, a.message, a.at, a.failedAt, a.okStreak, a.stuck = "failed", c.Message, now, now, 0, ""
		return false
	}
	if a.status != "failed" {
		a.status, a.message, a.at, a.okStreak, a.stuck = "ok", "", now, 0, ""
		return false
	}
	a.okStreak++
	trusted, again, why := true, false, ""
	switch agent {
	case "claude":
		trusted, again = a.okStreak >= 2, a.okStreak < 2
	case "codex":
		trusted = codexLoginStoredAfter(a.failedAt)
		why = "codex login status says it is logged in, but codex stored no login since it failed: run `codex login`, or clear it in collie's Settings → Machines"
	}
	if !trusted {
		if why != "" && a.stuck != why {
			a.stuck = why
			r.logger().Print(why)
		}
		return again
	}
	r.logger().Printf("%s can log in again on this machine", agent)
	a.status, a.message, a.at, a.okStreak, a.stuck = "ok", "", now, 0, ""
	return false
}

// authLoop checks the login of every agent found on the machine and of every agent a session saw failing: every
// AuthRecheckFailed while failed, every AuthRecheckOK otherwise. Each check has its own timeout
// (discovery.LoginTimeout), and the heartbeat only reads the result, so a hung CLI never holds it.
func (r *Runner) authLoop(ctx context.Context) error {
	fast, slow := r.AuthRecheckFailed, r.AuthRecheckOK
	if fast <= 0 {
		fast = AuthRecheckFailed
	}
	if slow <= 0 {
		slow = AuthRecheckOK
	}
	for _, a := range r.agents {
		if a.Name == "claude" || a.Name == "codex" {
			r.auth.mu.Lock()
			r.auth.get(a.Name)
			r.auth.mu.Unlock()
		}
	}
	for {
		now := r.now()
		var due []string
		next := slow
		r.auth.mu.Lock()
		for name, a := range r.auth.agents {
			every := slow
			if a.status == "failed" {
				every = fast
			}
			wait := every - now.Sub(a.checked)
			if a.checked.IsZero() || wait <= 0 {
				due = append(due, name)
				wait = every
			}
			next = min(next, wait)
		}
		r.auth.mu.Unlock()
		slices.Sort(due)
		for _, name := range due {
			for r.checkLogin(ctx, name) && ctx.Err() == nil {
			}
			if ctx.Err() != nil {
				return nil
			}
		}
		if err := r.waitSignal(ctx, next, r.auth.kick); err != nil {
			return nil
		}
	}
}
