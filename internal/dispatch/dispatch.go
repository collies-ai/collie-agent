// Package dispatch decides what to do with an offer from collie: it checks the binding and the local capacity,
// acks the offer (accept or decline with a reason), and hands accepted ones to the session runner.
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// Session is an accepted offer, ready to run.
type Session struct {
	ID       int64
	Dispatch machine.Dispatch
	Binding  bindings.Binding
	// Agent is the agent CLI the session runs (e.g. "claude", "codex", "grok"): the one the dispatch names when this machine
	// can run it and the local pin allows it, otherwise the binding's agent for the purpose.
	Agent    string
	Accepted machine.Accepted
	// Chrome is a QA session whose offer was accepted with the person's own Chrome, checked and held for it.
	Chrome bool
}

// QABrowser is the browser an offer was checked with, and the only one its session may use.
type QABrowser struct {
	Chrome bool // the person's own
	// Release, when set, lets go of it. It is called once: when the session ended, or did not come to be.
	Release func()
}

func (b QABrowser) release() {
	if b.Release != nil {
		b.Release()
	}
}

// Sessions runs accepted sessions (step 9: a worktree and an agent process per session). Start must not block for
// the whole session: it starts it and calls done when it ends.
type Sessions interface {
	// CanRun says whether this runner can run the agent for a dispatch of this purpose ("" is code) in the binding's
	// permission mode; when not, the offer is declined with the reason.
	CanRun(agent, purpose, permissionMode string) error
	Start(ctx context.Context, s Session, done func()) error
}

// Unsupported is the Sessions of a poimo-agent without a session runner: it declines every offer, so collie hands
// the work to another runner instead of losing it.
type Unsupported struct{}

// CanRun always refuses.
func (Unsupported) CanRun(string, string, string) error {
	return errors.New("this poimo-agent version cannot run sessions yet")
}

// Start is never reached.
func (Unsupported) Start(context.Context, Session, func()) error {
	return errors.New("this poimo-agent version cannot run sessions yet")
}

// Acker is the part of the machine API the dispatcher needs.
type Acker interface {
	// agent is the agent the accepted session starts ("" when declining).
	Ack(ctx context.Context, dispatchID int64, accept bool, reason, agent string) (*machine.Accepted, error)
}

// Dispatcher handles offers. It is safe for concurrent use: offers arrive from the cable and the long-poll.
type Dispatcher struct {
	API      Acker
	Sessions Sessions
	Log      *log.Logger
	// MaxConcurrency is the machine-wide limit of sessions at once.
	MaxConcurrency int
	// CheckManaged says why a managed use may not get a new session in poimo-agent's own clone now, "" when it may: the
	// owner's setting is read again for each one.
	CheckManaged func(b bindings.Binding) string
	// BrowserReady checks the browser QA sessions use now, and says why one cannot run. It is asked before every QA offer
	// is accepted; without it none is.
	BrowserReady func(ctx context.Context) (QABrowser, error)
	// QAEnded, when set, is called after each QA session: its browser may be what failed.
	QAEnded func()

	mu       sync.Mutex
	bindings map[int64]bindings.Binding // by runner id
	running  map[int64]slot             // session id → its slot
	reserved map[int64]slot             // offers being acked: session id → its slot
	handled  map[int64]bool             // offer (session) ids already handled, so the cable and the long-poll don't ack twice
	allowed  bindings.Pinned
}

// SetBindings replaces the bindings the dispatcher accepts offers for, and the allowed folders their folders must stay
// inside (checked again on every offer).
func (d *Dispatcher) SetBindings(bs []bindings.Binding, allowed bindings.Allowed) {
	m := make(map[int64]bindings.Binding, len(bs))
	for _, b := range bs {
		m[b.RunnerID] = b
	}
	d.mu.Lock()
	d.bindings = m
	d.allowed = bindings.PinRoots(allowed)
	d.mu.Unlock()
}

// SetAllowed replaces only the allowed folders, keeping the bindings: a narrower boundary applies to the next offer
// even before collie's bindings can be fetched again.
func (d *Dispatcher) SetAllowed(allowed bindings.Allowed) {
	pinned := bindings.PinRoots(allowed)
	d.mu.Lock()
	d.allowed = pinned
	d.mu.Unlock()
}

// AllowedAgents is what the local agents pins allow per binding and purpose, for the heartbeat (never nil).
func (d *Dispatcher) AllowedAgents() []machine.AllowedAgents {
	return bindings.AllowedAgents(d.sortedBindings())
}

// PermissionModes is the mode each served binding runs in, by runner id, for the heartbeat (never nil).
func (d *Dispatcher) PermissionModes() []machine.PermissionMode {
	return bindings.PermissionModes(d.sortedBindings())
}

// sortedBindings is a copy of the bindings, by runner id.
func (d *Dispatcher) sortedBindings() []bindings.Binding {
	d.mu.Lock()
	bs := make([]bindings.Binding, 0, len(d.bindings))
	for _, b := range d.bindings {
		bs = append(bs, b)
	}
	d.mu.Unlock()
	sort.Slice(bs, func(i, j int) bool { return bs[i].RunnerID < bs[j].RunnerID })
	return bs
}

// UsesAgent says whether a usable binding may run the agent: one of its purposes names it, or collie lists it.
func (d *Dispatcher) UsesAgent(agent string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, b := range d.bindings {
		if !b.Usable() {
			continue
		}
		for _, a := range b.Agents {
			if a == agent {
				return true
			}
		}
		for _, order := range b.AgentOrder {
			if slices.Contains(order, agent) {
				return true
			}
		}
	}
	return false
}

// Running returns the ids of the sessions running now, for the heartbeat.
func (d *Dispatcher) Running() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	ids := make([]int64, 0, len(d.running))
	for id := range d.running {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = fmt.Sprint(id)
	}
	return out
}

// Adopt takes in a session resumed after a restart: it holds a slot like a session this run accepted and shows in the
// heartbeat's running sessions, so collie keeps it. A session beyond the machine-wide limit is refused (the binding's
// own limit is not known before the bindings sync). done frees the slot.
func (d *Dispatcher) Adopt(sessionID, runnerID int64, purpose string) (func(), error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.handled == nil {
		d.handled, d.running, d.reserved = map[int64]bool{}, map[int64]slot{}, map[int64]slot{}
	}
	if _, ok := d.running[sessionID]; ok {
		return nil, fmt.Errorf("session %d is already running", sessionID)
	}
	uncapped := uncappedPurposes[purpose]
	busy := 0
	for _, slots := range []map[int64]slot{d.running, d.reserved} {
		for _, s := range slots {
			if !s.uncapped {
				busy++
			}
		}
	}
	if max := d.MaxConcurrency; max > 0 && !uncapped && busy >= max {
		return nil, fmt.Errorf("machine at capacity (%d of %d sessions)", busy, max)
	}
	d.handled[sessionID] = true
	d.running[sessionID] = slot{runner: runnerID, uncapped: uncapped}
	return func() { d.finish(sessionID) }, nil
}

func (d *Dispatcher) logf(format string, args ...any) {
	if d.Log != nil {
		d.Log.Printf(format, args...)
	}
}

// offerKey identifies an offer: collie sends a new session id each time it offers a dispatch again.
func offerKey(m machine.Dispatch) int64 {
	if m.SessionID != 0 {
		return m.SessionID
	}
	return -m.DispatchID
}

// Handle acks one offer. It returns machine.ErrRevoked when collie rejected the token; other ack errors are logged
// (collie redelivers an offer nobody acked).
func (d *Dispatcher) Handle(ctx context.Context, m machine.Dispatch) error {
	key := offerKey(m)
	reason, b, agent := d.reserve(key, m)
	if reason == "duplicate" {
		return nil
	}
	if reason != "" {
		return d.decline(ctx, key, m, reason)
	}

	// The folder was checked when the bindings synced; check it again now, so a folder (or an ancestor) swapped for
	// a symlink since then cannot send the session outside the root folders. The roots are pinned to where they
	// resolved at sync: a redirected root no longer counts. The session gets the fresh path. A coordinator, QA or repoless
	// loop session has no folder, even on a code binding: it runs in a scratch dir and touches no repo. A loop that
	// targets a codebase runs in a checkout of the binding's folder, like a build: a binding without one (a loop
	// binding) cannot take it.
	switch {
	case bindings.RepolessDispatch(m.Purpose, m.LoopWorkspace):
		b.Folder = ""
	case bindings.IsRepoless(b.Binding):
		d.release(key)
		return d.decline(ctx, key, m, "a loop that targets a codebase needs a code binding of that codebase, not a "+b.Purpose+" binding")
	default:
		folder, err := bindings.WithinPinned(b.Folder, d.allowedFolders().For(b))
		if b.Managed {
			// What collie hears never has the clone's folder.
			if err != nil {
				d.logf("dispatch %d: %v", m.DispatchID, err)
				err = errors.New("poimo-agent's clone of the repository is not there")
			}
			if d.CheckManaged != nil {
				if why := d.CheckManaged(b); why != "" {
					err = errors.New(why)
				}
			}
		}
		if err != nil {
			d.release(key)
			return d.decline(ctx, key, m, "binding refused by the machine: "+err.Error())
		}
		b.Folder = folder
	}

	// The browser may have broken since its last check: collie offers the work elsewhere instead of losing an attempt.
	var browser QABrowser
	if m.Purpose == bindings.QAPurpose {
		var err error
		if browser, err = d.browserReady(ctx); err != nil {
			d.release(key)
			if ctx.Err() != nil {
				d.forget(key) // shutting down says nothing about the browser
				return nil
			}
			return d.decline(ctx, key, m, err.Error())
		}
	}

	acc, err := d.API.Ack(ctx, m.DispatchID, true, "", agent)
	if err != nil {
		d.release(key)
		browser.release()
		if errors.Is(err, machine.ErrRevoked) {
			return err
		}
		if errors.Is(err, machine.ErrGone) {
			d.logf("dispatch %d is no longer ours: %v", m.DispatchID, err)
		} else {
			d.logf("accepting dispatch %d: %v", m.DispatchID, err)
			d.forget(key) // let a redelivery of the same offer try again
		}
		return nil
	}
	sid := acc.SessionID
	if sid == 0 {
		sid = m.SessionID
	}
	d.promote(key, sid, b.RunnerID)
	s := Session{ID: sid, Dispatch: m, Binding: b, Agent: agent, Accepted: *acc, Chrome: browser.Chrome}
	where := b.Folder
	if where == "" {
		where = "a scratch dir"
	}
	d.logf("accepted dispatch %d (%s %s) as session %d with %s in %s", m.DispatchID, m.Kind, m.Reference, sid, agent, where)
	done := func() {
		browser.release()
		d.finish(sid)
		if m.Purpose == bindings.QAPurpose && d.QAEnded != nil {
			d.QAEnded()
		}
	}
	if err := d.Sessions.Start(ctx, s, done); err != nil {
		d.logf("session %d did not start: %v", sid, err)
		browser.release()
		d.finish(sid)
	}
	return nil
}

func (d *Dispatcher) browserReady(ctx context.Context) (QABrowser, error) {
	if d.BrowserReady == nil {
		return QABrowser{}, errors.New("this poimo-agent has no QA browser to check")
	}
	return d.BrowserReady(ctx)
}

// decline sends a decline. A failure collie may never have seen (network, 5xx) forgets the offer, so a redelivery
// is declined again instead of dropped as a duplicate.
func (d *Dispatcher) decline(ctx context.Context, key int64, m machine.Dispatch, reason string) error {
	d.logf("declining dispatch %d (%s %s): %s", m.DispatchID, m.Kind, m.Reference, reason)
	_, err := d.API.Ack(ctx, m.DispatchID, false, reason, "")
	switch {
	case err == nil, errors.Is(err, machine.ErrGone):
		return nil
	case errors.Is(err, machine.ErrRevoked):
		return err
	default:
		d.logf("declining dispatch %d: %v", m.DispatchID, err)
		d.forget(key)
		return nil
	}
}

// Allows says whether folder is inside the allowed folders as they are now: nil, or why not. Before the first SetBindings
// none is.
func (d *Dispatcher) Allows(folder string) error {
	_, err := bindings.WithinPinned(folder, d.allowedFolders())
	return err
}

func (d *Dispatcher) allowedFolders() bindings.Pinned {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.allowed
}

// reserve checks an offer and, when it can be accepted, reserves a slot for it while it is acked. It returns a
// decline reason ("" to accept, "duplicate" to ignore).
func (d *Dispatcher) reserve(key int64, m machine.Dispatch) (string, bindings.Binding, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.handled == nil {
		d.handled, d.running, d.reserved = map[int64]bool{}, map[int64]slot{}, map[int64]slot{}
	}
	if d.handled[key] {
		return "duplicate", bindings.Binding{}, ""
	}
	d.handled[key] = true

	b, ok := d.bindings[m.RunnerID]
	if !ok {
		return fmt.Sprintf("runner %d is not bound on this machine", m.RunnerID), b, ""
	}
	if !b.Usable() {
		return "binding refused by the machine: " + b.Refused, b, ""
	}
	if !takes(b.Purpose, m.Purpose) {
		return fmt.Sprintf("runner %d is a %s binding and does not take %q dispatches", m.RunnerID, purposeName(b.Purpose), m.Purpose), b, ""
	}
	if offered, bound := strings.TrimSpace(m.Environment), strings.TrimSpace(b.Environment); m.Purpose == opsPurpose &&
		offered != "" && bound != "" && !strings.EqualFold(offered, bound) {
		return fmt.Sprintf("this dispatch is for the environment %q, and runner %d operates %q", offered, m.RunnerID, bound), b, ""
	}
	if m.Purpose == bindings.QAPurpose && m.Kind != qaKind {
		return fmt.Sprintf("a QA session only verifies: it does not take a %q dispatch", m.Kind), b, ""
	}
	agent, why := d.chooseAgent(b, m)
	if agent == "" {
		return fmt.Sprintf("no agent configured for purpose %q", m.Purpose), b, ""
	}
	if err := d.Sessions.CanRun(agent, m.Purpose, b.PermissionMode); err != nil {
		return err.Error(), b, ""
	}
	if why != "" {
		d.logf("dispatch %d names %s, running %s instead: %s", m.DispatchID, m.Agent, agent, why)
	}
	uncapped := Uncapped(m.Purpose)
	busy, busyRunner := 0, 0
	for _, slots := range []map[int64]slot{d.running, d.reserved} {
		for _, s := range slots {
			if !s.uncapped {
				busy++
			}
			if s.runner == b.RunnerID {
				busyRunner++
			}
		}
	}
	if max := d.MaxConcurrency; max > 0 && !uncapped && busy >= max {
		return fmt.Sprintf("machine at capacity (%d of %d sessions)", busy, max), b, ""
	}
	if busyRunner >= b.MaxConcurrency {
		return fmt.Sprintf("binding at capacity (%d of %d sessions)", busyRunner, b.MaxConcurrency), b, ""
	}
	d.reserved[key] = slot{runner: b.RunnerID, uncapped: uncapped}
	return "", b, agent
}

// slot is a session taking room on this machine: its binding, and whether it is left out of the machine-wide limit.
type slot struct {
	runner   int64
	uncapped bool
}

// uncappedPurposes are the purposes whose sessions neither count against the machine-wide MaxConcurrency nor wait for
// it: only their binding's limit applies. A review is short, and the builds holding the machine's slots are often the
// ones waiting for it; so is the coordinator, which the builds wait on to be planned and unblocked. collie counts the
// same way (MachineDelivery::UNCAPPED_PURPOSES). A loop is not uncapped: nothing waits on it, so it takes a slot.
var uncappedPurposes = map[string]bool{"reviewer": true, bindings.CoordinatorPurpose: true}

// Uncapped says whether sessions of this purpose are left out of the machine-wide MaxConcurrency. The session manager
// asks it too, so the limit is counted the same way when the offer is acked and when the session starts.
func Uncapped(purpose string) bool { return uncappedPurposes[purpose] }

// opsPurpose is the purpose of the sessions that act on an environment: the one their binding operates.
const opsPurpose = "ops"

// qaKind is the only kind of work a QA session does.
const qaKind = "verify"

// takes says whether a binding of one purpose takes dispatches of another. A coordinator binding takes coordinator
// dispatches only, and only a coordinator binding takes them; QA the same. A loop binding takes loop dispatches only; loops are
// also taken by code bindings, where collie sends a loop targeted at a codebase (RunnerPool). The other bindings have
// a folder and take the other purposes.
func takes(binding, dispatch string) bool {
	switch {
	case binding == bindings.CoordinatorPurpose || dispatch == bindings.CoordinatorPurpose:
		return binding == dispatch
	case binding == bindings.QAPurpose || dispatch == bindings.QAPurpose:
		return binding == dispatch
	case binding == bindings.LoopPurpose:
		return dispatch == bindings.LoopPurpose
	case dispatch == bindings.LoopPurpose:
		return purposeName(binding) == "code"
	}
	return true
}

// chooseAgent is the agent an offer runs: the one the dispatch names (collie picks it from the binding's agent list)
// when the local pin allows it and this machine can run it; otherwise the binding's agent for the purpose (agentFor),
// which is the pinned one when the config pins it. why says why the named agent was passed over ("" when it runs or
// none was named).
func (d *Dispatcher) chooseAgent(b bindings.Binding, m machine.Dispatch) (agent, why string) {
	fallback := agentFor(b, m.Purpose)
	if m.Agent == "" || m.Agent == fallback {
		return fallback, ""
	}
	// Another agent never stands in for the one a check names: the offer is declined with why it cannot run here.
	if m.Purpose == bindings.QAPurpose && d.Sessions.CanRun(m.Agent, m.Purpose, b.PermissionMode) != nil {
		return m.Agent, ""
	}
	if pin, ok := b.PinnedAgents(m.Purpose); ok && !slices.Contains(pin, m.Agent) {
		return fallback, "the local config pins " + strings.Join(pin, ", ")
	}
	if err := d.Sessions.CanRun(m.Agent, m.Purpose, b.PermissionMode); err != nil {
		if fallback == "" {
			return m.Agent, "" // nothing else to run: decline with its reason
		}
		return fallback, err.Error()
	}
	return m.Agent, ""
}

// agentFor is the binding's agent for the dispatch's purpose. Research with no research agent of its own runs on the
// code agent: collie offers research to a codebase's code bindings when it has no research binding (RunnerPool), and
// the worker prompt takes "research #N". A loop on a code binding runs on its code agent the same way, unless
// the binding names a loop agent (bindings.Binding.AgentKey).
func agentFor(b bindings.Binding, purpose string) string { return b.AgentFor(purpose) }

// purposeName is a binding's purpose as people read it; collie's default purpose is code.
func purposeName(purpose string) string {
	if purpose == "" {
		return "code"
	}
	return purpose
}

func (d *Dispatcher) release(key int64) {
	d.mu.Lock()
	delete(d.reserved, key)
	d.mu.Unlock()
}

func (d *Dispatcher) forget(key int64) {
	d.mu.Lock()
	delete(d.handled, key)
	d.mu.Unlock()
}

func (d *Dispatcher) promote(key, sessionID, runnerID int64) {
	d.mu.Lock()
	s, ok := d.reserved[key]
	if !ok {
		s = slot{runner: runnerID}
	}
	delete(d.reserved, key)
	d.running[sessionID] = s
	d.mu.Unlock()
}

func (d *Dispatcher) finish(sessionID int64) {
	d.mu.Lock()
	delete(d.running, sessionID)
	d.mu.Unlock()
}
