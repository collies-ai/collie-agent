package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/selfupdate"
)

// updateCollie answers heartbeats with the update it holds (level-triggered, as collie does) and records the update
// reports.
type updateCollie struct {
	mu         sync.Mutex
	update     *machine.UpdateOffer
	heartbeats []map[string]json.RawMessage
	reports    []machine.UpdateReport
	reportIDs  []string
	conflict   bool // answer reports with 409
}

func (c *updateCollie) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case r.URL.Path == "/machine/v1/heartbeat":
		var hb map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&hb)
		c.heartbeats = append(c.heartbeats, hb)
		_ = json.NewEncoder(w).Encode(map[string]any{"bindings_version": 1, "update": c.update})
	case strings.HasPrefix(r.URL.Path, "/machine/v1/updates/"):
		var rep machine.UpdateReport
		_ = json.NewDecoder(r.Body).Decode(&rep)
		c.reports = append(c.reports, rep)
		c.reportIDs = append(c.reportIDs, strings.TrimPrefix(r.URL.Path, "/machine/v1/updates/"))
		if c.conflict {
			w.WriteHeader(http.StatusConflict)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	default:
		http.NotFound(w, r)
	}
}

func (c *updateCollie) statuses() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, r := range c.reports {
		out = append(out, r.Status)
	}
	return out
}

func (c *updateCollie) beats() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.heartbeats)
}

type fakeUpdater struct {
	mu        sync.Mutex
	supported bool
	err       error
	already   bool
	installs  []string
}

func (u *fakeUpdater) Support() (bool, string) {
	if u.supported {
		return true, ""
	}
	return false, "dev build"
}

func (u *fakeUpdater) Install(_ context.Context, v string) (selfupdate.Result, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.installs = append(u.installs, v)
	return selfupdate.Result{AlreadyInstalled: u.already}, u.err
}

func (u *fakeUpdater) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.installs)
}

// stuckSessions runs no sessions but says some running ones cannot be suspended.
type stuckSessions struct {
	dispatch.Unsupported
	ids []int64
}

func (s stuckSessions) NonResumable() []int64 { return s.ids }

func updateRunner(t *testing.T, c *updateCollie, u *fakeUpdater) *Runner {
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	return &Runner{Profile: testProfile(t, ""), MachineID: "42", API: machine.NewClient(srv.URL, "tok", "test"), Updater: u, Sleep: shortSleep}
}

func runLoop(r *Runner) (cancel func(), done chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan error, 1)
	go func() { done <- r.Loop(ctx) }()
	return cancel, done
}

func TestUpdateInstallsReportsAndStopsToRestart(t *testing.T) {
	c := &updateCollie{update: &machine.UpdateOffer{ID: 3, Version: "v0.16.0"}}
	u := &fakeUpdater{supported: true}
	cancel, done := runLoop(updateRunner(t, c, u))
	defer cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrRestartForUpdate) {
			t.Fatalf("Loop = %v, want ErrRestartForUpdate", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Loop did not stop for the restart")
	}
	if got := strings.Join(c.statuses(), ","); got != "downloading,installed" {
		t.Errorf("reports = %s", got)
	}
	if u.count() != 1 || u.installs[0] != "v0.16.0" {
		t.Errorf("installs = %v", u.installs)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if rep := c.reports[0]; c.reportIDs[0] != "3" || rep.FromVersion != "dev" || rep.ToVersion != "v0.16.0" {
		t.Errorf("report = %s %+v", c.reportIDs[0], rep)
	}
	if got := string(c.heartbeats[0]["self_update"]); got != `{"supported":true}` {
		t.Errorf("self_update = %s", got)
	}
}

func TestFailedUpdateKeepsRunningAndIsNotRetried(t *testing.T) {
	c := &updateCollie{update: &machine.UpdateOffer{ID: 4, Version: "v0.16.0"}}
	u := &fakeUpdater{supported: true, err: &selfupdate.Error{Reason: selfupdate.ReasonChecksum, Err: errors.New("mismatch")}}
	cancel, done := runLoop(updateRunner(t, c, u))
	waitFor(t, "the failure report", func() bool { return len(c.statuses()) == 2 })
	// collie keeps offering the same id: several heartbeats later it was still installed only once.
	n := c.beats()
	waitFor(t, "more heartbeats", func() bool { return c.beats() >= n+5 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Loop = %v", err)
	}
	if u.count() != 1 {
		t.Errorf("installs = %d, want 1", u.count())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.reports) != 2 || c.reports[1].Status != "failed" || c.reports[1].Error != "checksum: mismatch" {
		t.Errorf("reports = %+v", c.reports)
	}
}

func TestUpdateRefusedWhileSessionsThatCannotBeSuspendedRun(t *testing.T) {
	c := &updateCollie{update: &machine.UpdateOffer{ID: 5, Version: "v0.16.0"}}
	u := &fakeUpdater{supported: true}
	r := updateRunner(t, c, u)
	r.Sessions = stuckSessions{ids: []int64{70}}
	cancel, done := runLoop(r)
	waitFor(t, "the failure report", func() bool { return len(c.statuses()) == 1 })
	cancel()
	<-done
	if u.count() != 0 {
		t.Errorf("installed with a coordinator session running")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if rep := c.reports[0]; rep.Status != "failed" || !strings.HasPrefix(rep.Error, "sessions_running: ") || !strings.Contains(rep.Error, "70") {
		t.Errorf("report = %+v", rep)
	}
}

func TestStaleUpdateIsNotInstalled(t *testing.T) {
	c := &updateCollie{update: &machine.UpdateOffer{ID: 6, Version: "v0.16.0"}, conflict: true}
	u := &fakeUpdater{supported: true}
	cancel, done := runLoop(updateRunner(t, c, u))
	waitFor(t, "the downloading report", func() bool { return len(c.statuses()) == 1 })
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	if u.count() != 0 {
		t.Error("installed an update collie no longer holds")
	}
}

func TestUpdateToTheRunningVersionIsIgnored(t *testing.T) {
	// The new process (dev in tests) sees the offer it was started for before collie settles it.
	c := &updateCollie{update: &machine.UpdateOffer{ID: 7, Version: "dev"}}
	u := &fakeUpdater{supported: true}
	cancel, done := runLoop(updateRunner(t, c, u))
	waitFor(t, "heartbeats", func() bool { return c.beats() >= 3 })
	cancel()
	<-done
	if u.count() != 0 || len(c.statuses()) != 0 {
		t.Errorf("acted on its own version: installs %d, reports %v", u.count(), c.statuses())
	}
}

func TestUnsupportedAgentSaysWhyAndIgnoresOffers(t *testing.T) {
	c := &updateCollie{update: &machine.UpdateOffer{ID: 8, Version: "v0.16.0"}}
	u := &fakeUpdater{supported: false}
	cancel, done := runLoop(updateRunner(t, c, u))
	waitFor(t, "a heartbeat", func() bool { return len(c.statuses()) >= 1 || c.beats() >= 2 })
	waitFor(t, "the failure report", func() bool { return len(c.statuses()) == 1 })
	cancel()
	<-done
	c.mu.Lock()
	defer c.mu.Unlock()
	if got := string(c.heartbeats[0]["self_update"]); got != `{"supported":false,"reason":"dev build"}` {
		t.Errorf("self_update = %s", got)
	}
	if u.count() != 0 || !strings.HasPrefix(c.reports[0].Error, "not_writable: ") {
		t.Errorf("installs %d, reports %+v", u.count(), c.reports)
	}
}

func TestUpdateNudgeSendsAHeartbeatNow(t *testing.T) {
	c := &updateCollie{}
	r := updateRunner(t, c, &fakeUpdater{supported: true})
	// The heartbeat interval only ends with ctx: a second heartbeat can only come from the nudge.
	r.Sleep = func(ctx context.Context, d time.Duration) error {
		if d == HeartbeatInterval {
			<-ctx.Done()
			return ctx.Err()
		}
		return shortSleep(ctx, d)
	}
	cancel, done := runLoop(r)
	defer func() { cancel(); <-done }()
	waitFor(t, "the first heartbeat", func() bool { return c.beats() == 1 })
	time.Sleep(50 * time.Millisecond)
	if c.beats() != 1 {
		t.Fatalf("heartbeats = %d before the nudge", c.beats())
	}
	r.signalBeat()
	waitFor(t, "the heartbeat after the nudge", func() bool { return c.beats() == 2 })
}

func TestNoSelfUpdateWithoutAnUpdater(t *testing.T) {
	c := &updateCollie{update: &machine.UpdateOffer{ID: 9, Version: "v0.16.0"}}
	r := updateRunner(t, c, nil)
	r.Updater = nil
	cancel, done := runLoop(r)
	waitFor(t, "heartbeats", func() bool { return c.beats() >= 2 })
	cancel()
	<-done
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.heartbeats[0]["self_update"]; ok || len(c.reports) != 0 {
		t.Errorf("heartbeat %v, reports %v", c.heartbeats[0], c.reports)
	}
}
