package agent

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// A Claude dispatch that arrives while the cached usage state is stale is accepted at once with what is known: the
// probe only runs in the background, from the heartbeat loop, when the state is older than UsageProbeEvery, and not
// while it is fresh or another probe ran in that window.
func TestTheUsageProbeRunsInTheBackgroundOnly(t *testing.T) {
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	var clock sync.Mutex
	release := make(chan struct{})
	var probes atomic.Int32
	remote := &flakyRemote{}
	r := &Runner{Profile: testProfile(t, ""), agents: []machine.Agent{{Name: "claude"}}, beat: make(chan struct{}, 1),
		Now: func() time.Time { clock.Lock(); defer clock.Unlock(); return now },
		ProbeUsage: func(ctx context.Context) (machine.AgentUsage, error) {
			probes.Add(1)
			<-release
			clock.Lock()
			defer clock.Unlock()
			return machine.AgentUsage{State: machine.UsageOnCredit, Billing: machine.BillingAPI, Source: machine.UsageFromProbe, At: now}, nil
		}}
	r.dispatcher = &dispatch.Dispatcher{API: remote, Sessions: &recSessions{}, MaxConcurrency: 5}
	r.dispatcher.SetBindings([]bindings.Binding{{Binding: machine.Binding{RunnerID: 1, Purpose: "code", Folder: repo,
		Agents: map[string]string{"code": "claude"}, MaxConcurrency: 5}}}, bindings.Allowed{Exact: []string{repo}})
	// A state cached by an earlier run, an hour old.
	r.usageSeen("claude", machine.AgentUsage{State: machine.UsagePlan, Billing: machine.BillingSubscription, Source: machine.UsageFromSession, At: now.Add(-time.Hour)})
	ctx := context.Background()

	done := make(chan struct{})
	go func() { r.maybeProbe(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("maybeProbe waited for the probe")
	}
	// The probe hangs; a Claude dispatch is still acked at once.
	acked := make(chan struct{})
	go func() {
		_ = r.dispatcher.Handle(ctx, machine.Dispatch{DispatchID: 1, SessionID: 1, RunnerID: 1, Purpose: "code", Agent: "claude"})
		close(acked)
	}()
	select {
	case <-acked:
	case <-time.After(5 * time.Second):
		t.Fatal("the dispatch waited for the probe")
	}
	if !remote.lastAck(t) {
		t.Error("the dispatch was declined")
	}
	if u, _ := r.usageOf("claude"); u.State != machine.UsagePlan {
		t.Errorf("state while the probe runs = %+v, want the last known one", u)
	}
	r.maybeProbe(ctx) // one probe at a time
	close(release)
	r.usage.wg.Wait()
	if n := probes.Load(); n != 1 {
		t.Fatalf("probes = %d, want 1", n)
	}
	if u, _ := r.usageOf("claude"); u.State != machine.UsageOnCredit || u.Source != machine.UsageFromProbe {
		t.Errorf("state after the probe = %+v", u)
	}

	// Fresh: no probe. 31 minutes later: the next one (also while on credit, to see it lift).
	clock.Lock()
	now = now.Add(10 * time.Minute)
	clock.Unlock()
	r.maybeProbe(ctx)
	r.usage.wg.Wait()
	if n := probes.Load(); n != 1 {
		t.Errorf("probes with a fresh state = %d, want 1", n)
	}
	clock.Lock()
	now = now.Add(21 * time.Minute)
	clock.Unlock()
	r.maybeProbe(ctx)
	r.usage.wg.Wait()
	if n := probes.Load(); n != 2 {
		t.Errorf("probes 31 minutes later = %d, want 2", n)
	}

	// A machine whose bindings never run claude is never probed.
	r.dispatcher.SetBindings(nil, bindings.Allowed{})
	clock.Lock()
	now = now.Add(time.Hour)
	clock.Unlock()
	r.maybeProbe(ctx)
	r.usage.wg.Wait()
	if n := probes.Load(); n != 2 {
		t.Errorf("probes without a claude binding = %d, want 2", n)
	}
}

// agent_usage carries each agent's last state, survives a restart through the profile dir, and drops a near_limit or
// on_credit state once its until passed.
func TestAgentUsageIsCachedAndExpires(t *testing.T) {
	p := testProfile(t, "")
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	until := now.Add(time.Hour)
	r := &Runner{Profile: p}
	if got := r.usageSnapshot(now); got == nil || len(got) != 0 {
		t.Fatalf("no state: %#v, want []", got)
	}
	r.usageSeen("codex", machine.AgentUsage{State: machine.UsageNearLimit, Billing: machine.BillingSubscription, Until: &until, Source: machine.UsageFromSession, At: now,
		Windows: []machine.UsageWindow{{Name: "primary", UsedPercent: 92}}})
	r.usageSeen("claude", machine.AgentUsage{State: machine.UsagePlan, Billing: machine.BillingSubscription, Source: machine.UsageFromProbe, At: now})
	r.usageSeen("claude", machine.AgentUsage{State: machine.UsageOnCredit, Source: machine.UsageFromProbe, At: now.Add(-time.Minute)}) // older: ignored

	again := &Runner{Profile: p}
	got := again.usageSnapshot(now)
	if len(got) != 2 || got[0].Agent != "claude" || got[0].State != machine.UsagePlan || got[1].Agent != "codex" || got[1].State != machine.UsageNearLimit || got[1].Windows[0].UsedPercent != 92 {
		t.Errorf("after a restart: %+v", got)
	}
	if got := again.usageSnapshot(until); len(got) != 1 || got[0].Agent != "claude" {
		t.Errorf("after codex's until: %+v", got)
	}
}

// A peer state skips the probe: an account_usage entry from the heartbeat answer, newer than the local state, is
// taken as Claude's state, so maybeProbe sees it fresh and does not probe. An older or equal one is ignored.
func TestAPeerStateSkipsTheProbe(t *testing.T) {
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	writeTestFile(t, filepath.Join(cfg, ".claude.json"), `{"oauthAccount":{"accountUuid":"a","organizationUuid":"o"}}`)
	var probes atomic.Int32
	r := &Runner{Profile: testProfile(t, ""), agents: []machine.Agent{{Name: "claude"}}, beat: make(chan struct{}, 1),
		Now: func() time.Time { return now },
		ProbeUsage: func(context.Context) (machine.AgentUsage, error) {
			probes.Add(1)
			return machine.AgentUsage{State: machine.UsagePlan, Source: machine.UsageFromProbe, At: now}, nil
		}}
	r.dispatcher = &dispatch.Dispatcher{API: &flakyRemote{}, Sessions: &recSessions{}, MaxConcurrency: 5}
	r.dispatcher.SetBindings([]bindings.Binding{{Binding: machine.Binding{RunnerID: 1, Purpose: "code", Folder: repo,
		Agents: map[string]string{"code": "claude"}, MaxConcurrency: 5}}}, bindings.Allowed{Exact: []string{repo}})
	r.usageSeen("claude", machine.AgentUsage{State: machine.UsagePlan, Billing: machine.BillingSubscription, Source: machine.UsageFromSession, At: now.Add(-time.Hour)})

	r.accountsAnswered(&machine.HeartbeatResponse{AccountKeySalt: testAccountSalt})
	accts := r.agentAccounts(r.readAccounts())
	if len(accts) != 1 {
		t.Fatalf("agent_accounts = %+v", accts)
	}
	key := accts[0].AccountKey
	// Another machine's state for a different account is not ours.
	r.accountsAnswered(&machine.HeartbeatResponse{AccountKeySalt: testAccountSalt, AccountUsage: []machine.AccountUsage{
		{Agent: "claude", AccountKey: "ffffffffffffffffffffffffffffffff", State: machine.UsageOnCredit, At: now.Add(-time.Minute)}}})
	if u, _ := r.usageOf("claude"); u.Source != machine.UsageFromSession {
		t.Fatalf("another account's state was taken: %+v", u)
	}
	r.accountsAnswered(&machine.HeartbeatResponse{AccountKeySalt: testAccountSalt, AccountUsage: []machine.AccountUsage{
		{Agent: "claude", AccountKey: key, State: machine.UsageOnCredit, Billing: machine.BillingAPI, At: now.Add(-5 * time.Minute)}}})
	if u, _ := r.usageOf("claude"); u.State != machine.UsageOnCredit || u.Source != machine.UsageFromPeer {
		t.Fatalf("after a peer's state: %+v", u)
	}
	r.maybeProbe(context.Background())
	r.usage.wg.Wait()
	if n := probes.Load(); n != 0 {
		t.Errorf("probes with a fresh peer state = %d, want 0", n)
	}
	// The same or an older peer state again changes nothing.
	r.accountsAnswered(&machine.HeartbeatResponse{AccountKeySalt: testAccountSalt, AccountUsage: []machine.AccountUsage{
		{Agent: "claude", AccountKey: key, State: machine.UsagePlan, At: now.Add(-10 * time.Minute)}}})
	if u, _ := r.usageOf("claude"); u.State != machine.UsageOnCredit {
		t.Errorf("an older peer state replaced a newer one: %+v", u)
	}
	// Once the peer's state is stale, the probe runs again.
	now = now.Add(UsageProbeEvery)
	r.maybeProbe(context.Background())
	r.usage.wg.Wait()
	if n := probes.Load(); n != 1 {
		t.Errorf("probes once the peer state is stale = %d, want 1", n)
	}
}
