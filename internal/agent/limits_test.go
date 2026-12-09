package agent

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/session"
)

// limitSessions is a dispatch.Sessions that runs nothing and hands out the runner's usage limit callback.
type limitSessions struct {
	dispatch.Unsupported
	mu sync.Mutex
	cb func(agent string, limit session.UsageLimit)
}

func (l *limitSessions) OnUsageLimit(f func(agent string, limit session.UsageLimit)) {
	l.mu.Lock()
	l.cb = f
	l.mu.Unlock()
}

func (l *limitSessions) callback() func(agent string, limit session.UsageLimit) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cb
}

func (r *recordingHeartbeats) lastLimits() ([]machine.AgentLimit, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sent) == 0 {
		return nil, false
	}
	return r.sent[len(r.sent)-1].AgentLimits, true
}

// G289: after a session's codex hit its usage limit, every heartbeat carries agent_limits for codex with its reset time
// (sent at once, not on the next beat), until resets_at passes; the heartbeats after it carry [] again.
func TestTheHeartbeatReportsAnAgentsUsageLimitUntilItResets(t *testing.T) {
	p := testProfile(t, "")
	sessions := &limitSessions{}
	api := &recordingHeartbeats{}
	start := time.Date(2026, 12, 9, 20, 53, 3, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(start.UnixNano())
	r := &Runner{
		Profile: p, MachineID: "1", API: api, Sessions: sessions, Sleep: shortSleeps,
		Now: func() time.Time { return time.Unix(0, clock.Load()) },
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Loop(ctx) }()

	until(t, "the runner to listen for usage limits", func() bool { return sessions.callback() != nil })
	until(t, "a first heartbeat", func() bool { _, ok := api.lastLimits(); return ok })
	if l, _ := api.lastLimits(); l == nil || len(l) != 0 {
		t.Fatalf("agent_limits before any limit = %#v, want []", l)
	}
	resets := time.Unix(1796856844, 0) // 19:54:04 -03, T2466's primary window
	msg := "You’ve hit your usage limit. … or try again at 7:54 PM."
	sessions.callback()("codex", session.UsageLimit{Message: msg, ResetsAt: resets})
	until(t, "a heartbeat with codex limited", func() bool {
		l, _ := api.lastLimits()
		return len(l) == 1 && l[0].Agent == "codex" && l[0].ResetsAt != nil && l[0].ResetsAt.Equal(resets) &&
			l[0].Message == msg && l[0].At.Equal(start)
	})

	clock.Store(resets.Add(-time.Second).UnixNano())
	time.Sleep(50 * time.Millisecond)
	if l, _ := api.lastLimits(); len(l) != 1 {
		t.Fatalf("agent_limits a second before the reset = %+v, want codex still limited", l)
	}
	clock.Store(resets.UnixNano())
	until(t, "a heartbeat with no limit once resets_at passed", func() bool {
		l, _ := api.lastLimits()
		return l != nil && len(l) == 0
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Loop = %v", err)
	}
}

// A limit that came with no reset time is reported, with resets_at null, for UsageLimitFallback; a later limit never
// moves a known reset time earlier.
func TestAUsageLimitWithNoResetTimeLastsTheFallback(t *testing.T) {
	now := time.Date(2026, 12, 9, 21, 0, 0, 0, time.UTC)
	r := &Runner{Now: func() time.Time { return now }}
	r.limitHit("claude", session.UsageLimit{Message: "You've hit your limit"})
	l := r.limits.snapshot(now.Add(UsageLimitFallback - time.Second))
	if len(l) != 1 || l[0].Agent != "claude" || l[0].ResetsAt != nil {
		t.Fatalf("agent_limits = %+v, want claude with no resets_at", l)
	}
	if l := r.limits.snapshot(now.Add(UsageLimitFallback)); len(l) != 0 {
		t.Errorf("agent_limits after the fallback = %+v, want none", l)
	}

	late := now.Add(5 * time.Hour)
	r.limitHit("codex", session.UsageLimit{ResetsAt: late})
	r.limitHit("codex", session.UsageLimit{ResetsAt: now.Add(time.Hour)})
	if l := r.limits.snapshot(now); len(l) != 1 || !l[0].ResetsAt.Equal(late) {
		t.Errorf("agent_limits = %+v, want codex until %v", l, late)
	}
}
