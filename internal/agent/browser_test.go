package agent

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/machine"
)

func TestBrowserStatus(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 5e8, time.FixedZone("", -3*3600))
	seen := func(reason string, ago time.Duration) *config.BrowserState {
		return &config.BrowserState{Reason: reason, Message: "/home/ana/x", Engine: "playwright", CheckedAt: now.Add(-ago)}
	}
	for _, c := range []struct {
		name string
		last *config.BrowserState
		want string
	}{
		{"no check yet", nil, `{"status":"checking","reason":null,"engine":"playwright","checked_at":null}`},
		{"works", seen("", 0), `{"status":"ok","reason":null,"engine":"playwright","checked_at":"2026-12-30T15:00:00Z"}`},
		{"45 minutes old", seen("", 45*time.Minute), `{"status":"ok","reason":null,"engine":"playwright","checked_at":"2026-12-30T14:15:00Z"}`},
		{"older", seen("", 46*time.Minute), `{"status":"checking","reason":null,"engine":"playwright","checked_at":"2026-12-30T14:14:00Z"}`},
		{"failed", seen("sandbox_blocked", time.Hour), `{"status":"failed","reason":"sandbox_blocked","engine":"playwright","checked_at":"2026-12-30T14:00:00Z"}`},
	} {
		got, _ := json.Marshal(BrowserStatusOf(c.last, "playwright", now))
		if string(got) != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

// The browser is checked every 3 minutes while it does not work and every 30 while it does.
func TestBrowserCheckSchedule(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := []string{discovery.BrowserNotInstalled, discovery.BrowserTimeout, "", "", discovery.BrowserSandboxBlocked}
	var waits []time.Duration
	n := 0
	r := &Runner{Profile: testProfile(t, ""), state: &config.State{}, Sleep: fakeSleep(&waits, len(results), cancel),
		CheckBrowser: func(context.Context, time.Duration) discovery.BrowserCheck {
			n++
			return discovery.BrowserCheck{Reason: results[n-1]}
		}}
	if err := r.browserLoop(ctx); err != nil {
		t.Fatal(err)
	}
	const fast, slow = 3 * time.Minute, 30 * time.Minute
	if want := []time.Duration{fast, fast, slow, slow, fast}; !slices.Equal(waits, want) {
		t.Errorf("waits = %v, want %v", waits, want)
	}
}

// A check that hangs holds no heartbeat: they go on saying checking, and the result goes out once it is there.
func TestABrowserCheckNeverHoldsTheHeartbeat(t *testing.T) {
	f := newFakeCollie(t)
	f.cableDown = true
	r, _, _ := setup(t, f)
	release := make(chan struct{})
	r.CheckBrowser = func(ctx context.Context, _ time.Duration) discovery.BrowserCheck {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return discovery.BrowserCheck{Reason: discovery.BrowserLaunchFailed, Message: "/home/ana/secret"}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Loop(ctx) }()
	defer func() { cancel(); <-done }()
	last := func() (int, *machine.BrowserStatus) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.heartbeats) == 0 {
			return 0, nil
		}
		return len(f.heartbeats), f.heartbeats[len(f.heartbeats)-1].Browser
	}
	waitFor(t, "3 heartbeats with the check hanging", func() bool {
		n, b := last()
		return n >= 3 && b != nil && b.Status == machine.BrowserChecking
	})
	close(release)
	waitFor(t, "the failure in the heartbeat", func() bool {
		_, b := last()
		return b != nil && b.Status == machine.BrowserFailed && *b.Reason == discovery.BrowserLaunchFailed
	})
	waitFor(t, "the failure in the state", func() bool {
		st, _ := r.Profile.LoadState()
		return st.Browser != nil && st.Browser.Message == "/home/ana/secret"
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	if caps := string(f.rawHBs[0]["capabilities"]); caps != `{"dispatch_agent":true,"qa_browser":true}` {
		t.Errorf("capabilities = %s", caps)
	}
}

// A QA use that appears, and a last good check gone stale (the machine slept), have the browser checked without
// waiting for the schedule.
func TestTheBrowserIsCheckedOnANewQAUseAndWhenStale(t *testing.T) {
	var checks atomic.Int32
	var mu sync.Mutex
	now := time.Now()
	r := &Runner{Profile: testProfile(t, ""), state: &config.State{},
		Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		// Only a kick ends a wait.
		Sleep: func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() },
		CheckBrowser: func(context.Context, time.Duration) discovery.BrowserCheck {
			checks.Add(1)
			return discovery.BrowserCheck{}
		}}
	r.browser.kick = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.browserLoop(ctx) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "the check at start", func() bool { return checks.Load() == 1 && r.lastBrowser() != nil })

	code := bindings.Binding{Binding: machine.Binding{RunnerID: 1, Purpose: "code"}}
	qa := bindings.Binding{Binding: machine.Binding{RunnerID: 2, Purpose: "qa-browser"}}
	r.noteQABindings([]bindings.Binding{code})
	r.noteQABindings([]bindings.Binding{code, qa})
	waitFor(t, "the check for the new use", func() bool { return checks.Load() == 2 })
	r.noteQABindings([]bindings.Binding{code, qa})
	time.Sleep(50 * time.Millisecond)
	if n := checks.Load(); n != 2 {
		t.Fatalf("%d checks, want 2: only a new QA use asks for one", n)
	}

	mu.Lock()
	now = now.Add(time.Hour)
	mu.Unlock()
	if st := r.browserStatus(); st.Status != machine.BrowserChecking {
		t.Errorf("status after an hour = %s", st.Status)
	}
	waitFor(t, "the check of a stale browser", func() bool { return checks.Load() == 3 && r.browserStatus().Status == machine.BrowserOK })
}
