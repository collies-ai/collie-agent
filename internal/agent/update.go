package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/selfupdate"
	"github.com/collies-ai/collie-agent/internal/version"
)

// ErrRestartForUpdate is what Loop returns once a new collie-agent is installed: its sessions are suspended and the
// caller starts the new binary in place of this process (syscall.Exec).
var ErrRestartForUpdate = errors.New("collie-agent was updated: restarting on the new binary")

// UpdateTimeout caps one self-update (download, checks and replace).
const UpdateTimeout = 10 * time.Minute

// Updater replaces this binary (internal/selfupdate.Updater with Support bound to the running binary).
type Updater interface {
	// Support says whether this binary can replace itself, and why not.
	Support() (bool, string)
	Install(ctx context.Context, version string) (selfupdate.Result, error)
}

// UpdateReporter is the part of the machine API a self-update reports its steps to.
type UpdateReporter interface {
	ReportUpdate(ctx context.Context, id int64, r machine.UpdateReport) error
}

type updateState struct {
	mu sync.Mutex
	// handled are the update ids already acted on, done or failed: collie keeps offering an update while it is in
	// progress, and a failed one is never retried.
	handled map[int64]bool
	busy    bool
	support *machine.SelfUpdate
}

// signalBeat asks the heartbeat loop for a heartbeat now without blocking.
func (r *Runner) signalBeat() {
	if r.beat == nil {
		return
	}
	select {
	case r.beat <- struct{}{}:
	default:
	}
}

func (r *Runner) updateReporter() UpdateReporter {
	rep, _ := r.API.(UpdateReporter)
	return rep
}

// selfUpdateSupport is the heartbeat's self_update, worked out once: nil without an Updater (not said).
func (r *Runner) selfUpdateSupport() *machine.SelfUpdate {
	if r.Updater == nil {
		return nil
	}
	r.upd.mu.Lock()
	defer r.upd.mu.Unlock()
	if r.upd.support == nil {
		ok, reason := r.Updater.Support()
		if ok && r.updateReporter() == nil {
			ok, reason = false, "this connection to collie cannot report updates"
		}
		r.upd.support = &machine.SelfUpdate{Supported: ok, Reason: reason}
	}
	return r.upd.support
}

// nonResumable lists the running sessions a restart would drop (coordinator sessions, sessions not resumable yet).
func (r *Runner) nonResumable() []int64 {
	if nr, ok := r.sessions.(interface{ NonResumable() []int64 }); ok {
		return nr.NonResumable()
	}
	return nil
}

// offerUpdate acts on the update a heartbeat answer carries, once per id, in the background.
func (r *Runner) offerUpdate(ctx context.Context, offer *machine.UpdateOffer) {
	if offer == nil || r.Updater == nil || r.updateReporter() == nil {
		return
	}
	r.upd.mu.Lock()
	if r.upd.handled == nil {
		r.upd.handled = map[int64]bool{}
	}
	if r.upd.handled[offer.ID] || r.upd.busy {
		r.upd.mu.Unlock()
		return
	}
	r.upd.handled[offer.ID] = true
	if offer.Version == version.Version {
		// This process is that version already (it is the one the update started): the heartbeat settles it.
		r.upd.mu.Unlock()
		return
	}
	r.upd.busy = true
	r.upd.mu.Unlock()
	go func() {
		defer func() {
			r.upd.mu.Lock()
			r.upd.busy = false
			r.upd.mu.Unlock()
		}()
		r.runUpdate(ctx, *offer)
	}()
}

// runUpdate installs the requested release and stops the runner to restart on it, reporting each step to collie. On
// any failure the running binary stays and keeps running.
func (r *Runner) runUpdate(ctx context.Context, offer machine.UpdateOffer) {
	log := r.logger()
	rep := r.updateReporter()
	report := func(status, errText string) error {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err := rep.ReportUpdate(rctx, offer.ID, machine.UpdateReport{Status: status, Error: errText, FromVersion: version.Version, ToVersion: offer.Version})
		if err != nil && !errors.Is(err, machine.ErrStaleUpdate) {
			log.Printf("update %d: reporting %s to collie: %v", offer.ID, status, err)
		}
		return err
	}
	failed := func(errText string) {
		log.Printf("update to %s failed: %s (still running %s)", offer.Version, errText, version.Version)
		_ = report("failed", errText)
	}

	log.Printf("collie asks to update collie-agent %s to %s (update %d)", version.Version, offer.Version, offer.ID)
	if ok, reason := r.Updater.Support(); !ok {
		failed(selfupdate.ReasonNotWritable + ": " + reason)
		return
	}
	if ids := r.nonResumable(); len(ids) > 0 {
		failed(sessionsRunning(ids, "nothing was changed"))
		return
	}
	if err := report("downloading", ""); errors.Is(err, machine.ErrStaleUpdate) {
		log.Printf("update %d is no longer the current one: not installing it", offer.ID)
		return
	}
	ictx, cancel := context.WithTimeout(ctx, UpdateTimeout)
	res, err := r.Updater.Install(ictx, offer.Version)
	cancel()
	if err != nil {
		var se *selfupdate.Error
		if !errors.As(err, &se) {
			err = &selfupdate.Error{Reason: selfupdate.ReasonReplace, Err: err}
		}
		failed(err.Error())
		return
	}
	if res.AlreadyInstalled {
		log.Printf("collie-agent %s is already installed (another profile updated it): restarting on it", offer.Version)
	} else {
		log.Printf("installed collie-agent %s", offer.Version)
	}
	// A session that cannot be suspended may have started while the release was downloading.
	if ids := r.nonResumable(); len(ids) > 0 {
		failed(sessionsRunning(ids, "the new binary is installed and runs from the next restart"))
		return
	}
	_ = report("installed", "")
	log.Printf("restarting on collie-agent %s: suspending the running sessions", offer.Version)
	r.stop(ErrRestartForUpdate)
}

func sessionsRunning(ids []int64, after string) string {
	return fmt.Sprintf("%s: %d session(s) that cannot be suspended are running (%v); %s", selfupdate.ReasonSessionsRunning, len(ids), ids, after)
}
