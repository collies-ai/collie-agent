package agent

import (
	"context"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// A browser that worked at its last check and broke since: the offer is declined, in words with nothing of this machine,
// and the next heartbeat, asked for now, says failed.
func TestABrowserThatBrokeSinceItsLastCheckDeclinesTheOffer(t *testing.T) {
	remote := &flakyRemote{}
	var limits []time.Duration
	reason := discovery.BrowserLaunchFailed
	r := &Runner{Profile: testProfile(t, ""), state: &config.State{}, beat: make(chan struct{}, 1),
		CheckBrowser: func(_ context.Context, limit time.Duration) discovery.BrowserCheck {
			limits = append(limits, limit)
			return discovery.BrowserCheck{Reason: reason, Message: "/home/ana/secret"}
		}}
	r.browser.last = &config.BrowserState{Engine: "playwright", CheckedAt: r.now()}
	if st := r.browserStatus(); st.Status != machine.BrowserOK {
		t.Fatalf("status before = %+v", st)
	}
	sess := &recSessions{}
	r.dispatcher = &dispatch.Dispatcher{API: remote, Sessions: sess, MaxConcurrency: 5, BrowserReady: r.browserReady}
	r.dispatcher.SetBindings([]bindings.Binding{{Binding: machine.Binding{RunnerID: 1, Purpose: "qa-browser", MaxConcurrency: 1, Agents: map[string]string{"qa-browser": "claude"}}}}, bindings.Allowed{})
	err := r.browserReady(context.Background())
	if err == nil || err.Error() != "the QA browser does not work: the browser does not start" {
		t.Errorf("browserReady = %v", err)
	}
	_ = r.dispatcher.Handle(context.Background(), machine.Dispatch{DispatchID: 1, SessionID: 1, RunnerID: 1, Kind: "verify", Purpose: "qa-browser"})
	if got := r.dispatcher.Running(); len(got) != 0 {
		t.Errorf("running %v", got)
	}
	if st := r.browserStatus(); st.Status != machine.BrowserFailed || *st.Reason != discovery.BrowserLaunchFailed {
		t.Errorf("status after = %+v", st)
	}
	select {
	case <-r.beat:
	default:
		t.Error("no heartbeat was asked for")
	}
	if len(limits) != 2 || limits[1] != 10*time.Second {
		t.Errorf("limits = %v", limits)
	}
	reason = ""
	_ = r.dispatcher.Handle(context.Background(), machine.Dispatch{DispatchID: 2, SessionID: 2, RunnerID: 1, Kind: "verify", Purpose: "qa-browser"})
	if got := r.dispatcher.Running(); len(got) != 1 {
		t.Errorf("a working browser: running %v", got)
	}
}
