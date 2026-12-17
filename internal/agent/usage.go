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

	"github.com/collies-ai/collie-agent/internal/discovery"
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
	mu     sync.Mutex
	agents map[string]usageEntry
	// current is the account each agent is signed in to now (its local fingerprint, "" for none or an API key), as
	// the last heartbeat resolved it; resolved says one did.
	current   map[string]string
	resolved  bool
	loaded    bool
	probing   bool
	lastProbe time.Time
	wg        sync.WaitGroup // a probe running in the background
}

// usageEntry is a cached usage state and the account it was seen on: the account's local fingerprint
// (discovery.Account.Fingerprint, never sent), noAccount when the agent had none (an API-key login, no login), or ""
// when not known: a cache written by an older poimo-agent, or a state seen before the first heartbeat resolved the
// accounts. A state seen on another account than the agent's current one is dropped.
type usageEntry struct {
	machine.AgentUsage
	Account string `json:"account,omitempty"`
}

// noAccount marks a state seen while the agent was signed in to no account. It is never a fingerprint (32 hex), and
// it is persisted, so a restart onto an account tells it from a legacy entry and drops it.
const noAccount = "none"

func (r *Runner) usagePath() string { return filepath.Join(r.Profile.Dir, UsageFile) }

// loadUsage reads the cached states once (a missing or broken file is none).
func (r *Runner) loadUsage() {
	w := &r.usage
	if w.loaded {
		return
	}
	w.loaded = true
	w.agents = map[string]usageEntry{}
	b, err := os.ReadFile(r.usagePath())
	if err != nil {
		return
	}
	var list []usageEntry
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
	list := make([]usageEntry, 0, len(r.usage.agents))
	for _, u := range r.usage.agents {
		list = append(list, u)
	}
	slices.SortFunc(list, func(x, y usageEntry) int { return strings.Compare(x.Agent, y.Agent) })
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

// usageSeen records an agent's usage state (from a session or the probe), on the account the agent is signed in to
// now, unless a newer one is already known for it, and sends a heartbeat so collie hears it now.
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
	w.agents[agent] = usageEntry{AgentUsage: u, Account: w.current[agent]}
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
	return u.AgentUsage, ok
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
		out = append(out, u.AgentUsage)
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
		!slices.ContainsFunc(r.foundAgents(), func(a machine.Agent) bool { return a.Name == "claude" }) {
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

// accountState is the account_key_salt collie last sent and the account key reported for each agent with it. Only
// the heartbeat loop touches it.
type accountState struct {
	salt string
	keys map[string]string // agent → account key last sent
}

// readAccounts reads, again now, the account each agent found here is signed in to (an API-key login, no login or an
// unreadable file has none).
func (r *Runner) readAccounts() []discovery.Account {
	found := r.foundAgents()
	names := make([]string, 0, len(found))
	for _, ag := range found {
		names = append(names, ag.Name)
	}
	read := r.ReadAccounts
	if read == nil {
		read = discovery.ReadAccounts
	}
	var out []discovery.Account
	for _, acct := range read(names) {
		if slices.Contains(names, acct.Agent) {
			out = append(out, acct)
		}
	}
	return out
}

// resolveAccounts records the account each agent is signed in to now, before the heartbeat takes its snapshots. A
// cached usage state seen on another account (or on none, or with none now) is dropped, and so is an agent's usage
// limit when its account changed since the last heartbeat: both belong to the account that showed them, and would
// otherwise be reported for the new one. A state cached before poimo-agent tracked accounts is taken as the current
// account's the first time.
func (r *Runner) resolveAccounts(accts []discovery.Account) {
	cur := map[string]string{}
	for _, ag := range r.foundAgents() {
		cur[ag.Name] = noAccount
	}
	for _, a := range accts {
		cur[a.Agent] = a.Fingerprint()
	}
	w := &r.usage
	w.mu.Lock()
	r.loadUsage()
	prev, first := w.current, !w.resolved
	save := false
	for agent, e := range w.agents {
		c, ok := cur[agent]
		if !ok { // not installed here any more
			c = noAccount
		}
		switch {
		case e.Account == c:
		case e.Account == "" && first:
			e.Account = c
			w.agents[agent] = e
			save = true
		default:
			delete(w.agents, agent)
			save = true
			r.logger().Printf("%s usage: dropped the state seen on its previous account", agent)
		}
	}
	w.current, w.resolved = cur, true
	if save {
		r.saveUsage()
	}
	w.mu.Unlock()
	if first {
		return
	}
	r.limits.mu.Lock()
	for agent := range r.limits.agents {
		if prev[agent] != cur[agent] {
			delete(r.limits.agents, agent)
			r.logger().Printf("%s usage limit: dropped, the agent is signed in to another account now", agent)
		}
	}
	r.limits.mu.Unlock()
}

// agentAccounts is the heartbeat's agent_accounts: nil until collie sent a salt (the field is then left out), else
// one entry per account in accts (read again on every heartbeat), its identity hashed with the salt. Only the hashed
// key and the plan hints leave.
func (r *Runner) agentAccounts(accts []discovery.Account) []machine.AgentAccount {
	a := &r.accounts
	if a.salt == "" {
		a.keys = nil
		return nil
	}
	out := []machine.AgentAccount{}
	keys := map[string]string{}
	for _, acct := range accts {
		key := acct.Key(a.salt)
		keys[acct.Agent] = key
		out = append(out, machine.AgentAccount{Agent: acct.Agent, AccountKey: key, ExtraUsageEnabled: acct.ExtraUsageEnabled, BillingType: acct.BillingType})
	}
	a.keys = keys
	return out
}

// accountsAnswered keeps the salt from a heartbeat answer (a new one is used from the next heartbeat on) and takes
// the usage other machines on the same accounts reported. keysPending says a new salt just came: the keys go out in
// the next heartbeat (sent now), and only its answer can carry the peers' usage for them.
func (r *Runner) accountsAnswered(resp *machine.HeartbeatResponse) (keysPending bool) {
	a := &r.accounts
	if resp.AccountKeySalt != a.salt {
		keysPending = resp.AccountKeySalt != ""
		a.salt = resp.AccountKeySalt
		a.keys = nil // keys hashed with the old salt are not matched against the answer any more
		if a.salt != "" {
			select { // report agent_accounts now rather than in 30 s
			case r.beat <- struct{}{}:
			default:
			}
		}
	}
	for _, u := range resp.AccountUsage {
		if key, ok := a.keys[u.Agent]; ok && key == u.AccountKey {
			r.peerUsageSeen(u)
		}
	}
	return keysPending
}

// peerUsageSeen records the usage state another machine on this agent's account reported, as a peer entry, when it
// is newer than what this machine knows: maybeProbe then sees a fresh state and skips the probe. Unlike usageSeen it
// sends no extra heartbeat, and the same state answered again is ignored, so collie's answer never loops.
func (r *Runner) peerUsageSeen(p machine.AccountUsage) {
	u := machine.AgentUsage{Agent: p.Agent, State: p.State, Billing: p.Billing, Windows: slices.Clone(p.Windows), Until: p.Until,
		Source: machine.UsageFromPeer, At: p.At}
	w := &r.usage
	w.mu.Lock()
	r.loadUsage()
	if old, ok := w.agents[p.Agent]; ok && !u.At.After(old.At) {
		w.mu.Unlock()
		return
	}
	changed := w.agents[p.Agent].State != u.State
	w.agents[p.Agent] = usageEntry{AgentUsage: u, Account: w.current[p.Agent]}
	r.saveUsage()
	w.mu.Unlock()
	if changed {
		r.logger().Printf("%s usage: %s (%s billing, seen by another machine on the same account)", p.Agent, u.State, u.Billing)
	}
}
