package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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
	_, err := r.browserReady(context.Background())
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

// Once the owner switches browsers, the last check says nothing about the one sessions use now.
func TestSwitchingToChromeChecksItAgain(t *testing.T) {
	own := false
	r := &Runner{Profile: testProfile(t, ""), state: &config.State{}, OwnChrome: func() bool { return own }, HoldChrome: freeChrome}
	r.CheckBrowser = func(context.Context, time.Duration) discovery.BrowserCheck {
		return discovery.BrowserCheck{Engine: discovery.BrowserChrome, Reason: discovery.BrowserChromeUnavailable}
	}
	r.browser.kick = make(chan struct{}, 1)
	r.browser.last = &config.BrowserState{Engine: "playwright", CheckedAt: r.now()}
	if st := r.browserStatus(); st.Status != machine.BrowserOK || st.Engine != "playwright" || len(r.browser.kick) != 0 {
		t.Fatalf("before: %+v", st)
	}
	own = true
	if st := r.browserStatus(); st.Status != machine.BrowserChecking || st.Engine != "chrome" || len(r.browser.kick) != 1 {
		t.Errorf("switched: %+v", st)
	}
	if _, err := r.browserReady(context.Background()); err == nil || err.Error() != "the QA browser does not work: the person's Chrome cannot be used" {
		t.Errorf("browserReady = %v", err)
	}
	if st := r.browserStatus(); st.Status != machine.BrowserFailed || st.Engine != "chrome" || *st.Reason != "chrome_unavailable" {
		t.Errorf("checked: %+v", st)
	}
}

// With the owner's Chrome, an offer is accepted only while Claude Code says the one browser connected is on this
// machine.
func TestAnOfferIsDeclinedUnlessTheOneChromeIsHere(t *testing.T) {
	const here, elsewhere = `{\"isLocal\":true}`, `{\"isLocal\":false}`
	answers := func(result string) string {
		return "read -r l; echo '{\"id\":1,\"result\":{}}'; read -r l; read -r l\ncat <<'EOT'\n{\"id\":2,\"result\":" + result + "}\nEOT\nexec sleep 60\n"
	}
	list := func(browsers string) string {
		return answers(`{"content":[{"type":"text","text":"[` + browsers + `]"}]}`)
	}
	look := discovery.LookPath
	t.Cleanup(func() { discovery.LookPath = look })
	for name, c := range map[string]struct {
		claude   string
		accepted bool
	}{
		"one here":            {list(here), true},
		"on another computer": {list(elsewhere), false},
		"more than one":       {list(here + "," + elsewhere), false},
		"not connected":       {answers(`{"content":[{"type":"text","text":"not connected"}],"_meta":{"com.anthropic/chrome-not-connected":true}}`), false},
		"timeout":             {"exec sleep 60\n", false},
		"no such flag":        {"echo \"error: unknown option\" >&2; exit 1\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			claude := filepath.Join(t.TempDir(), "claude")
			if err := os.WriteFile(claude, []byte("#!/bin/sh\n"+c.claude), 0o755); err != nil {
				t.Fatal(err)
			}
			discovery.LookPath = func(string) (string, error) { return claude, nil }
			r := &Runner{Profile: testProfile(t, ""), state: &config.State{}, beat: make(chan struct{}, 1), OwnChrome: func() bool { return true }, HoldChrome: freeChrome,
				CheckBrowser: func(ctx context.Context, limit time.Duration) discovery.BrowserCheck {
					if name == "timeout" {
						limit = time.Second
					}
					return discovery.CheckChrome(ctx, limit)
				}}
			r.dispatcher = &dispatch.Dispatcher{API: &flakyRemote{}, Sessions: &recSessions{}, MaxConcurrency: 5, BrowserReady: r.browserReady}
			r.dispatcher.SetBindings([]bindings.Binding{{Binding: machine.Binding{RunnerID: 1, Purpose: "qa-browser", MaxConcurrency: 1, Agents: map[string]string{"qa-browser": "claude"}}}}, bindings.Allowed{})
			_ = r.dispatcher.Handle(context.Background(), machine.Dispatch{DispatchID: 1, SessionID: 1, RunnerID: 1, Kind: "verify", Purpose: "qa-browser"})
			if got := len(r.dispatcher.Running()) == 1; got != c.accepted {
				t.Errorf("accepted %v, want %v", got, c.accepted)
			}
			st := r.browserStatus()
			if st.Engine != "chrome" || (st.Status == machine.BrowserOK) != c.accepted || (!c.accepted && (st.Reason == nil || *st.Reason != "chrome_unavailable")) {
				t.Errorf("status %+v", st)
			}
		})
	}
}

func freeChrome() (func(), error) { return func() {}, nil }

// A switch while the browser is being checked: the check says nothing about the one the session would use.
func TestASwitchDuringTheCheckDeclinesTheOffer(t *testing.T) {
	for _, own := range []bool{false, true} {
		released := 0
		r := &Runner{Profile: testProfile(t, ""), state: &config.State{}, OwnChrome: func() bool { return own },
			HoldChrome: func() (func(), error) { return func() { released++ }, nil },
			CheckBrowser: func(context.Context, time.Duration) discovery.BrowserCheck {
				return discovery.BrowserCheck{Engine: BrowserEngine(!own)}
			}}
		if _, err := r.browserReady(context.Background()); err == nil || (released == 1) != own {
			t.Errorf("own Chrome %v: %v, released %d", own, err, released)
		}
	}
}

// Two profiles' agents share the person's Chrome: while one checks it for an offer or runs a session in it, the other
// declines, and its own offers wait too.
func TestTwoProfilesShareOneChrome(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "config", "chrome.lock")
	entered, checked := make(chan struct{}, 9), make(chan struct{})
	profile := func(sess dispatch.Sessions) (*dispatch.Dispatcher, *flakyRemote) {
		remote := &flakyRemote{}
		r := &Runner{Profile: testProfile(t, ""), state: &config.State{}, OwnChrome: func() bool { return true },
			HoldChrome: func() (func(), error) { return discovery.HoldChrome(lock) },
			CheckBrowser: func(context.Context, time.Duration) discovery.BrowserCheck {
				entered <- struct{}{}
				<-checked
				return discovery.BrowserCheck{Engine: discovery.BrowserChrome}
			}}
		d := &dispatch.Dispatcher{API: remote, Sessions: sess, MaxConcurrency: 5, BrowserReady: r.browserReady}
		d.SetBindings([]bindings.Binding{{Binding: machine.Binding{RunnerID: 1, Purpose: "qa-browser", MaxConcurrency: 5, Agents: map[string]string{"qa-browser": "claude"}}}}, bindings.Allowed{})
		return d, remote
	}
	offer := func(d *dispatch.Dispatcher, id int64) {
		_ = d.Handle(context.Background(), machine.Dispatch{DispatchID: id, SessionID: id, RunnerID: 1, Kind: "verify", Purpose: "qa-browser"})
	}
	endable := &endableSessions{}
	a, acksA := profile(endable)
	b, acksB := profile(&recSessions{})
	first := make(chan struct{})
	go func() { offer(a, 1); close(first) }()
	<-entered
	offer(b, 2) // the first is not accepted yet
	close(checked)
	<-first
	offer(b, 3)
	offer(a, 4)
	if want := []bool{true, false}; !slices.Equal(acksA.acks, want) {
		t.Errorf("the first profile answered %v, want %v", acksA.acks, want)
	}
	if want := []bool{false, false}; !slices.Equal(acksB.acks, want) {
		t.Errorf("the second profile answered %v, want %v", acksB.acks, want)
	}
	endable.done()
	offer(b, 5)
	if !acksB.acks[2] {
		t.Error("the session ended and the other profile still cannot use Chrome")
	}
}

type endableSessions struct {
	recSessions
	done func()
}

func (s *endableSessions) Start(_ context.Context, _ dispatch.Session, done func()) error {
	s.done = done
	return nil
}
