package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// The rate_limit_event T3154 measured (claude 2.1.346) on a login over its weekly window, running on overage.
const claudeOverageEvent = `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1797141600,"rateLimitType":"seven_day","overageStatus":"allowed","overageResetsAt":1798761600,"isUsingOverage":true,"overageInUse":true,"unifiedWindows":{"seven_day":{"utilization":1,"resetsAt":1797141600,"status":"rejected","surpassedThreshold":1}}},"session_id":"s1"}`

// The one measured on 2026-12-13 on this machine's login, inside its plan.
const claudePlanEvent = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1797746400,"rateLimitType":"seven_day","overageStatus":"allowed","overageResetsAt":1798761600,"isUsingOverage":false,"unifiedWindows":{"seven_day":{"utilization":0.01,"resetsAt":1797746400,"status":"allowed"}}},"session_id":"s1"}`

const claudeInitLogin = `{"type":"system","subtype":"init","apiKeySource":"none","mcp_servers":[]}`

func TestClaudeRateLimitEvent(t *testing.T) {
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	u, ok := ClaudeRateLimit(claudeOverageEvent, at)
	if !ok || u.State != machine.UsageOnCredit || u.Billing != machine.BillingAPI || u.Until == nil || u.Until.Unix() != 1797141600 {
		t.Fatalf("overage event = %+v, %v", u, ok)
	}
	if len(u.Windows) != 1 || u.Windows[0].Name != "seven_day" || u.Windows[0].UsedPercent != 100 || u.Windows[0].ResetsAt.Unix() != 1797141600 {
		t.Errorf("windows = %+v", u.Windows)
	}
	u, ok = ClaudeRateLimit(claudePlanEvent, at)
	if !ok || u.State != machine.UsagePlan || u.Billing != machine.BillingSubscription || u.Until != nil {
		t.Errorf("plan event = %+v, %v", u, ok)
	}
	near := strings.Replace(claudePlanEvent, `"utilization":0.01`, `"utilization":0.93`, 1)
	if u, _ := ClaudeRateLimit(near, at); u.State != machine.UsageNearLimit || u.Until.Unix() != 1797746400 {
		t.Errorf("93%% used = %+v", u)
	}
	if _, ok := ClaudeRateLimit(claudeInitLogin, at); ok {
		t.Error("an init event read as a rate_limit_event")
	}
}

func observeClaude(lines ...string) Observed {
	var o Observed
	for _, l := range lines {
		Claude{}.Observe(l, &o)
	}
	return o
}

// A headless session is billed by its own events: on credit (overage) is api, inside the plan with a login is
// subscription, and a session that went on credit partway through is api as a whole.
func TestClaudeSessionBilling(t *testing.T) {
	m := &Manager{}
	s := dispatch.Session{ID: 1, Agent: "claude"}
	usage := &machine.Usage{SessionID: "s1", InputTokens: 10}
	dir := t.TempDir()
	var seen []machine.AgentUsage
	m.OnAgentUsage(func(agent string, u machine.AgentUsage) { seen = append(seen, u) })

	cases := []struct {
		name  string
		lines []string
		want  string
		state string
	}{
		{"on credit", []string{claudeInitLogin, claudeOverageEvent}, machine.BillingAPI, machine.UsageOnCredit},
		{"plan, login", []string{claudeInitLogin, claudePlanEvent}, machine.BillingSubscription, machine.UsagePlan},
		{"on credit partway", []string{claudeInitLogin, claudePlanEvent, claudeOverageEvent, claudePlanEvent}, machine.BillingAPI, machine.UsagePlan},
		{"api key", []string{`{"type":"system","subtype":"init","apiKeySource":"ANTHROPIC_API_KEY"}`, claudePlanEvent}, machine.BillingAPI, machine.UsagePlan},
	}
	for _, c := range cases {
		seen = nil
		got := m.billUsage(s, Claude{}, dir, observeClaude(c.lines...), usage, true, false)
		if got == nil || got.Billing != c.want || got.InputTokens != 10 {
			t.Errorf("%s: usage = %+v, want billing %s", c.name, got, c.want)
		}
		if len(seen) != 1 || seen[0].State != c.state {
			t.Errorf("%s: state passed on = %+v, want %s", c.name, seen, c.state)
		}
	}
	if usage.Billing != "" {
		t.Error("billUsage changed the observed usage in place")
	}
}

// An interactive session shows no usage state: it is billed by its transcript's credential, and api when the runner
// saw its agent on credit at its start or end. Its transcript's totals are sent, each message once.
func TestInteractiveClaudeSessionBilling(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	repo := t.TempDir()
	tr := filepath.Join(home, "projects", "x", "sess-1.jsonl")
	_ = os.MkdirAll(filepath.Dir(tr), 0o755)
	lines := []string{
		`{"type":"api-request-route","provider":"anthropic","credential":"login"}`,
		`{"type":"assistant","message":{"id":"m1","model":"claude-opus-5-5","usage":{"input_tokens":3,"cache_creation_input_tokens":100,"cache_read_input_tokens":1000,"output_tokens":7}}}`,
		`{"type":"assistant","message":{"id":"m1","model":"claude-opus-5-5","usage":{"input_tokens":3,"cache_creation_input_tokens":100,"cache_read_input_tokens":1000,"output_tokens":9}}}`,
		`{"type":"assistant","message":{"id":"m2","model":"claude-opus-5-5","usage":{"input_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":500,"output_tokens":2}}}`,
	}
	if err := os.WriteFile(tr, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if (Claude{}).TranscriptPath("sess-1") != tr {
		t.Fatalf("transcript path = %q", (Claude{}).TranscriptPath("sess-1"))
	}
	dir := t.TempDir()
	if err := updateMeta(dir, func(r *worktreeMeta) { r.AgentSession, r.Repo = "sess-1", repo }); err != nil {
		t.Fatal(err)
	}
	m := &Manager{}
	s := dispatch.Session{ID: 1, Agent: "claude"}
	onCredit := false
	m.UsageStateFrom(func(string) (machine.AgentUsage, bool) {
		if onCredit {
			return machine.AgentUsage{State: machine.UsageOnCredit}, true
		}
		return machine.AgentUsage{State: machine.UsagePlan}, true
	})
	got := m.billUsage(s, Claude{}, dir, Observed{}, nil, true, false)
	if got == nil || got.Billing != machine.BillingSubscription || got.SessionID != "sess-1" || got.InputTokens != 4 || got.OutputTokens != 11 ||
		got.CacheCreationInputTokens != 100 || got.CacheReadInputTokens != 1500 || got.Model != "claude-opus-5-5" {
		t.Errorf("plan: usage = %+v", got)
	}
	if got := m.billUsage(s, Claude{}, dir, Observed{}, nil, true, true); got.Billing != machine.BillingAPI {
		t.Errorf("on credit at start: billing = %s", got.Billing)
	}
	onCredit = true
	if got := m.billUsage(s, Claude{}, dir, Observed{}, nil, true, false); got.Billing != machine.BillingAPI {
		t.Errorf("on credit at the end: billing = %s", got.Billing)
	}
	onCredit = false
	lines[0] = `{"type":"api-request-route","provider":"anthropic","credential":"api_key"}`
	_ = os.WriteFile(tr, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	if got := m.billUsage(s, Claude{}, dir, Observed{}, nil, true, false); got.Billing != machine.BillingAPI {
		t.Errorf("api-key credential: billing = %s", got.Billing)
	}
}

func codexTokenCount(primary, secondary float64, hasCredits bool, reached string) string {
	r := "null"
	if reached != "" {
		r = `"` + reached + `"`
	}
	return fmt.Sprintf(`{"timestamp":"2026-12-12T10:00:00.000Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","primary":{"used_percent":%v,"window_minutes":300,"resets_at":1797150000},"secondary":{"used_percent":%v,"window_minutes":10080,"resets_at":1797600000},"credits":{"has_credits":%v,"unlimited":false,"balance":"5"},"plan_type":"plus","rate_limit_reached_type":%s}}}`,
		primary, secondary, hasCredits, r)
}

const codexPremium = `{"timestamp":"2026-12-12T10:00:01.000Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"limit_id":"premium","primary":null,"secondary":null}}}`

func writeRollout(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCodexUsageFromTheRollout(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)

	u := Codex{}.UsageIn(writeRollout(t, codexTokenCount(9, 11, false, ""), codexTokenCount(92, 40, false, ""), codexPremium))
	if u.State == nil || u.State.State != machine.UsageNearLimit || u.State.Until.Unix() != 1797150000 || u.Billing() != machine.BillingSubscription {
		t.Errorf("92%% used: %+v %+v", u, u.State)
	}
	if len(u.State.Windows) != 2 || u.State.Windows[0].Name != "primary" || u.State.Windows[0].UsedPercent != 92 {
		t.Errorf("windows = %+v", u.State.Windows)
	}

	u = Codex{}.UsageIn(writeRollout(t, codexTokenCount(100, 60, true, ""), codexTokenCount(30, 60, false, "")))
	if u.State.State != machine.UsagePlan || !u.UsedCredit || u.Billing() != machine.BillingAPI {
		t.Errorf("on credit partway: %+v %+v", u, u.State)
	}
	u = Codex{}.UsageIn(writeRollout(t, codexTokenCount(100, 60, true, "")))
	if u.State.State != machine.UsageOnCredit || u.State.Billing != machine.BillingAPI || u.State.Until.Unix() != 1797150000 {
		t.Errorf("full window with credits: %+v", u.State)
	}
	u = Codex{}.UsageIn(writeRollout(t, codexTokenCount(100, 60, false, "workspace_member_credits_depleted")))
	if u.Hard == nil || u.Hard.ResetsAt.Unix() != 1797150000 || u.UsedCredit {
		t.Errorf("credits depleted: %+v", u)
	}

	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	u = Codex{}.UsageIn(writeRollout(t, codexTokenCount(9, 11, false, "")))
	if !u.APIKey || u.Billing() != machine.BillingAPI || u.State.Billing != machine.BillingAPI || u.State.State != machine.UsagePlan {
		t.Errorf("api key: %+v %+v", u, u.State)
	}
}

func TestReadClaudeProbe(t *testing.T) {
	at := time.Now()
	out := strings.Join([]string{`{"type":"system","subtype":"hook_started"}`, claudeInitLogin, `{"type":"assistant"}`, claudeOverageEvent, `{"type":"result"}`}, "\n")
	u, ok := ReadClaudeProbe(out, at)
	if !ok || u.State != machine.UsageOnCredit || u.Source != machine.UsageFromProbe {
		t.Errorf("probe = %+v, %v", u, ok)
	}
	u, ok = ReadClaudeProbe(`{"type":"system","subtype":"init","apiKeySource":"ANTHROPIC_API_KEY"}`+"\n"+`{"type":"result"}`, at)
	if !ok || u.State != machine.UsagePlan || u.Billing != machine.BillingAPI {
		t.Errorf("api key probe = %+v, %v", u, ok)
	}
	if _, ok := ReadClaudeProbe(claudeInitLogin, at); ok {
		t.Error("a probe with no rate_limit_event and a login gave a state")
	}
}
