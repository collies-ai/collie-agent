package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// UsageProbeEvery is how old Claude's cached usage state may get before the background probe refreshes it, and the
// least time between two probes (whatever they found): about every 30 minutes, also while on credit, to see it lift.
const UsageProbeEvery = 30 * time.Minute

// UsageFile, in the profile dir, keeps each agent's last usage state across restarts.
const UsageFile = "agent-usage.json"

// UsageNotifier is what Sessions implements (session.Manager) to hand the runner the usage state each session showed,
// and to read the runner's last known state when a session shows none.
type UsageNotifier interface {
	OnAgentUsage(func(agent string, u machine.AgentUsage))
	UsageStateFrom(func(agent string) (machine.AgentUsage, bool))
}

// usageWatch holds each agent's last usage state on this machine, reported in every heartbeat's agent_usage.
type usageWatch struct {
	mu        sync.Mutex
	agents    map[string]machine.AgentUsage
	loaded    bool
	probing   bool
	lastProbe time.Time
	wg        sync.WaitGroup // a probe running in the background
}

func (r *Runner) usagePath() string { return filepath.Join(r.Profile.Dir, UsageFile) }

// loadUsage reads the cached states once (a missing or broken file is none).
func (r *Runner) loadUsage() {
	w := &r.usage
	if w.loaded {
		return
	}
	w.loaded = true
	w.agents = map[string]machine.AgentUsage{}
	b, err := os.ReadFile(r.usagePath())
	if err != nil {
		return
	}
	var list []machine.AgentUsage
	if json.Unmarshal(b, &list) != nil {
		return
	}
	for _, u := range list {
		if u.Agent != "" {
			w.agents[u.Agent] = u
		}
	}
}

// saveUsage writes the cached states (w.mu held).
func (r *Runner) saveUsage() {
	list := make([]machine.AgentUsage, 0, len(r.usage.agents))
	for _, u := range r.usage.agents {
		list = append(list, u)
	}
	slices.SortFunc(list, func(x, y machine.AgentUsage) int { return strings.Compare(x.Agent, y.Agent) })
	b, err := json.Marshal(list)
	if err != nil || r.Profile.Dir == "" {
		return
	}
	tmp := r.usagePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, r.usagePath()); err != nil {
		r.logger().Printf("saving agent usage: %v", err)
	}
}

// usageSeen records an agent's usage state (from a session or the probe), unless a newer one is already known, and
// sends a heartbeat so collie hears it now.
func (r *Runner) usageSeen(agent string, u machine.AgentUsage) {
	u.Agent = agent
	w := &r.usage
	w.mu.Lock()
	r.loadUsage()
	if old, ok := w.agents[agent]; ok && old.At.After(u.At) {
		w.mu.Unlock()
		return
	}
	changed := w.agents[agent].State != u.State
	w.agents[agent] = u
	r.saveUsage()
	w.mu.Unlock()
	if changed {
		r.logger().Printf("%s usage: %s (%s billing, seen by %s)", agent, u.State, u.Billing, u.Source)
	}
	select {
	case r.beat <- struct{}{}:
	default:
	}
}

// usageOf is the agent's last known usage state.
func (r *Runner) usageOf(agent string) (machine.AgentUsage, bool) {
	w := &r.usage
	w.mu.Lock()
	defer w.mu.Unlock()
	r.loadUsage()
	u, ok := w.agents[agent]
	return u, ok
}

// usageSnapshot is the heartbeat's agent_usage at now: each agent's last state, by name. A near_limit or on_credit
// state whose until passed is dropped: what it is now is unknown until a session or the probe tells again.
func (r *Runner) usageSnapshot(now time.Time) []machine.AgentUsage {
	w := &r.usage
	w.mu.Lock()
	defer w.mu.Unlock()
	r.loadUsage()
	out := []machine.AgentUsage{}
	dropped := false
	for name, u := range w.agents {
		if u.State != machine.UsagePlan && u.Until != nil && !now.Before(*u.Until) {
			delete(w.agents, name)
			dropped = true
			continue
		}
		u.Windows = slices.Clone(u.Windows)
		out = append(out, u)
	}
	if dropped {
		r.saveUsage()
	}
	slices.SortFunc(out, func(x, y machine.AgentUsage) int { return strings.Compare(x.Agent, y.Agent) })
	return out
}

// maybeProbe starts Claude's usage probe in the background when Claude is installed here and a binding may run it,
// its cached state is older than UsageProbeEvery (or unknown) and no probe ran in that time. It never waits for the probe: the heartbeat loop
// calls it on its cadence, and a dispatch is accepted with whatever state is known.
func (r *Runner) maybeProbe(ctx context.Context) {
	if r.ProbeUsage == nil || r.dispatcher == nil || !r.dispatcher.UsesAgent("claude") ||
		!slices.ContainsFunc(r.agents, func(a machine.Agent) bool { return a.Name == "claude" }) {
		return
	}
	now := r.now()
	w := &r.usage
	w.mu.Lock()
	r.loadUsage()
	u, ok := w.agents["claude"]
	fresh := ok && now.Sub(u.At) < UsageProbeEvery
	if fresh || w.probing || (!w.lastProbe.IsZero() && now.Sub(w.lastProbe) < UsageProbeEvery) {
		w.mu.Unlock()
		return
	}
	w.probing, w.lastProbe = true, now
	w.wg.Add(1)
	w.mu.Unlock()
	go func() {
		defer w.wg.Done()
		u, err := r.ProbeUsage(ctx)
		w.mu.Lock()
		w.probing = false
		w.mu.Unlock()
		if err != nil {
			if ctx.Err() == nil {
				r.logger().Printf("claude usage probe: %v", err)
			}
			return
		}
		r.usageSeen("claude", u)
	}()
}
