package agent

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// QA browser checks (goal 544): how often it is opened while it does not work and while it does, and how old its last
// good check may be before it no longer counts.
const (
	BrowserRecheckFailed = 3 * time.Minute
	BrowserRecheckOK     = 30 * time.Minute
	BrowserStaleAfter    = 45 * time.Minute
)

// BrowserOfferLimit bounds the check made before a QA offer is accepted.
const BrowserOfferLimit = 10 * time.Second

// browserWatch holds the last check of the QA browser. The heartbeat only reads it.
type browserWatch struct {
	mu   sync.Mutex
	last *config.BrowserState
	kick chan struct{}
	// bound are the QA bindings already seen: a new one gets the browser checked. Guarded by the runner's syncMu.
	bound map[int64]bool
}

// BrowserEngine names the browser QA sessions use, given whether this machine's owner lets them use their Chrome.
func BrowserEngine(ownChrome bool) string {
	if ownChrome {
		return discovery.BrowserChrome
	}
	return discovery.BrowserPlaywright
}

// BrowserStateOf is a check made at a time, as the state file has it.
func BrowserStateOf(c discovery.BrowserCheck, at time.Time) *config.BrowserState {
	return &config.BrowserState{Reason: c.Reason, Message: c.Message, Engine: BrowserEngine(c.Engine == discovery.BrowserChrome), Version: c.Version, Node: c.Node, CheckedAt: at}
}

// BrowserStatusOf is what the last check says at now of the browser sessions use (engine): checking before the first
// one, when the last good one is too old, and when it was of the other browser. It is what the heartbeat sends and
// `status` shows.
func BrowserStatusOf(last *config.BrowserState, engine string, now time.Time) *machine.BrowserStatus {
	out := &machine.BrowserStatus{Status: machine.BrowserChecking, Engine: engine}
	if last == nil || last.Engine != engine {
		return out
	}
	at := last.CheckedAt.UTC().Truncate(time.Second)
	out.CheckedAt = &at
	switch {
	case last.Reason != "":
		reason := last.Reason
		out.Status, out.Reason = machine.BrowserFailed, &reason
	case since(last.CheckedAt, now) <= BrowserStaleAfter:
		out.Status = machine.BrowserOK
	}
	return out
}

// since is the wall-clock time from at to now: Go's monotonic clock can stand still while a laptop sleeps.
func since(at, now time.Time) time.Duration { return now.Round(0).Sub(at.Round(0)) }

func (r *Runner) lastBrowser() *config.BrowserState {
	r.browser.mu.Lock()
	defer r.browser.mu.Unlock()
	return r.browser.last
}

// engine is the browser a QA session started now would use.
func (r *Runner) engine() string { return BrowserEngine(r.OwnChrome != nil && r.OwnChrome()) }

// browserStatus is the heartbeat's browser field, nil when this runner checks none. One gone stale is checked now, as
// the loop's own wait can have stood still with the machine; so is the other browser once the owner switches.
func (r *Runner) browserStatus() *machine.BrowserStatus {
	if r.CheckBrowser == nil {
		return nil
	}
	last := r.lastBrowser()
	st := BrowserStatusOf(last, r.engine(), r.now())
	if last != nil && st.Status == machine.BrowserChecking {
		r.kickBrowser()
	}
	return st
}

// kickBrowser asks for a check of the QA browser now without blocking.
func (r *Runner) kickBrowser() {
	if r.browser.kick == nil {
		return
	}
	select {
	case r.browser.kick <- struct{}{}:
	default:
	}
}

// noteQABindings has the browser checked when a QA use appears. It runs under syncMu.
func (r *Runner) noteQABindings(bs []bindings.Binding) {
	bound := map[int64]bool{}
	for _, b := range bs {
		if b.Purpose != bindings.QAPurpose {
			continue
		}
		bound[b.RunnerID] = true
		if !r.browser.bound[b.RunnerID] {
			r.kickBrowser()
		}
	}
	r.browser.bound = bound
}

// browserLoop checks the QA browser at start, every BrowserRecheckOK while it works, every BrowserRecheckFailed while it
// does not, and when kicked. The check is bounded by itself, and no heartbeat waits for it.
func (r *Runner) browserLoop(ctx context.Context) error {
	for {
		c := r.CheckBrowser(ctx, discovery.BrowserProbeLimit)
		if ctx.Err() != nil {
			return nil
		}
		r.browserChecked(c)
		wait := BrowserRecheckOK
		if !c.OK() {
			wait = BrowserRecheckFailed
		}
		if err := r.waitSignal(ctx, wait, r.browser.kick); err != nil {
			return nil
		}
	}
}

// browserReady checks the browser QA sessions use now before a QA offer is accepted, and says why it does not work, in
// words that name nothing of this machine: they go to collie. A failure is in the next heartbeat, sent now, and the
// browser is checked again as after any failed check. The person's Chrome is taken before it is checked, so the session
// that gets it is the one it was checked for.
func (r *Runner) browserReady(ctx context.Context) (dispatch.QABrowser, error) {
	none := dispatch.QABrowser{}
	if r.CheckBrowser == nil {
		return none, errors.New("this poimo-agent has no QA browser to check")
	}
	b := dispatch.QABrowser{Chrome: r.engine() == discovery.BrowserChrome, Release: func() {}}
	if b.Chrome {
		if r.HoldChrome == nil {
			return none, errors.New("the person's Chrome cannot be reserved for a session")
		}
		release, err := r.HoldChrome()
		if err != nil {
			return none, err
		}
		b.Release = release
	}
	c := r.CheckBrowser(ctx, BrowserOfferLimit)
	if ctx.Err() != nil {
		b.Release()
		return none, ctx.Err()
	}
	r.browserChecked(c)
	if !c.OK() {
		b.Release()
		r.signalBeat()
		time.AfterFunc(BrowserRecheckFailed, r.kickBrowser)
		return none, errors.New("the QA browser does not work: " + discovery.BrowserReasonText(c.Reason))
	}
	if b.Chrome != (c.Engine == discovery.BrowserChrome) {
		b.Release()
		return none, errors.New("the person switched the QA browser while it was being checked")
	}
	return b, nil
}

// browserChecked records a check for the heartbeat and `status`. collie hears of a change now, not at the next
// heartbeat, and the log has each change once.
func (r *Runner) browserChecked(c discovery.BrowserCheck) {
	st := BrowserStateOf(c, r.now())
	r.browser.mu.Lock()
	prev := r.browser.last
	r.browser.last = st
	r.browser.mu.Unlock()
	r.updateState(func(s *config.State) { s.Browser = st })
	if prev == nil || prev.Reason != c.Reason || BrowserStatusOf(prev, st.Engine, r.now()).Status == machine.BrowserChecking {
		r.signalBeat()
	}
	if prev != nil && prev.Reason == c.Reason && prev.Engine == st.Engine {
		return
	}
	switch {
	case c.OK() && st.Engine == discovery.BrowserChrome:
		r.logger().Print("QA sessions use the person's own Chrome, and it works")
	case c.OK() && prev != nil:
		r.logger().Printf("the QA browser works: %s", c.Version)
	case c.Reason == discovery.BrowserNotInstalled && prev == nil:
		// Most machines verify nothing in a browser: `status` says it, the log does not.
	case !c.OK():
		msg := "the QA browser does not work: " + discovery.BrowserReasonText(c.Reason)
		if c.Message != "" {
			msg += ": " + c.Message
		}
		r.logger().Print(msg + " (poimo-agent browser check says what to do)")
	}
}
