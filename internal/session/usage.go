package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// NearLimitPercent is the share of a usage window (in percent) from which an agent counts as near its limit: collie
// can move work away before the agent stops.
const NearLimitPercent = 90

// UsageUnknownFor is how long a near_limit or on_credit state whose lifting time is unknown is expected to last.
const UsageUnknownFor = time.Hour

// SessionUsage is what a session's own output and transcript told about its agent's usage: the last usage state it
// showed (nil when none), whether it ran on credit (overage, Codex credits) at any point, and whether it ran on an API
// key. Hard is a hard limit the state showed (Codex credits depleted), reported like a usage limit.
type SessionUsage struct {
	State      *machine.AgentUsage
	UsedCredit bool
	APIKey     bool
	Hard       *UsageLimit
}

// Billing is how the session is billed: api when it ran on an API key or on credit at any point (the whole session,
// on purpose: it overestimates spend rather than hide it), subscription otherwise.
func (u SessionUsage) Billing() string {
	if u.UsedCredit || u.APIKey {
		return machine.BillingAPI
	}
	return machine.BillingSubscription
}

// UsageReader is an Adapter that can read its agent's usage state and billing from a session's transcript
// (TranscriptSource) at its end.
type UsageReader interface {
	UsageIn(transcript string) SessionUsage
}

// TokenReader is an Adapter that can add up a session's token usage from its transcript, for an agent whose output
// reports none (an interactive Claude session).
type TokenReader interface {
	TokensIn(transcript string) *machine.Usage
}

// TokensIn adds up the usage of every assistant message of a Claude transcript (each message once, by its id: a
// message split over several lines repeats its usage), as the session reports it itself with report_progress: the
// same cumulative totals, so collie charges nothing twice. Nil when it holds none.
func (Claude) TokensIn(path string) *machine.Usage {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	type tokens struct {
		InputTokens              int64 `json:"input_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
	}
	seen := map[string]tokens{}
	order := 0
	model := ""
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte(`"usage"`)) || !bytes.Contains(line, []byte(`"assistant"`)) {
			continue
		}
		var e struct {
			Type    string `json:"type"`
			Message *struct {
				ID    string  `json:"id"`
				Model string  `json:"model"`
				Usage *tokens `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.Message == nil || e.Message.Usage == nil || e.Message.Model == "<synthetic>" {
			continue
		}
		id := e.Message.ID
		if id == "" {
			order++
			id = fmt.Sprintf("#%d", order)
		}
		seen[id] = *e.Message.Usage
		if e.Message.Model != "" {
			model = e.Message.Model
		}
	}
	if len(seen) == 0 {
		return nil
	}
	u := &machine.Usage{SessionID: strings.TrimSuffix(filepath.Base(path), ".jsonl"), Model: model}
	for _, t := range seen {
		u.InputTokens += t.InputTokens
		u.CacheCreationInputTokens += t.CacheCreationInputTokens
		u.CacheReadInputTokens += t.CacheReadInputTokens
		u.OutputTokens += t.OutputTokens
	}
	return u
}

// claudeRateLimit is Claude Code's rate_limit_event (headless stream-json): the plan's usage as the API's headers told
// it, right after init and again when it changes.
type claudeRateLimit struct {
	Type string `json:"type"`
	Info *struct {
		Status          string  `json:"status"`
		ResetsAt        int64   `json:"resetsAt"`
		RateLimitType   string  `json:"rateLimitType"`
		OverageStatus   string  `json:"overageStatus"`
		OverageResetsAt int64   `json:"overageResetsAt"`
		IsUsingOverage  bool    `json:"isUsingOverage"`
		OverageInUse    bool    `json:"overageInUse"`
		Utilization     float64 `json:"utilization"`
		UnifiedWindows  map[string]struct {
			Utilization float64 `json:"utilization"`
			ResetsAt    int64   `json:"resetsAt"`
			Status      string  `json:"status"`
		} `json:"unifiedWindows"`
	} `json:"rate_limit_info"`
}

// ClaudeRateLimit reads a rate_limit_event line into a usage state seen at at; ok is false for any other line. On
// credit when Claude says it uses overage (extra usage, billed); near_limit when a window is at NearLimitPercent or
// more, or Claude warns; plan otherwise. Until is when the window that stopped the plan resets (on credit), or the
// fullest window's reset (near limit).
func ClaudeRateLimit(line string, at time.Time) (machine.AgentUsage, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") || !strings.Contains(line, `"rate_limit_event"`) {
		return machine.AgentUsage{}, false
	}
	var e claudeRateLimit
	if json.Unmarshal([]byte(line), &e) != nil || e.Type != "rate_limit_event" || e.Info == nil {
		return machine.AgentUsage{}, false
	}
	info := e.Info
	u := machine.AgentUsage{Agent: "claude", State: machine.UsagePlan, Billing: machine.BillingSubscription,
		Windows: []machine.UsageWindow{}, Source: machine.UsageFromSession, At: at.UTC()}
	names := make([]string, 0, len(info.UnifiedWindows))
	for name := range info.UnifiedWindows {
		names = append(names, name)
	}
	slices.Sort(names)
	var fullest float64
	var fullestResets, rejectedResets int64
	for _, name := range names {
		w := info.UnifiedWindows[name]
		pct := w.Utilization * 100
		u.Windows = append(u.Windows, machine.UsageWindow{Name: name, UsedPercent: pct, ResetsAt: unixTime(w.ResetsAt)})
		if pct >= fullest {
			fullest, fullestResets = pct, w.ResetsAt
		}
		if w.Status == "rejected" && w.ResetsAt > rejectedResets {
			rejectedResets = w.ResetsAt
		}
	}
	if len(names) == 0 && info.RateLimitType != "" {
		pct := info.Utilization * 100
		if info.Status == "rejected" && pct < 100 {
			pct = 100
		}
		u.Windows = append(u.Windows, machine.UsageWindow{Name: info.RateLimitType, UsedPercent: pct, ResetsAt: unixTime(info.ResetsAt)})
		fullest, fullestResets = pct, info.ResetsAt
	}
	switch {
	case info.IsUsingOverage || info.OverageInUse:
		u.State = machine.UsageOnCredit
		u.Billing = machine.BillingAPI
		u.Until = firstTime(rejectedResets, info.ResetsAt, info.OverageResetsAt)
	case fullest >= NearLimitPercent || info.Status == "allowed_warning":
		u.State = machine.UsageNearLimit
		u.Until = firstTime(fullestResets, info.ResetsAt)
	}
	if u.State != machine.UsagePlan && u.Until == nil {
		t := u.At.Add(UsageUnknownFor)
		u.Until = &t
	}
	return u, true
}

// claudeAPIKeySource reads a headless init event's apiKeySource: whether the session runs on an API key (any source
// but none; an empty or missing one is a claude.ai login). ok is false for any other line.
func claudeAPIKeySource(line string) (apiKey, ok bool) {
	var e struct {
		Type         string  `json:"type"`
		Subtype      string  `json:"subtype"`
		APIKeySource *string `json:"apiKeySource"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(line)), &e) != nil || e.Type != "system" || e.Subtype != "init" {
		return false, false
	}
	return e.APIKeySource != nil && !loginCredential(*e.APIKeySource), true
}

// loginCredential says whether a Claude Code credential or apiKeySource value is a claude.ai login, not an API key:
// "login" and "none" are the values measured with a login (2.1.346); the API-key values were not measured, so any
// other non-empty value counts as an API key.
func loginCredential(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "login", "none", "oauth", "claude.ai", "claudeai":
		return true
	}
	return false
}

// UsageIn reads a Claude transcript: an interactive session's lines say which credential each request used
// (api-request-route), and a headless one may carry rate_limit_event lines. Interactive transcripts hold no overage
// data: the runner's cached state covers that.
func (Claude) UsageIn(path string) SessionUsage {
	var u SessionUsage
	for _, line := range readTail(path) {
		switch {
		case strings.Contains(line, `"api-request-route"`):
			var e struct {
				Type       string `json:"type"`
				Credential string `json:"credential"`
			}
			if json.Unmarshal([]byte(line), &e) == nil && e.Type == "api-request-route" && !loginCredential(e.Credential) {
				u.APIKey = true
			}
		case strings.Contains(line, `"rate_limit_event"`):
			if st, ok := ClaudeRateLimit(line, time.Now()); ok {
				u.State = &st
				if st.State == machine.UsageOnCredit {
					u.UsedCredit = true
				}
			}
		}
	}
	return u
}

// UsageIn reads a Codex rollout's token_count events (limit_id "codex"; the final "premium" one has no windows): the
// last one gives the state, any on credit makes the session billed api, as does an API-key login ($CODEX_HOME/
// auth.json auth_mode apikey).
func (Codex) UsageIn(path string) SessionUsage {
	u := SessionUsage{APIKey: CodexAPIKey()}
	for _, line := range readTail(path) {
		if !strings.Contains(line, `"rate_limits"`) {
			continue
		}
		st, hard, ok := codexRateLimits(line)
		if !ok {
			continue
		}
		u.State, u.Hard = &st, hard
		if st.State == machine.UsageOnCredit {
			u.UsedCredit = true
		}
	}
	if u.State != nil && u.APIKey {
		u.State.Billing = machine.BillingAPI
	}
	return u
}

// codexRateLimitsLine is the part of a rollout's token_count event that carries the plan's usage.
type codexRateLimitsLine struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Payload   struct {
		Type       string `json:"type"`
		RateLimits *struct {
			LimitID   string            `json:"limit_id"`
			Primary   *codexUsageWindow `json:"primary"`
			Secondary *codexUsageWindow `json:"secondary"`
			Credits   *struct {
				HasCredits bool `json:"has_credits"`
				Unlimited  bool `json:"unlimited"`
			} `json:"credits"`
			RateLimitReachedType *string `json:"rate_limit_reached_type"`
		} `json:"rate_limits"`
	} `json:"payload"`
}

type codexUsageWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	WindowMinutes int     `json:"window_minutes"`
	ResetsAt      int64   `json:"resets_at"`
}

// codexRateLimits reads one rollout line with the plan's usage (event_msg token_count, limit_id "codex"); ok is false
// for any other. near_limit when a window is at NearLimitPercent or more; on_credit when a window is full and the
// account has credits (or unlimited ones): turns then go on, paid. A rate_limit_reached_type ending in
// credits_depleted is a hard limit: hard says so, with when the full windows reset. The on-credit shape was inferred
// (no sample was taken while on credit).
func codexRateLimits(line string) (u machine.AgentUsage, hard *UsageLimit, ok bool) {
	var e codexRateLimitsLine
	if json.Unmarshal([]byte(strings.TrimSpace(line)), &e) != nil || e.Type != "event_msg" || e.Payload.Type != "token_count" {
		return u, nil, false
	}
	rl := e.Payload.RateLimits
	if rl == nil || rl.LimitID != "codex" || (rl.Primary == nil && rl.Secondary == nil) {
		return u, nil, false
	}
	at, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	if err != nil {
		at = time.Now()
	}
	u = machine.AgentUsage{Agent: "codex", State: machine.UsagePlan, Billing: machine.BillingSubscription,
		Windows: []machine.UsageWindow{}, Source: machine.UsageFromSession, At: at.UTC()}
	var fullest float64
	var fullestResets, fullResets int64
	for _, w := range []struct {
		name string
		w    *codexUsageWindow
	}{{"primary", rl.Primary}, {"secondary", rl.Secondary}} {
		if w.w == nil {
			continue
		}
		u.Windows = append(u.Windows, machine.UsageWindow{Name: w.name, UsedPercent: w.w.UsedPercent, ResetsAt: unixTime(w.w.ResetsAt)})
		if w.w.UsedPercent >= fullest {
			fullest, fullestResets = w.w.UsedPercent, w.w.ResetsAt
		}
		if w.w.UsedPercent >= 100 && w.w.ResetsAt > fullResets {
			fullResets = w.w.ResetsAt
		}
	}
	credits := rl.Credits != nil && (rl.Credits.HasCredits || rl.Credits.Unlimited)
	reached := ""
	if rl.RateLimitReachedType != nil {
		reached = *rl.RateLimitReachedType
	}
	switch {
	case strings.HasSuffix(reached, "credits_depleted"):
		hard = &UsageLimit{Message: "codex " + reached}
		if t := unixTime(fullResets); t != nil {
			hard.ResetsAt = *t
		}
		u.Until = unixTime(fullResets)
		u.State = machine.UsageNearLimit // limited: agent_limits carries it; nothing runs on credit
	case fullest >= 100 && credits:
		u.State, u.Billing = machine.UsageOnCredit, machine.BillingAPI
		u.Until = unixTime(fullResets)
	case fullest >= NearLimitPercent:
		u.State = machine.UsageNearLimit
		u.Until = unixTime(fullestResets)
	}
	if u.State != machine.UsagePlan && u.Until == nil {
		t := u.At.Add(UsageUnknownFor)
		u.Until = &t
	}
	return u, hard, true
}

// CodexAPIKey says whether codex is logged in with an API key: $CODEX_HOME/auth.json (default ~/.codex) has auth_mode
// apikey. A missing or unreadable file is a ChatGPT login, as is any other mode.
func CodexAPIKey() bool {
	b, err := os.ReadFile(filepath.Join(codexHome(), "auth.json"))
	if err != nil {
		return false
	}
	var a struct {
		AuthMode string `json:"auth_mode"`
	}
	if json.Unmarshal(b, &a) != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.AuthMode), "apikey")
}

// codexHome is $CODEX_HOME, or ~/.codex.
func codexHome() string {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

func unixTime(sec int64) *time.Time {
	if sec <= 0 {
		return nil
	}
	t := time.Unix(sec, 0).UTC()
	return &t
}

// firstTime is the first of the unix times that is set, or nil.
func firstTime(secs ...int64) *time.Time {
	for _, s := range secs {
		if t := unixTime(s); t != nil {
			return t
		}
	}
	return nil
}

// ClaudeProbeArgs is the cheapest Claude Code call that shows the plan's usage: one haiku turn with no tools, no MCP
// server and nothing kept on disk, whose stream-json output carries a rate_limit_event (about $0.0007, 2 s).
var ClaudeProbeArgs = []string{"-p", "ok", "--model", "haiku", "--tools", "", "--strict-mcp-config", "--no-session-persistence",
	"--output-format", "stream-json", "--verbose"}

// ClaudeProbeTimeout bounds one probe.
const ClaudeProbeTimeout = 90 * time.Second

// ProbeClaudeUsage runs the probe (ClaudeProbeArgs) in a scratch dir and reads Claude's usage state from it: an
// interactive session never shows it. Logged in with an API key, Claude sends no rate_limit_event: the state is then
// plan, billed api.
func ProbeClaudeUsage(ctx context.Context) (machine.AgentUsage, error) {
	ctx, cancel := context.WithTimeout(ctx, ClaudeProbeTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "poimo-agent-probe-")
	if err != nil {
		return machine.AgentUsage{}, err
	}
	defer os.RemoveAll(dir)
	cmd := exec.CommandContext(ctx, "claude", ClaudeProbeArgs...)
	cmd.Dir = dir
	cmd.Stdin = nil
	out, err := cmd.Output()
	u, ok := ReadClaudeProbe(string(out), time.Now())
	if ok {
		return u, nil
	}
	if err != nil {
		return machine.AgentUsage{}, fmt.Errorf("claude usage probe: %w", err)
	}
	return machine.AgentUsage{}, errors.New("claude usage probe: no rate_limit_event in its output")
}

// ReadClaudeProbe reads the probe's output: its last rate_limit_event, or plan billed api when its init event says it
// runs on an API key and no event came.
func ReadClaudeProbe(out string, at time.Time) (machine.AgentUsage, bool) {
	var (
		found  *machine.AgentUsage
		apiKey bool
	)
	for _, line := range strings.Split(out, "\n") {
		if k, ok := claudeAPIKeySource(line); ok {
			apiKey = k
			continue
		}
		if u, ok := ClaudeRateLimit(line, at); ok {
			found = &u
		}
	}
	switch {
	case found != nil:
		found.Source = machine.UsageFromProbe
		if apiKey {
			found.Billing = machine.BillingAPI
		}
		return *found, true
	case apiKey:
		return machine.AgentUsage{Agent: "claude", State: machine.UsagePlan, Billing: machine.BillingAPI,
			Windows: []machine.UsageWindow{}, Source: machine.UsageFromProbe, At: at.UTC()}, true
	}
	return machine.AgentUsage{}, false
}
