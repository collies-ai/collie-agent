package agent

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// accessWorkers is how many repositories are checked at once.
const accessWorkers = 4

// repoAccess is what this machine can do in the shared repositories, as last checked.
type repoAccess struct {
	gate clones.Gate
	// kick asks accessLoop for a round of checks (buffer 1). nil until Loop runs.
	kick chan struct{}

	mu        sync.Mutex
	setting   *config.CloneRepos
	codebases []machine.Codebase // poimo's latest answer; nil before the first
	changedAt time.Time          // when the setting or the codebases last changed
	results   map[string]accessResult
}

// accessResult is one repository's check, kept by its lowercase name.
type accessResult struct {
	clones.Access
	at time.Time
}

func (a *repoAccess) signal() {
	if a.kick == nil {
		return
	}
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// setCloneRepos applies config.json's clone_repos. The gate has it at once, so a round of checks in progress stops using a
// repository that is no longer allowed.
func (r *Runner) setCloneRepos(s *config.CloneRepos) {
	r.access.gate.SetSetting(s)
	r.access.mu.Lock()
	r.access.setting, r.access.changedAt = s, r.now()
	r.access.mu.Unlock()
	r.access.signal()
	r.managed.signal()
}

// setCodebases applies poimo's latest list of shared codebases and reports whether it changed.
func (r *Runner) setCodebases(list []machine.Codebase) bool {
	r.access.gate.SetCodebases(list)
	r.access.mu.Lock()
	defer r.access.mu.Unlock()
	same := r.access.codebases != nil && slices.EqualFunc(r.access.codebases, list, func(a, b machine.Codebase) bool {
		return a.CodebaseID == b.CodebaseID && a.RepoFullName == b.RepoFullName && slices.Equal(a.FormerRepoFullNames, b.FormerRepoFullNames)
	})
	if same {
		return false
	}
	r.access.codebases, r.access.changedAt = append([]machine.Codebase{}, list...), r.now()
	r.managed.signal()
	return true
}

// accessLoop checks what this machine can do in the shared repositories whenever it is asked to: after each inventory
// (every InventoryInterval, or when poimo says to look again) and when the setting changes. It has a loop of its own
// because GitHub, gh or a keyring can take long to answer, and heartbeats and dispatches must not wait for them.
func (r *Runner) accessLoop(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.access.kick:
		}
		r.checkAccess(ctx)
		if ctx.Err() != nil {
			return nil
		}
		access := r.accessStates()
		r.updateState(func(st *config.State) { st.RepoAccess = access })
		r.signalBeat()
	}
}

// checkAccess checks every shared repository the gate allows, once each however many codebases have it, and forgets what
// it knew about the others.
func (r *Runner) checkAccess(ctx context.Context) {
	r.access.mu.Lock()
	codebases := r.access.codebases
	r.access.mu.Unlock()
	allowed := map[string]clones.Repo{}
	for _, c := range codebases {
		if repo, reason := r.access.gate.Allow(c.CodebaseID); reason == "" {
			allowed[strings.ToLower(repo.FullName())] = repo
		}
	}
	r.access.mu.Lock()
	if r.access.results == nil {
		r.access.results = map[string]accessResult{}
	}
	for key := range r.access.results {
		if _, ok := allowed[key]; !ok {
			delete(r.access.results, key)
		}
	}
	r.access.mu.Unlock()

	var wg sync.WaitGroup
	slots := make(chan struct{}, accessWorkers)
	for key, repo := range allowed {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			found, err := r.Access.Check(ctx, repo)
			if err != nil {
				return // no longer allowed, or stopping
			}
			r.access.mu.Lock()
			before, known := r.access.results[key]
			r.access.results[key] = accessResult{Access: found, at: r.now()}
			r.access.mu.Unlock()
			if !known || before.Read != found.Read || before.Push != found.Push || before.Reason != found.Reason {
				r.logger().Printf("access to %s: read %s, push %s%s", repo.FullName(), found.Read, found.Push, inParens(found.Reason))
			}
		}()
	}
	wg.Wait()
}

func inParens(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}

// accessStates is every shared codebase with what this machine can do in its repository now: the gate's reason where it
// does not allow it, otherwise the last check. One not checked yet is left out. nil until poimo sent its codebases.
func (r *Runner) accessStates() []config.RepoAccessState {
	r.access.mu.Lock()
	defer r.access.mu.Unlock()
	if r.access.codebases == nil {
		return nil
	}
	out := []config.RepoAccessState{}
	for _, c := range r.access.codebases {
		st := config.RepoAccessState{CodebaseID: c.CodebaseID, Repo: c.RepoFullName, Read: clones.Unknown, Push: clones.Unknown}
		repo, reason := r.access.gate.Allow(c.CodebaseID)
		if reason != "" {
			st.Reason, st.CheckedAt = reason, r.access.changedAt
		} else if res, ok := r.access.results[strings.ToLower(repo.FullName())]; ok {
			st.Read, st.Push, st.Reason, st.CheckedAt, st.SSOLink = res.Read, res.Push, res.Reason, res.at, res.SSOLink
		} else {
			continue
		}
		out = append(out, st)
	}
	return out
}

// heartbeatAccess is the heartbeat's managed_clones and repo_access. It copies field by field: the SSO link stays here.
func (r *Runner) heartbeatAccess() (machine.ManagedClones, []machine.RepoAccess) {
	r.access.mu.Lock()
	enabled := r.access.setting.Enabled()
	r.access.mu.Unlock()
	states := r.accessStates()
	if states == nil {
		return machine.ManagedClones{Enabled: enabled}, nil
	}
	out := make([]machine.RepoAccess, 0, len(states))
	for _, s := range states {
		out = append(out, machine.RepoAccess{CodebaseID: s.CodebaseID, RepoFullName: s.Repo, Read: s.Read, Push: s.Push, Reason: s.Reason, CheckedAt: s.CheckedAt.UTC()})
	}
	return machine.ManagedClones{Enabled: enabled}, out
}
