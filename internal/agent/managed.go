package agent

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

const (
	// cloneWorkers is how many repositories are cloned at once.
	cloneWorkers = 2
	// A clone cut short is tried again after CloneRetryMin, doubling up to cloneRetryMax, cloneTries times in all (about an
	// hour) before it counts as failed.
	cloneRetryMin = 30 * time.Second
	cloneRetryMax = 15 * time.Minute
	cloneTries    = 9
)

// managedClones is poimo-agent's own clones for the managed uses: the ones that leave it their folder.
type managedClones struct {
	// kick asks cloneLoop to look again (buffer 1). nil until Loop runs.
	kick chan struct{}
	// note is held while the states are worked out and written: state.json never gets an older one after a newer one, and
	// poimo hears none that is not there yet. It is taken before mu.
	note sync.Mutex

	mu sync.Mutex
	// wanted are the codebases with a managed use, by id, and served the repository (lowercase) whose clone their uses got
	// at the last bindings sync: only then can a session start there. wanted is nil until the first one.
	wanted map[int64]wantedClone
	served map[int64]string
	// failed are the attempts given up on, which poimo knows as failed for good.
	failed map[int64]failedClone
	tries  map[string]*cloneTry // by lowercase repository
	// looked says the first round ended: before it, saying that a clone is not ready would be a guess.
	looked  bool
	reports []config.CloneState
	saved   []config.FailedClone // failed, as state.json has it
}

type wantedClone struct {
	repo    string
	attempt int64
}

type failedClone struct {
	wantedClone
	reason string
}

// cloneTry is a repository being cloned, or waiting to be tried again.
type cloneTry struct {
	attempts map[int64]wantedClone // the wanted clones it answers, by codebase
	running  bool
	n        int
	next     time.Time
	reason   string // why the last one was cut short
}

func (m *managedClones) signal() {
	if m.kick == nil {
		return
	}
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// loadClones finds the clones earlier runs made, before anything is resumed or served, and the attempts they gave up on.
func (r *Runner) loadClones(st *config.State) {
	if r.Clones == nil {
		return
	}
	r.managed.kick = make(chan struct{}, 1)
	if err := r.Clones.Load(); err != nil {
		r.logger().Printf("reading poimo-agent's own clones: %v", err)
	}
	r.managed.failed = map[int64]failedClone{}
	r.managed.saved = st.FailedClones
	for _, c := range st.FailedClones {
		r.managed.failed[c.CodebaseID] = failedClone{wantedClone{c.Repo, c.Attempt}, c.Reason}
	}
}

// ownClone is the folder of poimo-agent's own clone for a codebase's managed uses, or why there is none now. repo is the
// name poimo gave with the use, "" to go by its list of codebases alone.
func (r *Runner) ownClone(gate *clones.Gate, codebaseID int64, repo string) (folder, refused string) {
	if r.Clones == nil {
		return "", "this poimo-agent has no place for clones of its own"
	}
	allowed, reason := gate.Allow(codebaseID)
	switch {
	case reason == clones.ReasonOff:
		return "", "cloning repositories is off on this machine (poimo-agent clones on)"
	case reason == clones.ReasonOwnerNotAllowed:
		return "", "this machine does not clone the repositories of this GitHub owner (poimo-agent clones on <owner> ...)"
	case reason != "", repo != "" && !strings.EqualFold(repo, allowed.FullName()):
		return "", "poimo-agent is waiting for poimo's list of repositories"
	}
	if folder = r.Clones.Find(allowed.FullName()); folder == "" {
		return "", "poimo-agent has no finished clone of its repository yet (poimo-agent clones)"
	}
	return folder, ""
}

// checkManaged says why a managed use gets no new session now, "" when it does. It reads the owner's setting again: a
// change counts from the next session, not from the next heartbeat. The gate in use stays as it is: reloadSettings changes
// it, together with what else depends on the setting.
func (r *Runner) checkManaged(b bindings.Binding) string {
	gate := &r.access.gate
	if r.ReloadSettings != nil {
		if s, err := r.ReloadSettings(); err == nil {
			gate = gate.With(s.CloneRepos)
		}
	}
	folder, refused := r.ownClone(gate, b.CodebaseID, "")
	if refused == "" && folder != b.Folder {
		return "poimo-agent's clone of the repository changed"
	}
	if refused != "" {
		r.managed.signal() // the person may have just removed the clone: cloneLoop makes it again
	}
	return refused
}

// resolveManaged is what a bindings sync needs to resolve the managed uses. The returned function records, once they are
// served, which ones got their clone.
func (r *Runner) resolveManaged(server []machine.Binding) (managed func(machine.Binding) (string, string), served func()) {
	wanted, got := map[int64]wantedClone{}, map[int64]string{}
	type own struct{ folder, refused string }
	found := map[int64]own{}
	for _, b := range server {
		if b.FolderSource != machine.FolderManaged {
			continue
		}
		if w, ok := wanted[b.CodebaseID]; ok && w.attempt >= b.CloneAttempt {
			continue
		}
		wanted[b.CodebaseID] = wantedClone{b.RepoFullName, b.CloneAttempt}
		folder, refused := r.ownClone(&r.access.gate, b.CodebaseID, b.RepoFullName)
		found[b.CodebaseID] = own{folder, refused}
		if refused == "" {
			got[b.CodebaseID] = strings.ToLower(b.RepoFullName)
		}
	}
	managed = func(b machine.Binding) (string, string) {
		o := found[b.CodebaseID]
		return o.folder, o.refused
	}
	return managed, func() {
		m := &r.managed
		m.mu.Lock()
		changed := !reflect.DeepEqual(m.wanted, wanted) && len(m.wanted)+len(wanted) > 0
		m.wanted, m.served = wanted, got
		m.mu.Unlock()
		if changed {
			m.signal()
		}
	}
}

// isServed says whether a codebase's managed uses got the clone of repo, and it is still there.
func (r *Runner) isServed(codebaseID int64, repo string) bool {
	return r.managed.served[codebaseID] == strings.ToLower(repo) && r.Clones.Find(repo) != ""
}

// cloneLoop makes the clones the managed uses need. It has a loop of its own because a clone can take an hour, and
// heartbeats, bindings and dispatches must not wait for it. When it returns no git is left running.
func (r *Runner) cloneLoop(ctx context.Context) error {
	var jobs sync.WaitGroup
	defer jobs.Wait()
	for {
		wait, err := r.cloneRound(ctx, &jobs)
		if err != nil {
			return err
		}
		if err := r.waitSignal(ctx, wait, r.managed.kick); err != nil {
			return nil
		}
	}
}

// cloneRound looks at what is wanted and what is there: it starts the clones that are missing, serves the ones that are
// finished, and tells poimo when something changed. It returns how long to wait for the next round. Its only error is a
// revocation.
func (r *Runner) cloneRound(ctx context.Context, jobs *sync.WaitGroup) (time.Duration, error) {
	m := &r.managed
	wait := InventoryInterval
	m.mu.Lock()
	pending := false
	for id, w := range m.wanted {
		repo, reason := r.access.gate.Allow(id)
		off := reason == clones.ReasonOff || reason == clones.ReasonOwnerNotAllowed
		pending = pending || !off && !(reason == "" && r.isServed(id, repo.FullName())) && m.failed[id].wantedClone != w
	}
	m.mu.Unlock()
	if pending {
		// poimo's list as it is now: what it no longer shares is not cloned.
		list, err := r.Remote.Codebases(ctx)
		switch {
		case errors.Is(err, machine.ErrRevoked):
			return 0, err
		case ctx.Err() != nil:
			return wait, nil
		case err != nil:
			r.logger().Printf("cloning: %v", err)
			return r.cloneRetryMin(), nil
		}
		if r.setCodebases(list) {
			r.access.signal()
		}
	}
	r.renameClones(ctx)

	m.mu.Lock()
	sync := false
	for id, w := range m.wanted {
		repo, reason := r.access.gate.Allow(id)
		switch {
		case reason == clones.ReasonOwnerNotAllowed && r.Clones.Find(w.repo) == "":
			m.failed[id] = failedClone{w, reason}
			continue
		case reason != "":
			continue
		case !strings.EqualFold(repo.FullName(), w.repo):
			sync = true // the use still has the name from before a change
			continue
		case r.Clones.Find(w.repo) != "":
			sync = sync || !r.isServed(id, w.repo)
			delete(m.failed, id)
			continue
		case m.failed[id].wantedClone == w:
			continue
		}
		delete(m.failed, id)
		if next := r.tryClone(ctx, jobs, repo, id, w); next > 0 {
			wait = min(wait, next)
		}
	}
	m.mu.Unlock()
	if sync {
		if err := r.syncBindings(ctx); err != nil {
			if errors.Is(err, machine.ErrRevoked) {
				return 0, err
			}
			if ctx.Err() == nil {
				r.logger().Printf("syncing bindings for poimo-agent's own clones: %v", err)
			}
			wait = min(wait, r.cloneRetryMin())
		}
	}
	m.mu.Lock()
	m.looked = true
	m.mu.Unlock()
	if r.noteClones() {
		r.signalBeat()
	}
	return wait, nil
}

func (r *Runner) cloneRetryMin() time.Duration {
	if r.CloneRetryMin > 0 {
		return r.CloneRetryMin
	}
	return cloneRetryMin
}

// tryClone clones repo in the background for a codebase that wants it, unless that is happening already or it is not time
// to try again: then it returns how long until it is. Every codebase of the repository shares it. It runs under m.mu.
func (r *Runner) tryClone(ctx context.Context, jobs *sync.WaitGroup, repo clones.Repo, id int64, w wantedClone) time.Duration {
	m := &r.managed
	key := strings.ToLower(repo.FullName())
	if m.tries == nil {
		m.tries = map[string]*cloneTry{}
	}
	t := m.tries[key]
	if t == nil {
		t = &cloneTry{attempts: map[int64]wantedClone{}}
		m.tries[key] = t
	}
	if !t.running && t.attempts[id] != w {
		t.n, t.next = 0, time.Time{} // a person asked to try again, or another project wants it
	}
	if t.running {
		if _, ok := t.attempts[id]; !ok {
			t.attempts[id] = w
		}
		return 0
	}
	t.attempts[id] = w
	if left := t.next.Sub(r.now()); left > 0 {
		return left
	}
	running := 0
	for _, o := range m.tries {
		if o.running {
			running++
		}
	}
	if running >= cloneWorkers {
		return 0 // the end of one of them starts another round
	}
	t.running = true
	t.n++
	jobs.Add(1)
	go func() {
		defer jobs.Done()
		r.logger().Printf("cloning %s", repo.FullName())
		dir, err := clones.Cloner{Store: r.Clones, Access: r.Access}.Clone(ctx, repo)
		r.cloneEnded(repo.FullName(), t, dir, err)
		m.signal()
	}()
	return 0
}

func (r *Runner) cloneEnded(name string, t *cloneTry, dir string, err error) {
	m := &r.managed
	m.mu.Lock()
	defer m.mu.Unlock()
	t.running = false
	var failed *clones.Error
	switch {
	case err == nil:
		r.logger().Printf("cloned %s into %s", name, dir)
	case !errors.As(err, &failed):
		// Stopping, or no longer allowed: it says nothing about the repository. The next round decides.
	case failed.Retry() && t.n < cloneTries:
		delay := min(r.cloneRetryMin()<<(t.n-1), cloneRetryMax)
		t.next, t.reason = r.now().Add(delay), failed.Reason
		r.logger().Printf("cloning %s was cut short (%s): trying again in %s", name, failed.Reason, delay)
		return
	default:
		r.logger().Printf("could not clone %s: %s (`poimo-agent clones` says what to do)", name, failed.Reason)
		for id, w := range t.attempts {
			m.failed[id] = failedClone{w, failed.Reason}
		}
	}
	delete(m.tries, strings.ToLower(name))
}

// renameClones follows the repositories renamed on GitHub in poimo-agent's own clones, never in a checkout of the
// person's.
func (r *Runner) renameClones(ctx context.Context) {
	r.access.mu.Lock()
	codebases := r.access.codebases
	r.access.mu.Unlock()
	taken := map[string]bool{} // a name another shared repository has now
	for _, c := range codebases {
		taken[strings.ToLower(c.RepoFullName)] = true
	}
	for _, c := range codebases {
		repo, reason := r.access.gate.Allow(c.CodebaseID)
		if reason != "" {
			continue
		}
		for _, former := range c.FormerRepoFullNames {
			if taken[strings.ToLower(former)] {
				continue
			}
			renamed, err := r.Clones.Rename(ctx, former, repo)
			if err != nil {
				r.logger().Printf("%s is now %s: could not update poimo-agent's clone (trying again later): %v", former, repo.FullName(), err)
			} else if renamed {
				r.logger().Printf("%s is now %s on GitHub: updated the remote of poimo-agent's clone", former, repo.FullName())
			}
		}
	}
}

// noteClones works out each wanted clone's state, for poimo and for `status`, and reports whether one changed. Before the
// first bindings sync nothing is known about them, and it leaves what the last run wrote.
func (r *Runner) noteClones() bool {
	r.managed.note.Lock()
	defer r.managed.note.Unlock()
	r.access.mu.Lock()
	former := map[int64][]string{}
	for _, c := range r.access.codebases {
		former[c.CodebaseID] = c.FormerRepoFullNames
	}
	r.access.mu.Unlock()
	m := &r.managed
	m.mu.Lock()
	if m.wanted == nil {
		m.mu.Unlock()
		return false
	}
	reports := []config.CloneState{}
	for id, w := range m.wanted {
		c := config.CloneState{CodebaseID: id, Repo: w.repo, Attempt: w.attempt, Former: former[id], At: r.now()}
		repo, reason := r.access.gate.Allow(id)
		if reason == "" {
			c.Repo = repo.FullName()
		}
		gaveUp := m.failed[id].wantedClone == w
		switch {
		case reason == "" && r.isServed(id, c.Repo):
			c.State, c.Folder = machine.CloneReady, r.Clones.Find(c.Repo)
		case gaveUp && (reason == "" || reason == clones.ReasonOwnerNotAllowed):
			c.State, c.Reason = machine.CloneFailed, m.failed[id].reason
		case reason != "":
			// Off, or no longer shared: poimo knows it already, and takes a clone that is not in the list for one that is
			// not ready. Reporting it as failed would be for good.
			continue
		default:
			c.State = machine.CloneCloning
			if t := m.tries[strings.ToLower(c.Repo)]; t != nil {
				c.Reason = t.reason
			}
		}
		for _, old := range m.reports {
			if old.CodebaseID == id && old.Repo == c.Repo && old.Attempt == c.Attempt && old.State == c.State && old.Reason == c.Reason {
				c.At = old.At
			}
		}
		reports = append(reports, c)
	}
	slices.SortFunc(reports, func(a, b config.CloneState) int { return int(a.CodebaseID - b.CodebaseID) })
	changed := !reflect.DeepEqual(reports, m.reports)
	m.reports = reports
	var failed []config.FailedClone
	for id, f := range m.failed {
		failed = append(failed, config.FailedClone{CodebaseID: id, Repo: f.repo, Attempt: f.attempt, Reason: f.reason})
	}
	slices.SortFunc(failed, func(a, b config.FailedClone) int { return int(a.CodebaseID - b.CodebaseID) })
	save := changed || !slices.Equal(failed, m.saved)
	m.saved = failed
	m.mu.Unlock()
	if save {
		r.updateState(func(st *config.State) { st.Clones, st.FailedClones = reports, failed })
	}
	return changed
}

// heartbeatClones is the heartbeat's clones, nil while not known. It copies field by field: folders stay here.
func (r *Runner) heartbeatClones() []machine.Clone {
	if r.Clones == nil {
		return nil
	}
	r.managed.mu.Lock()
	looked := r.managed.looked && r.managed.wanted != nil
	r.managed.mu.Unlock()
	if !looked {
		return nil
	}
	r.noteClones()
	r.managed.mu.Lock()
	defer r.managed.mu.Unlock()
	out := make([]machine.Clone, 0, len(r.managed.reports))
	for _, c := range r.managed.reports {
		out = append(out, machine.Clone{CodebaseID: c.CodebaseID, RepoFullName: c.Repo, Attempt: c.Attempt, State: c.State, Reason: c.Reason, At: c.At.UTC()})
	}
	return out
}
