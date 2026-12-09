package agent

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/session"
)

// UsageLimitFallback is how long an agent whose usage limit came with no reset time is reported limited: collie holds
// it for the same window.
const UsageLimitFallback = time.Hour

// UsageLimitNotifier is what Sessions implements (session.Manager) to tell the runner a session's agent hit its usage
// limit.
type UsageLimitNotifier interface {
	OnUsageLimit(func(agent string, limit session.UsageLimit))
}

// agentLimit is an agent's usage limit in force on this machine.
type agentLimit struct {
	resetsAt time.Time // zero: the agent did not tell
	message  string
	at       time.Time // when it was last seen
}

// until is when the limit stops being reported: its reset time, or UsageLimitFallback after it was seen.
func (l agentLimit) until() time.Time {
	if l.resetsAt.IsZero() {
		return l.at.Add(UsageLimitFallback)
	}
	return l.resetsAt
}

// limitWatch holds the agents' usage limits, reported in every heartbeat's agent_limits until they lift.
type limitWatch struct {
	mu     sync.Mutex
	agents map[string]agentLimit
}

// snapshot is the heartbeat's agent_limits at now: each agent whose limit has not lifted yet, by name. One that lifted
// is dropped.
func (w *limitWatch) snapshot(now time.Time) []machine.AgentLimit {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := []machine.AgentLimit{}
	for name, l := range w.agents {
		if !now.Before(l.until()) {
			delete(w.agents, name)
			continue
		}
		e := machine.AgentLimit{Agent: name, Message: l.message, At: l.at.UTC()}
		if !l.resetsAt.IsZero() {
			r := l.resetsAt.UTC()
			e.ResetsAt = &r
		}
		out = append(out, e)
	}
	slices.SortFunc(out, func(x, y machine.AgentLimit) int { return strings.Compare(x.Agent, y.Agent) })
	return out
}

// limitHit records that a session's agent hit its usage limit: it is reported in agent_limits from the next heartbeat
// (sent now) until the limit lifts. A later reset time never moves back to an earlier one, as the limit lifts only
// when every window it hit clears.
func (r *Runner) limitHit(agent string, limit session.UsageLimit) {
	now := r.now()
	r.limits.mu.Lock()
	if r.limits.agents == nil {
		r.limits.agents = map[string]agentLimit{}
	}
	l := agentLimit{resetsAt: limit.ResetsAt, message: limit.Message, at: now}
	if old, ok := r.limits.agents[agent]; ok && now.Before(old.until()) && !old.resetsAt.IsZero() && old.resetsAt.After(l.resetsAt) {
		l.resetsAt = old.resetsAt
	}
	r.limits.agents[agent] = l
	r.limits.mu.Unlock()
	select {
	case r.beat <- struct{}{}:
	default:
	}
}
