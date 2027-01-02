package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

type ack struct {
	DispatchID int64
	Accept     bool
	Reason     string
}

type fakeAPI struct {
	mu     sync.Mutex
	acks   []ack
	agents []string // the agent each ack sent
	err    map[int64]error
}

func (f *fakeAPI) Ack(_ context.Context, id int64, accept bool, reason, agent string) (*machine.Accepted, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acks = append(f.acks, ack{id, accept, reason})
	f.agents = append(f.agents, agent)
	if err := f.err[id]; err != nil {
		return nil, err
	}
	if !accept {
		return nil, nil
	}
	return &machine.Accepted{SessionID: id * 100, DispatchID: id, MCPURL: "https://collie.test/p/collies/mcp"}, nil
}

type fakeSessions struct {
	mu      sync.Mutex
	started []Session
	done    map[int64]func()
	refuse  string
	modes   []string // permission modes CanRun was asked about
}

func (f *fakeSessions) CanRun(agent, _, mode string) error {
	f.modes = append(f.modes, mode)
	if f.refuse != "" && agent == f.refuse {
		return fmt.Errorf("%s is not installed", agent)
	}
	return nil
}

func (f *fakeSessions) Start(_ context.Context, s Session, done func()) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, s)
	if f.done == nil {
		f.done = map[int64]func(){}
	}
	f.done[s.ID] = done
	return nil
}

func binding(runner int64, folder string, max int) bindings.Binding {
	return bindings.Binding{Binding: machine.Binding{RunnerID: runner, Project: "collies", Codebase: "collie", Purpose: "code",
		Folder: folder, Agents: map[string]string{"code": "claude", "reviewer": "codex"}, MaxConcurrency: max}}
}

// setBindings creates each "/code/..." folder under a temporary root folder and gives the dispatcher the bindings
// with those real paths, plus that root. Other folders (e.g. /etc) are left as they are.
func setBindings(t *testing.T, d *Dispatcher, bs []bindings.Binding) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := range bs {
		if rest, ok := strings.CutPrefix(bs[i].Folder, "/code/"); ok {
			bs[i].Folder = filepath.Join(root, rest)
			if err := os.MkdirAll(bs[i].Folder, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	d.SetBindings(bs, bindings.Allowed{Roots: []string{root}})
	return root
}

func offer(id, runner int64) machine.Dispatch {
	return machine.Dispatch{Type: "dispatch", DispatchID: id, SessionID: id + 1000, RunnerID: runner, Kind: "work_goal", Purpose: "code", Reference: "collie work_goal #148"}
}

func TestAcceptsUpToCapacityThenDeclines(t *testing.T) {
	api := &fakeAPI{}
	sess := &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 2}
	setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 1), binding(2, "/code/agent", 5)})
	ctx := context.Background()

	_ = d.Handle(ctx, offer(1, 1)) // accepted: binding 1 now full
	_ = d.Handle(ctx, offer(2, 1)) // declined: binding 1 at capacity
	_ = d.Handle(ctx, offer(3, 2)) // accepted: machine now full (2 of 2)
	_ = d.Handle(ctx, offer(4, 2)) // declined: machine at capacity

	want := []ack{
		{1, true, ""},
		{2, false, "binding at capacity (1 of 1 sessions)"},
		{3, true, ""},
		{4, false, "machine at capacity (2 of 2 sessions)"},
	}
	if fmt.Sprint(api.acks) != fmt.Sprint(want) {
		t.Fatalf("acks = %+v\nwant %+v", api.acks, want)
	}
	if len(sess.started) != 2 || sess.started[0].Agent != "claude" || sess.started[0].ID != 100 || !strings.HasSuffix(sess.started[0].Binding.Folder, "/collie") {
		t.Errorf("started = %+v", sess.started)
	}
	if got := d.Running(); fmt.Sprint(got) != "[100 300]" {
		t.Errorf("Running = %v", got)
	}

	// A session ends: its slot frees up.
	sess.done[100]()
	_ = d.Handle(ctx, offer(5, 1))
	if last := api.acks[len(api.acks)-1]; !last.Accept {
		t.Errorf("after a session ended: %+v", last)
	}
}

func TestDeclineReasons(t *testing.T) {
	refused := binding(3, "/etc", 1)
	refused.Refused = `folder "/etc" is outside the root folders`
	cases := []struct {
		name   string
		offer  machine.Dispatch
		reason string
	}{
		{"unknown runner", offer(1, 9), "runner 9 is not bound on this machine"},
		{"refused binding", offer(2, 3), `binding refused by the machine: folder "/etc" is outside the root folders`},
		{"no agent for the purpose", func() machine.Dispatch { o := offer(3, 1); o.Purpose = "ops"; return o }(), `no agent configured for purpose "ops"`},
		{"agent not runnable", func() machine.Dispatch { o := offer(4, 1); o.Purpose = "reviewer"; return o }(), "codex is not installed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			api := &fakeAPI{}
			sess := &fakeSessions{refuse: "codex"}
			d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 4}
			setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 2), refused})
			if err := d.Handle(context.Background(), c.offer); err != nil {
				t.Fatal(err)
			}
			if len(api.acks) != 1 || api.acks[0].Accept || api.acks[0].Reason != c.reason {
				t.Errorf("acks = %+v, want a decline %q", api.acks, c.reason)
			}
			if len(sess.started) != 0 {
				t.Error("a declined offer started a session")
			}
		})
	}
}

// An ops binding operates one environment: an offer that names another one is declined. Names are compared as poimo
// does, without letter case or the spaces around them.
func TestAnOpsOfferForAnotherEnvironmentIsDeclined(t *testing.T) {
	for _, c := range []struct {
		name, offer, binding, reason string
	}{
		{"another environment", "production", "staging", `this dispatch is for the environment "production", and runner 1 operates "staging"`},
		{"another one, with spaces", " production ", "Staging", `this dispatch is for the environment "production", and runner 1 operates "Staging"`},
		{"the same", "production", "production", ""},
		{"another letter case", "Production", "production", ""},
		{"spaces around it", " production", "production ", ""},
		{"only the offer names one", "production", "", ""},
		{"only the binding names one", "", "production", ""},
		{"only spaces in the offer", "  ", "production", ""},
		{"only spaces in the binding", "production", "  ", ""},
		{"none", "", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			api, sess := &fakeAPI{}, &fakeSessions{}
			d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 4}
			b := binding(1, "/code/collie", 1)
			b.Purpose, b.Environment, b.Agents = "ops", c.binding, map[string]string{"ops": "claude"}
			setBindings(t, d, []bindings.Binding{b})
			o := offer(1, 1)
			o.Purpose, o.Kind, o.Environment = "ops", "ops", c.offer
			if err := d.Handle(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			if len(api.acks) != 1 || api.acks[0].Accept != (c.reason == "") || api.acks[0].Reason != c.reason {
				t.Errorf("acks = %+v, want reason %q", api.acks, c.reason)
			}
			if started := len(sess.started) == 1; started != (c.reason == "") {
				t.Errorf("started = %+v", sess.started)
			} else if started && (sess.started[0].Dispatch.Environment != c.offer || sess.started[0].Binding.Environment != c.binding) {
				t.Errorf("the session got %q and %q", sess.started[0].Dispatch.Environment, sess.started[0].Binding.Environment)
			}
		})
	}
}

// An agent may take a purpose in some permission modes only, so the binding's mode decides the offer, before it is
// accepted: for the agent the dispatch names and for the one that runs instead.
func TestTheBindingsPermissionModeIsChecked(t *testing.T) {
	sess := &fakeSessions{refuse: "grok"}
	d := &Dispatcher{API: &fakeAPI{}, Sessions: sess, MaxConcurrency: 4}
	b := binding(1, "/code/collie", 2)
	b.PermissionMode = "plan"
	setBindings(t, d, []bindings.Binding{b})
	o := offer(1, 1)
	o.Agent = "grok"
	_ = d.Handle(context.Background(), o)
	if fmt.Sprint(sess.modes) != "[plan plan]" || len(sess.started) != 1 || sess.started[0].Agent != "claude" {
		t.Errorf("modes %v, started %+v", sess.modes, sess.started)
	}
}

// A full from collie never declines the work: the offer is accepted and its session gets auto.
func TestAFullFromCollieIsAcceptedInAuto(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, sent := range []string{"full", "Full", "bypassPermissions", "danger-full-access", ""} {
		api, sess := &fakeAPI{}, &fakeSessions{}
		d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 4}
		sb := binding(1, root, 2).Binding
		sb.PermissionMode = sent
		allowed := bindings.Allowed{Roots: []string{root}}
		d.SetBindings(bindings.Resolve([]machine.Binding{sb}, nil, allowed), allowed)
		_ = d.Handle(context.Background(), offer(1, 1))
		if len(api.acks) != 1 || !api.acks[0].Accept || len(sess.started) != 1 || sess.started[0].Binding.PermissionMode != "auto" {
			t.Errorf("%q: acks %+v, started %+v", sent, api.acks, sess.started)
		}
		if got := fmt.Sprint(d.PermissionModes()); got != "[{1 auto collie}]" {
			t.Errorf("%q: PermissionModes = %s", sent, got)
		}
	}
}

func TestWithoutASessionRunnerEveryOfferIsDeclined(t *testing.T) {
	api := &fakeAPI{}
	d := &Dispatcher{API: api, Sessions: Unsupported{}, MaxConcurrency: 2}
	setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 1)})
	_ = d.Handle(context.Background(), offer(1, 1))
	if len(api.acks) != 1 || api.acks[0].Accept || !strings.Contains(api.acks[0].Reason, "cannot run sessions yet") {
		t.Errorf("acks = %+v", api.acks)
	}
}

func TestTheSameOfferIsAckedOnce(t *testing.T) {
	// The cable replays pending offers on subscribe and the long-poll may serve them too.
	api := &fakeAPI{}
	d := &Dispatcher{API: api, Sessions: &fakeSessions{}, MaxConcurrency: 2}
	setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 2)})
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() { defer wg.Done(); _ = d.Handle(context.Background(), offer(1, 1)) }()
	}
	wg.Wait()
	if len(api.acks) != 1 {
		t.Errorf("acked %d times", len(api.acks))
	}
	// A re-offer of the same dispatch (a new session id) is a new offer.
	o := offer(1, 1)
	o.SessionID = 5555
	_ = d.Handle(context.Background(), o)
	if len(api.acks) != 2 {
		t.Errorf("re-offer: acked %d times in total", len(api.acks))
	}
}

func TestConcurrentOffersNeverExceedCapacity(t *testing.T) {
	api := &fakeAPI{}
	sess := &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 3}
	setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 10)})
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(id int64) { defer wg.Done(); _ = d.Handle(context.Background(), offer(id, 1)) }(int64(i + 1))
	}
	wg.Wait()
	accepted := 0
	for _, a := range api.acks {
		if a.Accept {
			accepted++
		}
	}
	if accepted != 3 || len(sess.started) != 3 || len(api.acks) != 20 {
		t.Errorf("accepted %d, started %d, acks %d", accepted, len(sess.started), len(api.acks))
	}
}

func TestGoneAndRevoked(t *testing.T) {
	api := &fakeAPI{err: map[int64]error{1: fmt.Errorf("%w: expired", machine.ErrGone), 2: machine.ErrRevoked, 3: errors.New("network down")}}
	sess := &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 2}
	setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 2)})
	ctx := context.Background()
	if err := d.Handle(ctx, offer(1, 1)); err != nil {
		t.Errorf("gone: %v", err)
	}
	if err := d.Handle(ctx, offer(2, 1)); !errors.Is(err, machine.ErrRevoked) {
		t.Errorf("revoked: %v", err)
	}
	if err := d.Handle(ctx, offer(3, 1)); err != nil {
		t.Errorf("network: %v", err)
	}
	if len(sess.started) != 0 || len(d.Running()) != 0 {
		t.Error("a failed ack started or kept a session")
	}
	// After a network error the same offer may be tried again when collie re-sends it.
	delete(api.err, 3)
	_ = d.Handle(ctx, offer(3, 1))
	if len(sess.started) != 1 {
		t.Error("the retried offer was not accepted")
	}
}

func TestAFailedDeclineIsRetriedOnRedelivery(t *testing.T) {
	api := &fakeAPI{err: map[int64]error{1: errors.New("connection reset")}}
	d := &Dispatcher{API: api, Sessions: &fakeSessions{}, MaxConcurrency: 2}
	setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 1)})
	o := offer(1, 9) // runner 9 is not bound: declined
	_ = d.Handle(context.Background(), o)
	delete(api.err, 1)
	_ = d.Handle(context.Background(), o) // collie redelivers the same offer
	if len(api.acks) != 2 || api.acks[1].Accept || api.acks[1].Reason != "runner 9 is not bound on this machine" {
		t.Errorf("acks = %+v, want the decline sent again", api.acks)
	}
	// A decline collie did get (or one that is gone) is not sent again.
	_ = d.Handle(context.Background(), o)
	if len(api.acks) != 2 {
		t.Errorf("acks = %+v after a successful decline", api.acks)
	}
}

func TestAllowsFollowsTheAllowedFolders(t *testing.T) {
	d := &Dispatcher{API: &fakeAPI{}, Sessions: &fakeSessions{}}
	root := t.TempDir()
	if d.Allows(root) == nil {
		t.Error("a folder is allowed before the allowed folders are known")
	}
	d.SetAllowed(bindings.Allowed{Roots: []string{root}})
	if err := d.Allows(root); err != nil {
		t.Errorf("the root folder: %v", err)
	}
	if d.Allows(t.TempDir()) == nil {
		t.Error("a folder outside the root folders is allowed")
	}
}

func TestFolderIsCheckedAgainOnEveryOffer(t *testing.T) {
	api := &fakeAPI{}
	sess := &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 4}
	bs := []bindings.Binding{binding(1, "/code/collie", 4)}
	root := setBindings(t, d, bs)
	folder := filepath.Join(root, "collie")
	outside, _ := filepath.EvalSymlinks(t.TempDir())

	_ = d.Handle(context.Background(), offer(1, 1))
	if len(sess.started) != 1 || sess.started[0].Binding.Folder != folder {
		t.Fatalf("first offer: started = %+v", sess.started)
	}

	// After the sync, the folder is replaced with a symlink that leads outside the root folders.
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, folder); err != nil {
		t.Fatal(err)
	}
	_ = d.Handle(context.Background(), offer(2, 1))
	last := api.acks[len(api.acks)-1]
	if last.Accept || !strings.Contains(last.Reason, "outside the root folders") {
		t.Errorf("offer after the swap: %+v", last)
	}
	if len(sess.started) != 1 {
		t.Errorf("a session started in a folder outside the roots: %+v", sess.started[1:])
	}
	if got := d.Running(); len(got) != 1 {
		t.Errorf("the refused offer kept a slot: running = %v", got)
	}

	// An ancestor swapped for a symlink inside the roots still resolves: the session gets the real path.
	_ = os.Remove(folder)
	real := filepath.Join(root, "real-collie")
	_ = os.MkdirAll(real, 0o755)
	_ = os.Symlink(real, folder)
	_ = d.Handle(context.Background(), offer(3, 1))
	if len(sess.started) != 2 || sess.started[1].Binding.Folder != real {
		t.Errorf("started = %+v, want the resolved %s", sess.started, real)
	}
}

func TestARedirectedRootNoLongerCounts(t *testing.T) {
	for _, swap := range []string{"root", "ancestor of the root"} {
		t.Run(swap, func(t *testing.T) {
			base, _ := filepath.EvalSymlinks(t.TempDir())
			parent := filepath.Join(base, "home")
			root := filepath.Join(parent, "code")
			folder := filepath.Join(root, "collie")
			_ = os.MkdirAll(folder, 0o755)
			// An outside tree with the same layout, so the cached binding path still exists after the swap.
			outside := filepath.Join(base, "evil")
			_ = os.MkdirAll(filepath.Join(outside, "home", "code", "collie"), 0o755)

			api := &fakeAPI{}
			sess := &fakeSessions{}
			d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 4}
			b := binding(1, folder, 4)
			d.SetBindings([]bindings.Binding{b}, bindings.Allowed{Roots: []string{root}})

			_ = d.Handle(context.Background(), offer(1, 1))
			if len(sess.started) != 1 {
				t.Fatalf("before the swap: started = %+v", sess.started)
			}

			// Swap the root (or its parent) for a symlink into the outside tree.
			switch swap {
			case "root":
				_ = os.RemoveAll(root)
				_ = os.Symlink(filepath.Join(outside, "home", "code"), root)
			default:
				_ = os.RemoveAll(parent)
				_ = os.Symlink(filepath.Join(outside, "home"), parent)
			}
			_ = d.Handle(context.Background(), offer(2, 1))
			last := api.acks[len(api.acks)-1]
			if last.Accept || !strings.Contains(last.Reason, "root folders changed") {
				t.Errorf("after swapping the %s: %+v", swap, last)
			}
			if len(sess.started) != 1 {
				t.Errorf("a session started in the redirected tree: %+v", sess.started[1:])
			}
		})
	}
}

// collie offers research to a codebase's code bindings when it has no research binding: the code agent takes it.
func TestResearchRunsOnTheCodeAgentWithoutAResearchAgent(t *testing.T) {
	api := &fakeAPI{}
	sess := &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 4}
	own := binding(2, "/code/other", 1)
	own.Agents["research"] = "codex"
	setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 1), own})

	research := offer(1, 1)
	research.Purpose = "research"
	_ = d.Handle(context.Background(), research)
	theirs := offer(2, 2)
	theirs.Purpose = "research"
	_ = d.Handle(context.Background(), theirs)

	if len(api.acks) != 2 || !api.acks[0].Accept || !api.acks[1].Accept {
		t.Fatalf("acks = %+v", api.acks)
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if len(sess.started) != 2 || sess.started[0].Agent != "claude" || sess.started[1].Agent != "codex" {
		t.Errorf("research ran on %+v, want the code agent, then the binding's own research agent", sess.started)
	}
}

// Builds filling the machine-wide limit (one of them waiting for its review) leave room for reviews, which only their
// binding limits; another build is declined. collie counts the same way.
func TestReviewsAreNotHeldByTheMachineWideLimit(t *testing.T) {
	api := &fakeAPI{}
	sess := &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 2}
	// One binding takes both purposes here: its limit (3) counts the builds and the reviews alike.
	setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 3)})
	ctx := context.Background()
	review := func(id int64) machine.Dispatch { o := offer(id, 1); o.Purpose = "reviewer"; return o }

	_ = d.Handle(ctx, offer(1, 1))
	_ = d.Handle(ctx, offer(2, 1))
	_ = d.Handle(ctx, review(3))
	_ = d.Handle(ctx, offer(4, 1))
	_ = d.Handle(ctx, review(5))
	_ = d.Handle(ctx, review(6))

	want := []bool{true, true, true, false, false, false}
	if len(api.acks) != len(want) {
		t.Fatalf("acks = %+v", api.acks)
	}
	for i, a := range api.acks {
		if a.Accept != want[i] {
			t.Errorf("offer %d: accepted %v (%s), want %v", a.DispatchID, a.Accept, a.Reason, want[i])
		}
	}
	if r := api.acks[3].Reason; !strings.Contains(r, "machine at capacity (2 of 2") {
		t.Errorf("the third build was declined with %q", r)
	}
	if r := api.acks[4].Reason; !strings.Contains(r, "binding at capacity (3 of 3") {
		t.Errorf("the review over its binding's limit was declined with %q", r)
	}
}

func TestExactFoldersAreAcceptedButNotTheirChildren(t *testing.T) {
	api := &fakeAPI{}
	d := &Dispatcher{API: api, Sessions: &fakeSessions{}, MaxConcurrency: 5}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "collie")
	child := filepath.Join(repo, "sub")
	other := filepath.Join(base, "other")
	for _, dir := range []string{child, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	d.SetBindings([]bindings.Binding{binding(1, repo, 1), binding(2, child, 1), binding(3, other, 1)},
		bindings.Allowed{Exact: []string{repo}})
	ctx := context.Background()
	for i := int64(1); i <= 3; i++ {
		_ = d.Handle(ctx, offer(i, i))
	}
	if !api.acks[0].Accept {
		t.Errorf("exact folder declined: %+v", api.acks[0])
	}
	for _, a := range api.acks[1:] {
		if a.Accept || !strings.Contains(a.Reason, "not a discovered repo") {
			t.Errorf("offer %d: %+v", a.DispatchID, a)
		}
	}

	// Without exact folders (discovery off) the same repo is outside the roots.
	api2 := &fakeAPI{}
	d2 := &Dispatcher{API: api2, Sessions: &fakeSessions{}, MaxConcurrency: 5}
	d2.SetBindings([]bindings.Binding{binding(1, repo, 1)}, bindings.Allowed{Roots: []string{other}})
	_ = d2.Handle(ctx, offer(1, 1))
	if api2.acks[0].Accept || !strings.Contains(api2.acks[0].Reason, "outside the root folders") {
		t.Errorf("without discovery: %+v", api2.acks[0])
	}
}

func TestASwappedExactFolderIsDeclined(t *testing.T) {
	api := &fakeAPI{}
	d := &Dispatcher{API: api, Sessions: &fakeSessions{}, MaxConcurrency: 5}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, evil := filepath.Join(base, "collie"), filepath.Join(base, "evil")
	_ = os.MkdirAll(repo, 0o755)
	_ = os.MkdirAll(evil, 0o755)
	d.SetBindings([]bindings.Binding{binding(1, repo, 1)}, bindings.Allowed{Exact: []string{repo}})
	// After the sync, the discovered folder is replaced by a link to somewhere else.
	_ = os.RemoveAll(repo)
	if err := os.Symlink(evil, repo); err != nil {
		t.Fatal(err)
	}
	_ = d.Handle(context.Background(), offer(1, 1))
	if api.acks[0].Accept {
		t.Errorf("accepted an offer into a swapped folder: %+v", api.acks[0])
	}
}

func coordinatorBinding(runner int64) bindings.Binding {
	return bindings.Binding{Binding: machine.Binding{RunnerID: runner, Project: "collies", Purpose: "coordinator",
		Agents: map[string]string{"coordinator": "claude"}, MaxConcurrency: 1}}
}

func coordinate(id, runner int64) machine.Dispatch {
	return machine.Dispatch{Type: "dispatch", DispatchID: id, SessionID: id + 1000, RunnerID: runner, Kind: "coordinate",
		Purpose: "coordinator", Reference: "42", Payload: []byte(`"collie coordinate #42"`)}
}

// A coordinator binding has no folder and needs no root folders. Its sessions are left out of the machine-wide limit:
// builds filling it often wait on the coordinator. Its own limit (1) still applies.
func TestACoordinatorRunsWithoutAFolderAndIsNotCapped(t *testing.T) {
	api := &fakeAPI{}
	sess := &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 1}
	setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 2), coordinatorBinding(2)})
	ctx := context.Background()

	_ = d.Handle(ctx, offer(1, 1))      // a build fills the machine
	_ = d.Handle(ctx, coordinate(2, 2)) // the coordinator still runs
	_ = d.Handle(ctx, coordinate(3, 2)) // a second one at once exceeds its binding

	if len(api.acks) != 3 || !api.acks[0].Accept || !api.acks[1].Accept || api.acks[2].Accept {
		t.Fatalf("acks = %+v", api.acks)
	}
	if r := api.acks[2].Reason; !strings.Contains(r, "binding at capacity (1 of 1") {
		t.Errorf("the second coordinator run was declined with %q", r)
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if len(sess.started) != 2 || sess.started[1].Agent != "claude" || sess.started[1].Binding.Folder != "" {
		t.Errorf("started = %+v", sess.started)
	}
}

// Without any root folder the coordinator binding is still served, while every folder binding is refused.
func TestACoordinatorNeedsNoRootFolders(t *testing.T) {
	api := &fakeAPI{}
	d := &Dispatcher{API: api, Sessions: &fakeSessions{}, MaxConcurrency: 2}
	d.SetBindings(bindings.Resolve([]machine.Binding{coordinatorBinding(2).Binding}, nil, bindings.Allowed{}), bindings.Allowed{})
	_ = d.Handle(context.Background(), coordinate(1, 2))
	if len(api.acks) != 1 || !api.acks[0].Accept {
		t.Fatalf("acks = %+v", api.acks)
	}
}

// Only a coordinator binding takes coordinator dispatches, and it takes nothing else: the other purposes need a folder.
func TestCoordinatorDispatchesAndBindingsGoTogether(t *testing.T) {
	api := &fakeAPI{}
	d := &Dispatcher{API: api, Sessions: &fakeSessions{}, MaxConcurrency: 4}
	code := binding(1, "/code/collie", 2)
	code.Agents["coordinator"] = "claude"
	setBindings(t, d, []bindings.Binding{code, coordinatorBinding(2)})
	ctx := context.Background()

	_ = d.Handle(ctx, coordinate(1, 1))
	_ = d.Handle(ctx, offer(2, 2))

	if len(api.acks) != 2 || api.acks[0].Accept || api.acks[1].Accept {
		t.Fatalf("acks = %+v", api.acks)
	}
	if r := api.acks[0].Reason; r != `runner 1 is a code binding and does not take "coordinator" dispatches` {
		t.Errorf("coordinator on a code binding: %q", r)
	}
	if r := api.acks[1].Reason; r != `runner 2 is a coordinator binding and does not take "code" dispatches` {
		t.Errorf("code on a coordinator binding: %q", r)
	}
}

func loopBinding(runner int64) bindings.Binding {
	return bindings.Binding{Binding: machine.Binding{RunnerID: runner, Project: "collies", Purpose: "loop",
		Agents: map[string]string{"loop": "codex"}, MaxConcurrency: 2}}
}

func loopRun(id, runner int64) machine.Dispatch {
	return machine.Dispatch{Type: "dispatch", DispatchID: id, SessionID: id + 1000, RunnerID: runner, Kind: "loop",
		Purpose: "loop", Reference: "7", Payload: []byte(`"collie loop #7"`)}
}

// A loop (collie's goal #182) runs on a loop binding, with no folder and no root folders needed. Unlike the
// coordinator it counts against the machine-wide limit.
func TestALoopRunsWithoutAFolderAndIsCapped(t *testing.T) {
	api := &fakeAPI{}
	sess := &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 2}
	d.SetBindings(bindings.Resolve([]machine.Binding{loopBinding(2).Binding}, nil, bindings.Allowed{}), bindings.Allowed{})
	ctx := context.Background()

	_ = d.Handle(ctx, loopRun(1, 2))
	_ = d.Handle(ctx, loopRun(2, 2))
	_ = d.Handle(ctx, loopRun(3, 2)) // the machine is full: a loop is not uncapped

	if len(api.acks) != 3 || !api.acks[0].Accept || !api.acks[1].Accept || api.acks[2].Accept {
		t.Fatalf("acks = %+v", api.acks)
	}
	if r := api.acks[2].Reason; !strings.Contains(r, "machine at capacity (2 of 2") {
		t.Errorf("the third loop run was declined with %q", r)
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if len(sess.started) != 2 || sess.started[0].Agent != "codex" || sess.started[0].Binding.Folder != "" {
		t.Errorf("started = %+v", sess.started)
	}
	if Uncapped("loop") {
		t.Error("loop sessions are uncapped")
	}
}

// A loop from a collie that sends no loop_workspace (or "repoless") can still come to a code binding: it runs there on
// the binding's loop agent, or on its code agent when it names none, and without a folder.
func TestACodeBindingTakesLoopsWithoutItsFolder(t *testing.T) {
	api := &fakeAPI{}
	sess := &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 4}
	withLoopAgent := binding(2, "/code/other", 2)
	withLoopAgent.Agents["loop"] = "codex"
	setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 2), withLoopAgent})
	ctx := context.Background()

	_ = d.Handle(ctx, loopRun(1, 1))
	_ = d.Handle(ctx, loopRun(2, 2))

	if len(api.acks) != 2 || !api.acks[0].Accept || !api.acks[1].Accept {
		t.Fatalf("acks = %+v", api.acks)
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if len(sess.started) != 2 {
		t.Fatalf("started = %+v", sess.started)
	}
	if s := sess.started[0]; s.Agent != "claude" || s.Binding.Folder != "" {
		t.Errorf("loop on a code binding without a loop agent: agent %q, folder %q", s.Agent, s.Binding.Folder)
	}
	if s := sess.started[1]; s.Agent != "codex" || s.Binding.Folder != "" {
		t.Errorf("loop on a code binding with a loop agent: agent %q, folder %q", s.Agent, s.Binding.Folder)
	}
}

// A loop whose loop_workspace is "codebase" (collie's goal #188) runs in a checkout of the code binding's folder, like
// a build: it keeps the folder, checked against the root folders. A loop binding has no folder and declines it, and a
// folder outside the root folders is refused the same way as for a build.
func TestACodebaseLoopRunsInTheCodeBindingsFolder(t *testing.T) {
	api := &fakeAPI{}
	sess := &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 4}
	root := setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 2), loopBinding(2), binding(3, "/etc", 2)})
	ctx := context.Background()
	codebaseLoop := func(id, runner int64) machine.Dispatch {
		m := loopRun(id, runner)
		m.Codebase, m.LoopWorkspace, m.RepoFullName, m.DefaultBranch = "collie", "codebase", "collies-ai/collie", "main"
		return m
	}

	_ = d.Handle(ctx, codebaseLoop(1, 1))
	_ = d.Handle(ctx, codebaseLoop(2, 2))
	_ = d.Handle(ctx, codebaseLoop(3, 3))

	if len(api.acks) != 3 || !api.acks[0].Accept || api.acks[1].Accept || api.acks[2].Accept {
		t.Fatalf("acks = %+v", api.acks)
	}
	if r := api.acks[1].Reason; r != "a loop that targets a codebase needs a code binding of that codebase, not a loop binding" {
		t.Errorf("codebase loop on a loop binding declined with %q", r)
	}
	if r := api.acks[2].Reason; !strings.HasPrefix(r, "binding refused by the machine:") {
		t.Errorf("codebase loop outside the root folders declined with %q", r)
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if len(sess.started) != 1 {
		t.Fatalf("started = %+v", sess.started)
	}
	if s := sess.started[0]; s.Agent != "claude" || s.Binding.Folder != filepath.Join(root, "collie") || s.Dispatch.LoopWorkspace != "codebase" {
		t.Errorf("codebase loop: agent %q, folder %q, workspace %q", s.Agent, s.Binding.Folder, s.Dispatch.LoopWorkspace)
	}
}

// A loop binding takes loops only; loops go to loop and code bindings only, never to a coordinator, reviewer or other
// binding.
func TestLoopDispatchesGoToLoopAndCodeBindingsOnly(t *testing.T) {
	api := &fakeAPI{}
	d := &Dispatcher{API: api, Sessions: &fakeSessions{}, MaxConcurrency: 8}
	coord := coordinatorBinding(2)
	coord.Agents["loop"] = "claude"
	reviewer := binding(4, "/code/review", 2)
	reviewer.Purpose = "reviewer"
	setBindings(t, d, []bindings.Binding{loopBinding(1), coord, reviewer})
	ctx := context.Background()

	_ = d.Handle(ctx, offer(1, 1))      // code on a loop binding
	_ = d.Handle(ctx, coordinate(2, 1)) // coordinator on a loop binding
	_ = d.Handle(ctx, loopRun(3, 2))    // loop on a coordinator binding
	_ = d.Handle(ctx, loopRun(4, 4))    // loop on a reviewer binding
	_ = d.Handle(ctx, loopRun(5, 1))    // loop on a loop binding

	if len(api.acks) != 5 {
		t.Fatalf("acks = %+v", api.acks)
	}
	want := []string{
		`runner 1 is a loop binding and does not take "code" dispatches`,
		`runner 1 is a loop binding and does not take "coordinator" dispatches`,
		`runner 2 is a coordinator binding and does not take "loop" dispatches`,
		`runner 4 is a reviewer binding and does not take "loop" dispatches`,
	}
	for i, w := range want {
		if api.acks[i].Accept || api.acks[i].Reason != w {
			t.Errorf("ack %d = %+v, want declined with %q", i, api.acks[i], w)
		}
	}
	if !api.acks[4].Accept {
		t.Errorf("loop on a loop binding: %+v", api.acks[4])
	}
}

func TestRunsTheAgentTheDispatchNames(t *testing.T) {
	api := &fakeAPI{}
	sess := &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 5}
	setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 5)})
	ctx := context.Background()

	o := offer(1, 1)
	o.Agent = "codex" // the binding's agents map says claude for code
	_ = d.Handle(ctx, o)
	_ = d.Handle(ctx, offer(2, 1)) // no agent named: the binding's agent, as before
	research := offer(3, 1)
	research.Purpose = "research" // no research agent: falls back to code's
	_ = d.Handle(ctx, research)

	if len(sess.started) != 3 {
		t.Fatalf("started = %+v", sess.started)
	}
	if got := []string{sess.started[0].Agent, sess.started[1].Agent, sess.started[2].Agent}; fmt.Sprint(got) != "[codex claude claude]" {
		t.Errorf("agents started = %v, want [codex claude claude]", got)
	}
	if fmt.Sprint(api.agents) != "[codex claude claude]" {
		t.Errorf("agents acked = %v, want [codex claude claude]", api.agents)
	}
}

func TestNamedAgentThisMachineCannotRunFallsBack(t *testing.T) {
	api := &fakeAPI{}
	sess := &fakeSessions{refuse: "codex"}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 5}
	setBindings(t, d, []bindings.Binding{binding(1, "/code/collie", 5)})

	o := offer(1, 1)
	o.Agent = "codex"
	_ = d.Handle(context.Background(), o)
	if len(sess.started) != 1 || sess.started[0].Agent != "claude" || api.agents[0] != "claude" {
		t.Errorf("started = %+v, acked agents = %v; want claude", sess.started, api.agents)
	}
}

func TestAgentsPinLimitsTheNamedAgent(t *testing.T) {
	api := &fakeAPI{}
	sess := &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 5}
	pinned := binding(1, "/code/collie", 5)
	pinned.Agents["code"] = "claude"
	pinned.AgentPins = map[string][]string{"code": {"claude"}}
	listed := binding(2, "/code/agent", 5)
	listed.Agents["code"] = "claude"
	listed.AgentPins = map[string][]string{"code": {"claude", "codex"}}
	setBindings(t, d, []bindings.Binding{pinned, listed})
	ctx := context.Background()

	for _, o := range []machine.Dispatch{offer(1, 1), offer(2, 2)} {
		o.Agent = "codex"
		_ = d.Handle(ctx, o)
	}
	review := offer(3, 1)
	review.Purpose, review.Agent = "reviewer", "claude" // the pin is on code only: reviewer takes what collie names
	_ = d.Handle(ctx, review)

	got := []string{}
	for _, s := range sess.started {
		got = append(got, s.Agent)
	}
	if fmt.Sprint(got) != "[claude codex claude]" || fmt.Sprint(api.agents) != "[claude codex claude]" {
		t.Errorf("started %v, acked %v; want [claude codex claude]", got, api.agents)
	}
}

// collie may still name an agent the pin excludes (it has not seen the heartbeat yet): the pinned agent runs, and the
// dispatcher reports the pin for the heartbeat.
func TestPinnedAgentStillRunsAndIsReported(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "collie")
	_ = os.MkdirAll(dir, 0o755)
	server := []machine.Binding{{RunnerID: 1, Project: "collies", Codebase: "collie", Purpose: "code", Folder: dir, MaxConcurrency: 2,
		Agents: map[string]string{"code": "codex"}, AgentOrder: map[string][]string{"code": {"codex", "claude"}}}}
	s := &config.Settings{RootFolders: []string{root}, Bindings: []config.PinnedBinding{{RunnerID: 1, Agents: map[string]config.AgentPin{"code": {"claude"}}}}}
	allowed := bindings.Allowed{Roots: []string{root}}
	api, sess := &fakeAPI{}, &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 2}
	d.SetBindings(bindings.Resolve(server, s, allowed), allowed)

	o := offer(1, 1)
	o.Agent = "codex"
	_ = d.Handle(context.Background(), o)
	if len(sess.started) != 1 || sess.started[0].Agent != "claude" || api.agents[0] != "claude" {
		t.Errorf("started %+v, acked %v; want claude", sess.started, api.agents)
	}
	if got := fmt.Sprint(d.AllowedAgents()); got != "[{1 code [claude]} {1 loop [claude]} {1 research [claude]}]" {
		t.Errorf("AllowedAgents = %s", got)
	}
}

// A legacy pin `"agents": {"code": ""}` clears the code agent: the binding keeps declining code work, whether collie
// names an agent or not (R1-1).
func TestEmptyAgentsPinStillDeclines(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "collie")
	_ = os.MkdirAll(dir, 0o755)
	var s config.Settings
	if err := json.Unmarshal([]byte(`{"bindings": [{"runner_id": 1, "agents": {"code": ""}}]}`), &s); err != nil {
		t.Fatal(err)
	}
	s.RootFolders = []string{root}
	server := []machine.Binding{{RunnerID: 1, Project: "collies", Codebase: "collie", Purpose: "code", Folder: dir, MaxConcurrency: 2,
		Agents: map[string]string{"code": "claude", "reviewer": "codex"}}}
	allowed := bindings.Allowed{Roots: []string{root}}
	api, sess := &fakeAPI{}, &fakeSessions{}
	d := &Dispatcher{API: api, Sessions: sess, MaxConcurrency: 2}
	d.SetBindings(bindings.Resolve(server, &s, allowed), allowed)
	ctx := context.Background()

	named := offer(1, 1)
	named.Agent = "claude"
	_ = d.Handle(ctx, named)
	_ = d.Handle(ctx, offer(2, 1))
	research := offer(3, 1)
	research.Purpose = "research"
	_ = d.Handle(ctx, research)
	review := offer(4, 1)
	review.Purpose = "reviewer" // not pinned: still runs
	_ = d.Handle(ctx, review)

	want := []ack{
		{1, false, `no agent configured for purpose "code"`},
		{2, false, `no agent configured for purpose "code"`},
		{3, false, `no agent configured for purpose "research"`},
		{4, true, ""},
	}
	if fmt.Sprint(api.acks) != fmt.Sprint(want) {
		t.Errorf("acks = %+v\nwant %+v", api.acks, want)
	}
	if len(sess.started) != 1 || sess.started[0].Agent != "codex" {
		t.Errorf("started = %+v", sess.started)
	}
}
