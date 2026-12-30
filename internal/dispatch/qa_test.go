package dispatch

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/machine"
)

func qaBinding(runner int64, codebase string, max int) bindings.Binding {
	return bindings.Binding{Binding: machine.Binding{RunnerID: runner, Project: "shop", Codebase: codebase, Purpose: "qa-browser",
		Folder: "/etc", Agents: map[string]string{"qa-browser": "claude"}, MaxConcurrency: max}}
}

func qaOffer(id, runner int64, codebase string) machine.Dispatch {
	return machine.Dispatch{DispatchID: id, SessionID: id, RunnerID: runner, Kind: "verify", Purpose: "qa-browser", Reference: "5", Project: "shop", Codebase: codebase}
}

// One binding of a codebase and one of the whole project take their checks with no folder at all, on a machine that
// allows none.
func TestQAOffersNeedNoFolder(t *testing.T) {
	api, sess := &fakeAPI{}, &fakeSessions{}
	checks, ended := 0, 0
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 4, QAEnded: func() { ended++ },
		BrowserReady: func(context.Context) (QABrowser, error) { checks++; return QABrowser{}, nil }}
	d.SetBindings([]bindings.Binding{qaBinding(1, "web", 1), qaBinding(2, "", 2)}, bindings.Allowed{})
	for _, o := range []machine.Dispatch{qaOffer(1, 1, "web"), qaOffer(2, 2, "api"), qaOffer(3, 2, "web")} {
		if err := d.Handle(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	if len(sess.started) != 3 || checks != 3 {
		t.Fatalf("%d sessions, %d browser checks, acks %+v", len(sess.started), checks, api.acks)
	}
	for _, s := range sess.started {
		if s.Binding.Folder != "" || s.Agent != "claude" {
			t.Errorf("session %d: folder %q, agent %q", s.ID, s.Binding.Folder, s.Agent)
		}
	}
	// The binding's own limit holds, and the browser is not opened for an offer that is declined anyway.
	_ = d.Handle(context.Background(), qaOffer(4, 1, "web"))
	if a := api.acks[3]; a.Accept || !strings.Contains(a.Reason, "binding at capacity") || checks != 3 {
		t.Errorf("ack %+v after %d checks", a, checks)
	}
	sess.done[sess.started[0].ID]()
	if ended != 1 {
		t.Errorf("QAEnded called %d times", ended)
	}
}

func TestQACountsAgainstTheMachine(t *testing.T) {
	api, sess := &fakeAPI{}, &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 1, BrowserReady: func(context.Context) (QABrowser, error) { return QABrowser{}, nil }}
	d.SetBindings([]bindings.Binding{qaBinding(1, "", 5)}, bindings.Allowed{})
	_ = d.Handle(context.Background(), qaOffer(1, 1, "web"))
	_ = d.Handle(context.Background(), qaOffer(2, 1, "web"))
	if len(sess.started) != 1 || api.acks[1].Accept || !strings.Contains(api.acks[1].Reason, "machine at capacity") {
		t.Errorf("acks %+v", api.acks)
	}
}

func TestOnlyAQABindingTakesQA(t *testing.T) {
	api, sess := &fakeAPI{}, &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 9, BrowserReady: func(context.Context) (QABrowser, error) { return QABrowser{}, nil }}
	code := binding(1, "/code/collie", 9)
	code.Agents["qa-browser"] = "claude"
	setBindings(t, d, []bindings.Binding{code, qaBinding(2, "web", 9)})
	_ = d.Handle(context.Background(), qaOffer(1, 1, "web"))
	for i, purpose := range []string{"code", "", "research", "reviewer", "ops", "loop", "coordinator"} {
		o := qaOffer(int64(10+i), 2, "web")
		o.Purpose = purpose
		_ = d.Handle(context.Background(), o)
	}
	for _, a := range api.acks {
		if a.Accept || !strings.Contains(a.Reason, "does not take") {
			t.Errorf("ack %+v", a)
		}
	}
	if len(api.acks) != 8 || len(sess.started) != 0 {
		t.Errorf("%d acks, %d sessions", len(api.acks), len(sess.started))
	}
}

// Only a check is QA work, and the agent it names is not replaced by another: both are declined before the browser opens.
func TestAQAOfferOfOtherWorkOrAnotherAgentIsDeclined(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*machine.Dispatch)
		reason string
	}{
		"a goal's work": {func(m *machine.Dispatch) { m.Kind = "work_goal" }, `a QA session only verifies: it does not take a "work_goal" dispatch`},
		"no kind":       {func(m *machine.Dispatch) { m.Kind = "" }, `a QA session only verifies: it does not take a "" dispatch`},
		"codex":         {func(m *machine.Dispatch) { m.Agent = "codex" }, "codex is not installed"},
	} {
		t.Run(name, func(t *testing.T) {
			api, sess := &fakeAPI{}, &fakeSessions{refuse: "codex"}
			d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 1, BrowserReady: func(context.Context) (QABrowser, error) { t.Error("the browser was opened"); return QABrowser{}, nil }}
			b := qaBinding(1, "web", 1)
			b.AgentOrder = map[string][]string{"qa-browser": {"claude", "codex"}}
			pinned := qaBinding(2, "web", 1)
			d.SetBindings([]bindings.Binding{b, pinned}, bindings.Allowed{})
			for runner := int64(1); runner <= 2; runner++ {
				o := qaOffer(runner, runner, "web")
				c.change(&o)
				_ = d.Handle(context.Background(), o)
			}
			for _, a := range api.acks {
				if a.Accept || a.Reason != c.reason {
					t.Errorf("ack %+v, want %q", a, c.reason)
				}
			}
			if len(api.acks) != 2 || len(sess.started) != 0 {
				t.Errorf("%d acks, %d sessions", len(api.acks), len(sess.started))
			}
		})
	}
}

// The browser is asked right before accepting: the offer is declined with why, and holds no slot.
func TestAQAOfferIsDeclinedWhenTheBrowserBroke(t *testing.T) {
	api, sess := &fakeAPI{}, &fakeSessions{}
	broken := errors.New("the QA browser does not work: the browser does not start")
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 1, BrowserReady: func(context.Context) (QABrowser, error) { return QABrowser{}, broken }}
	d.SetBindings([]bindings.Binding{qaBinding(1, "web", 1)}, bindings.Allowed{})
	_ = d.Handle(context.Background(), qaOffer(1, 1, "web"))
	if len(api.acks) != 1 || api.acks[0].Accept || api.acks[0].Reason != broken.Error() || len(sess.started) != 0 {
		t.Fatalf("acks %+v", api.acks)
	}
	broken = nil
	_ = d.Handle(context.Background(), qaOffer(2, 1, "web"))
	if len(sess.started) != 1 {
		t.Errorf("the slot was not freed: %+v", api.acks)
	}
	// Without a browser to ask, none is taken.
	d.BrowserReady = nil
	d.finish(sess.started[0].ID)
	_ = d.Handle(context.Background(), qaOffer(3, 1, "web"))
	if len(sess.started) != 1 {
		t.Error("a QA offer was accepted with no browser check")
	}
}

// The browser an offer was checked with goes with it to its session, which holds it until it ends, or until it does not
// come to be.
func TestTheCheckedBrowserGoesWithTheOffer(t *testing.T) {
	api, sess := &fakeAPI{err: map[int64]error{2: errors.New("timeout"), 3: machine.ErrGone}}, &fakeSessions{}
	held, released := 0, 0
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 9, BrowserReady: func(context.Context) (QABrowser, error) {
		held++
		return QABrowser{Chrome: true, Release: func() { released++ }}, nil
	}}
	d.SetBindings([]bindings.Binding{qaBinding(1, "", 5)}, bindings.Allowed{})
	_ = d.Handle(context.Background(), qaOffer(1, 1, "web"))
	if len(sess.started) != 1 || !sess.started[0].Chrome || released != 0 {
		t.Fatalf("started %+v, released %d", sess.started, released)
	}
	sess.done[sess.started[0].ID]()
	if released != 1 {
		t.Errorf("released %d times after the session", released)
	}
	for id := int64(2); id <= 3; id++ { // the ack fails
		_ = d.Handle(context.Background(), qaOffer(id, 1, "web"))
	}
	d.Sessions = startFails{sess}
	_ = d.Handle(context.Background(), qaOffer(4, 1, "web"))
	if held != 4 || released != 4 {
		t.Errorf("held %d times, released %d", held, released)
	}
}

type startFails struct{ *fakeSessions }

func (startFails) Start(context.Context, Session, func()) error { return errors.New("no") }
