package agent

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/clones/githubtest"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// cloneAgent is a poimo-agent on one machine that can be stopped and started again, with real git and a stand-in
// github.com.
type cloneAgent struct {
	t        *testing.T
	f        *fakeCollie
	gh       *githubtest.Server
	p        config.Profile
	logs     syncBuffer
	sessions *recSessions
	repos    []discovery.Repo // what discovery finds
	stop     func()
}

func newCloneAgent(t *testing.T, settings string) *cloneAgent {
	t.Helper()
	a := &cloneAgent{t: t, f: newFakeCollie(t), gh: githubtest.New(t), p: config.Profile{Name: "default", Dir: t.TempDir(), ReposDir: filepath.Join(t.TempDir(), "repos")}}
	a.set(settings)
	a.gh.Commit("acme/api", "main", "a.txt", "1")
	a.f.codebases = []machine.Codebase{{CodebaseID: 1, Codebase: "api", Project: "one", RepoFullName: "acme/api"}, {CodebaseID: 2, Codebase: "server", Project: "two", RepoFullName: "acme/api"}}
	return a
}

func (a *cloneAgent) set(settings string) {
	a.t.Helper()
	if err := os.WriteFile(a.p.SettingsPath(), []byte(settings), 0o600); err != nil {
		a.t.Fatal(err)
	}
}

// managedUse is a use whose folder is left to poimo-agent.
func managedUse(runner, codebase, attempt int64, repo string) machine.Binding {
	return machine.Binding{RunnerID: runner, CodebaseID: codebase, Project: "p", Codebase: "c", RepoFullName: repo, Purpose: "code", Agents: map[string]string{"code": "claude"},
		MaxConcurrency: 5, FolderSource: machine.FolderManaged, CloneAttempt: attempt}
}

func (a *cloneAgent) use(codebases []machine.Codebase, bs ...machine.Binding) {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	if codebases != nil {
		a.f.codebases = codebases
		a.f.codebasesV++
	}
	a.f.bindings = bs
	a.f.bindingsV++
}

func (a *cloneAgent) start() {
	a.t.Helper()
	settings, err := a.p.LoadSettings()
	if err != nil {
		a.t.Fatal(err)
	}
	client := machine.NewClient(a.f.srv.URL, "tok", "test")
	a.sessions = &recSessions{}
	r := &Runner{Profile: a.p, MachineID: "1", API: client, Remote: client, Settings: settings, ReloadSettings: a.p.LoadSettings, Sessions: a.sessions,
		Log: log.New(&a.logs, "", 0), Access: clones.Checker{Transport: a.gh.Transport()}, Clones: &clones.Store{Dir: a.p.ReposDir}, CloneRetryMin: 50 * time.Millisecond,
		FindAgents: func(context.Context) []machine.Agent { return nil },
		Discover:   func(_, _ []string) ([]discovery.Repo, []discovery.Skipped) { return a.repos, nil },
		CheckGit:   func(context.Context) discovery.GitCheck { return discovery.GitCheck{} },
		CheckGh:    func(context.Context) discovery.GhCheck { return discovery.GhCheck{} },
		Sleep:      shortSleep}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Loop(ctx) }()
	stopped := false
	a.stop = func() {
		if !stopped {
			stopped = true
			cancel()
			<-done
		}
	}
	a.t.Cleanup(a.stop)
}

// reported are the states of a codebase's clone in the heartbeats so far, without repeating: "state reason attempt repo".
func (a *cloneAgent) reported(codebase int64) []string {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	var out []string
	for _, hb := range a.f.heartbeats {
		for _, c := range hb.Clones {
			if c.CodebaseID != codebase {
				continue
			}
			s := strings.Join(strings.Fields(c.State+" "+c.Reason+" "+string(rune('0'+c.Attempt))+" "+c.RepoFullName), " ")
			if len(out) == 0 || out[len(out)-1] != s {
				out = append(out, s)
			}
		}
	}
	return out
}

func (a *cloneAgent) waitReported(codebase int64, want string) {
	a.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if got := a.reported(codebase); len(got) > 0 && got[len(got)-1] == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	a.t.Fatalf("codebase %d reported %q, want %q last; log:\n%s", codebase, a.reported(codebase), want, a.logs.String())
}

func (a *cloneAgent) neverReady() {
	a.t.Helper()
	for _, id := range []int64{1, 2} {
		if got := a.reported(id); slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "ready") }) {
			a.t.Errorf("codebase %d was reported ready: %q", id, got)
		}
	}
}

// beats waits for n more heartbeats.
func (a *cloneAgent) beats(n int) {
	a.t.Helper()
	count := func() int { a.f.mu.Lock(); defer a.f.mu.Unlock(); return len(a.f.heartbeats) }
	from := count()
	waitFor(a.t, "heartbeats", func() bool { return count() >= from+n })
}

// offer sends work and returns the ack.
func (a *cloneAgent) offer(id, runner int64) ackRec {
	a.t.Helper()
	before := len(a.f.snapshotAcks())
	a.f.offer(offerFor(id, runner))
	waitFor(a.t, "the ack", func() bool { return len(a.f.snapshotAcks()) > before })
	return a.f.snapshotAcks()[before]
}

func (a *cloneAgent) cloned() (n int) {
	for _, c := range a.gh.Calls() {
		if strings.HasPrefix(c.Args, "clone ") {
			n++
		}
	}
	return n
}

// The whole way with no root folders: two projects' uses of one repository share one clone, poimo hears ready only once a
// session starts there, and nothing that leaves the machine says where that is.
func TestAManagedUseIsClonedServedAndThenReady(t *testing.T) {
	a := newCloneAgent(t, `{"clone_repos": true}`)
	a.f.bindings = []machine.Binding{managedUse(11, 1, 3, "acme/api"), managedUse(12, 2, 4, "acme/api")}
	a.gh.Hang(true)
	a.start()
	a.gh.WaitHung()
	a.waitReported(1, "cloning 3 acme/api")
	if ack := a.offer(1, 11); ack.Accepted || strings.Contains(ack.Reason, a.p.ReposDir) {
		t.Errorf("while cloning: %+v", ack)
	}
	a.neverReady()
	a.stop()
	a.gh.Hang(false)
	a.gh.ForgetCalls()
	a.start()
	a.waitReported(1, "ready 3 acme/api")
	a.waitReported(2, "ready 4 acme/api")
	if n := a.cloned(); n != 1 {
		t.Errorf("cloned %d times", n)
	}
	for i, runner := range []int64{11, 12} {
		if ack := a.offer(int64(10+i), runner); !ack.Accepted {
			t.Errorf("runner %d: %+v", runner, ack)
		}
	}
	waitFor(t, "the sessions", func() bool { a.sessions.mu.Lock(); defer a.sessions.mu.Unlock(); return len(a.sessions.started) == 2 })
	dir := a.sessions.started[0].Binding.Folder
	if name, ok := clones.Marked(dir); !ok || name != "acme/api" || a.sessions.started[1].Binding.Folder != dir {
		t.Errorf("folders = %s, %s", dir, a.sessions.started[1].Binding.Folder)
	}
	a.f.mu.Lock()
	for _, hb := range a.f.rawHBs {
		b, _ := json.Marshal(hb)
		if strings.Contains(string(b), "repos/") || !strings.Contains(string(hb["capabilities"]), `"managed_clones":true`) {
			t.Errorf("heartbeat = %s", b)
		}
	}
	a.f.mu.Unlock()

	// After a restart it is served at once, and never reported as anything else.
	a.stop()
	a.f.mu.Lock()
	a.f.heartbeats = nil
	a.f.mu.Unlock()
	a.gh.ForgetCalls()
	a.start()
	a.waitReported(1, "ready 3 acme/api")
	if got := a.reported(1); len(got) != 1 || a.cloned() != 0 {
		t.Errorf("after a restart: %q, cloned %d times", got, a.cloned())
	}
	a.stop() // state.json is written right after the heartbeat hears it
	st, _ := a.p.LoadState()
	if len(st.Clones) != 2 || st.Clones[0].Folder != dir {
		t.Errorf("state = %+v", st.Clones)
	}
}

// A clone cut short is tried again without anyone asking, still cloning for poimo.
func TestACutCloneIsTriedAgainByItself(t *testing.T) {
	a := newCloneAgent(t, `{"clone_repos": true}`)
	a.f.bindings = []machine.Binding{managedUse(11, 1, 1, "acme/api")}
	a.gh.Down(true)
	a.start()
	a.waitReported(1, "cloning network 1 acme/api")
	a.neverReady()
	a.gh.Down(false)
	a.waitReported(1, "ready 1 acme/api")
	for _, s := range a.reported(1) {
		if strings.HasPrefix(s, "failed") {
			t.Errorf("reported %q", s)
		}
	}
}

// A full disk waits for a person: neither time nor a restart tries again, only a new attempt.
func TestAFailedCloneWaitsForANewAttempt(t *testing.T) {
	a := newCloneAgent(t, `{"clone_repos": true}`)
	a.f.bindings = []machine.Binding{managedUse(11, 1, 1, "acme/api")}
	a.gh.InClone("for last; do :; done\nmkdir -p \"$last/.git\"\necho 'fatal: No space left on device' >&2\nexit 128\n")
	a.start()
	a.waitReported(1, "failed no_disk 1 acme/api")
	a.gh.InClone("")
	a.beats(5)
	a.stop()
	a.start()
	a.beats(5)
	a.waitReported(1, "failed no_disk 1 acme/api")
	if n := a.cloned(); n != 1 {
		t.Errorf("cloned %d times", n)
	}
	a.neverReady()
	if ack := a.offer(1, 11); ack.Accepted {
		t.Error("served a clone that failed")
	}
	a.use(nil, managedUse(11, 1, 2, "acme/api"))
	a.waitReported(1, "ready 2 acme/api")
}

// It fails, and then poimo-agent restarts twice while poimo does not answer: the attempt still counts as failed.
func TestAFailedAttemptOutlivesRestartsWithoutPoimo(t *testing.T) {
	a := newCloneAgent(t, `{"clone_repos": true}`)
	a.f.bindings = []machine.Binding{managedUse(11, 1, 1, "acme/api")}
	a.gh.InClone("for last; do :; done\nmkdir -p \"$last/.git\"\necho 'fatal: No space left on device' >&2\nexit 128\n")
	a.start()
	a.waitReported(1, "failed no_disk 1 acme/api")
	a.stop()
	a.gh.InClone("")
	for range 2 {
		store := &clones.Store{Dir: a.p.ReposDir}
		st, err := a.p.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		r := &Runner{Profile: a.p, Clones: store, Log: log.New(&a.logs, "", 0), state: st}
		r.loadClones(st)
		r.managed.looked = true
		if r.noteClones() || r.heartbeatClones() != nil {
			t.Error("told something about clones before poimo said which it wants")
		}
		// The uses arrive, and not yet the list of repositories.
		_, served := r.resolveManaged(a.f.bindings)
		served()
		r.noteClones()
	}
	a.start()
	a.waitReported(1, "failed no_disk 1 acme/api")
	a.beats(5)
	if n := a.cloned(); n != 1 {
		t.Errorf("cloned %d times", n)
	}
}

// Without the setting nothing is cloned and config.json is not touched; a use with a folder is served from the same one
// whatever the setting, and so is a managed use with a folder pinned in config.json.
func TestTheSettingDecidesAndFoldersStayAsTheyWere(t *testing.T) {
	folder, _ := filepath.EvalSymlinks(t.TempDir())
	theirs := managedUse(12, 2, 0, "acme/api")
	theirs.Folder, theirs.FolderSource = folder, ""
	for name, tc := range map[string]struct {
		setting string
		clones  bool
	}{"missing": {"", false}, "off": {`"clone_repos": false, `, false}, "another owner": {`"clone_repos": ["other"], `, false}, "on": {`"clone_repos": true, `, true}} {
		t.Run(name, func(t *testing.T) {
			settings := `{` + tc.setting + `"max_concurrency": 5, "root_folders": ["` + folder + `"], "bindings": [{"runner_id": 13, "folder": "` + folder + `"}]}`
			a := newCloneAgent(t, settings)
			a.f.bindings = []machine.Binding{managedUse(11, 1, 1, "acme/api"), theirs, managedUse(13, 1, 1, "acme/api")}
			a.start()
			if tc.clones {
				a.waitReported(1, "ready 1 acme/api")
			} else {
				a.beats(10)
				a.neverReady()
			}
			if ack := a.offer(1, 11); ack.Accepted != tc.clones {
				t.Errorf("the managed use: %+v", ack)
			}
			a.offer(2, 12)
			a.offer(3, 13)
			want := map[bool]int{true: 3, false: 2}[tc.clones]
			waitFor(t, "the sessions", func() bool {
				a.sessions.mu.Lock()
				defer a.sessions.mu.Unlock()
				return len(a.sessions.started) >= want
			})
			a.sessions.mu.Lock()
			for _, s := range a.sessions.started {
				if s.Binding.RunnerID != 11 && s.Binding.Folder != folder {
					t.Errorf("runner %d works in %s", s.Binding.RunnerID, s.Binding.Folder)
				}
			}
			if len(a.sessions.started) != want {
				t.Errorf("%d sessions, want %d", len(a.sessions.started), want)
			}
			a.sessions.mu.Unlock()
			a.stop()
			if b, _ := os.ReadFile(a.p.SettingsPath()); string(b) != settings {
				t.Errorf("config.json is now %s", b)
			}
			if _, err := os.Stat(a.p.ReposDir); (err == nil) != tc.clones || (a.cloned() > 0) != tc.clones {
				t.Errorf("clones folder: %v, cloned %d times", err, a.cloned())
			}
		})
	}
}

// The owner turns it off: the next session is refused before any heartbeat, and the clone counts again when it is back on.
func TestTurningItOffStopsNewSessionsAtOnce(t *testing.T) {
	a := newCloneAgent(t, `{"clone_repos": true}`)
	a.f.bindings = []machine.Binding{managedUse(11, 1, 1, "acme/api")}
	a.start()
	a.waitReported(1, "ready 1 acme/api")
	a.set(`{"clone_repos": false}`)
	if ack := a.offer(1, 11); ack.Accepted {
		t.Error("started a session after it was turned off")
	}
	waitFor(t, "poimo to hear it", func() bool {
		a.f.mu.Lock()
		defer a.f.mu.Unlock()
		hb := a.f.heartbeats[len(a.f.heartbeats)-1]
		return !hb.ManagedClones.Enabled && len(hb.Clones) == 0 && string(a.f.rawHBs[len(a.f.rawHBs)-1]["clones"]) == "[]"
	})
	a.set(`{"clone_repos": ["acme"]}`)
	a.waitReported(1, "ready 1 acme/api")
	waitFor(t, "work again", func() bool { return a.offer(time.Now().UnixNano(), 11).Accepted })
	if n := a.cloned(); n != 1 {
		t.Errorf("cloned %d times", n)
	}
}

// Off for one offer and on again before the next heartbeat: that offer is refused, and nothing is left off.
func TestTurningItOffAndOnBetweenHeartbeats(t *testing.T) {
	store := filepath.Join(t.TempDir(), "repos")
	folder := filepath.Join(store, "acme", "api")
	if err := os.MkdirAll(filepath.Join(folder, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, ".git", "poimo-agent-clone.json"), []byte(`{"repo":"acme/api"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	on, off := &config.CloneRepos{All: true}, &config.CloneRepos{}
	file := on
	r := &Runner{Log: log.New(io.Discard, "", 0), Settings: &config.Settings{CloneRepos: on}, Clones: &clones.Store{Dir: store},
		ReloadSettings: func() (*config.Settings, error) { return &config.Settings{CloneRepos: file}, nil }}
	if err := r.Clones.Load(); err != nil {
		t.Fatal(err)
	}
	r.setCloneRepos(on)
	r.setCodebases([]machine.Codebase{{CodebaseID: 1, RepoFullName: "acme/api"}})
	use := bindings.Binding{Binding: machine.Binding{CodebaseID: 1, Folder: r.Clones.Find("acme/api")}, Managed: true}
	if why := r.checkManaged(use); why != "" {
		t.Fatalf("on: %s", why)
	}
	file = off
	if why := r.checkManaged(use); !strings.Contains(why, "off") {
		t.Errorf("off: %q", why)
	}
	file = on
	r.reloadSettings()
	if folder, why := r.ownClone(&r.access.gate, 1, "acme/api"); folder != use.Folder {
		t.Errorf("on again: %q, %s", folder, why)
	}
	// The other way: a yes counts for the offer, and for the rest once the heartbeat reads it.
	file = off
	r.reloadSettings()
	file = on
	if why := r.checkManaged(use); why != "" {
		t.Errorf("on for one offer: %s", why)
	}
	file = off
	r.reloadSettings()
	if folder, _ := r.ownClone(&r.access.gate, 1, "acme/api"); folder != "" {
		t.Errorf("off again: %q", folder)
	}
}

// The repository is renamed on GitHub: same folder, same attempt, new name.
func TestARenamedRepositoryKeepsItsClone(t *testing.T) {
	a := newCloneAgent(t, `{"clone_repos": true}`)
	a.f.bindings = []machine.Binding{managedUse(11, 1, 1, "acme/api")}
	a.start()
	a.waitReported(1, "ready 1 acme/api")
	a.gh.Rename("acme/api", "acme/server")
	a.use([]machine.Codebase{{CodebaseID: 1, RepoFullName: "acme/server", FormerRepoFullNames: []string{"acme/api"}}}, managedUse(11, 1, 1, "acme/server"))
	a.waitReported(1, "ready 1 acme/server")
	st, _ := a.p.LoadState() // what poimo heard is already there
	if a.cloned() != 1 || len(st.Clones) != 1 || !strings.HasSuffix(st.Clones[0].Folder, "/acme/api") || !slices.Equal(st.Clones[0].Former, []string{"acme/api"}) {
		t.Errorf("cloned %d times, state = %+v", a.cloned(), st.Clones)
	}
}

// With the person's own checkout on the machine: poimo hears about that one only, and nothing in it changes.
func TestThePersonsCheckoutIsLeftAlone(t *testing.T) {
	a := newCloneAgent(t, `{"clone_repos": true}`)
	theirs, _ := filepath.EvalSymlinks(t.TempDir())
	a.gh.Git(theirs, "clone", "--quiet", "--origin", "origin", a.gh.Bare("acme/api"), ".")
	a.gh.Git(theirs, "remote", "set-url", "origin", "https://github.com/acme/api.git")
	if err := os.WriteFile(filepath.Join(theirs, ".env"), []byte("X=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		config, _ := os.ReadFile(filepath.Join(theirs, ".git", "config"))
		return string(config) + a.gh.Git(theirs, "for-each-ref") + a.gh.Git(theirs, "worktree", "list") + a.gh.Git(theirs, "status", "--porcelain", "--ignored")
	}
	before := snapshot()
	a.repos = []discovery.Repo{{Path: theirs, Source: discovery.SourceClaude, Remotes: []discovery.Remote{{Name: "origin", URL: "https://github.com/acme/api.git"}}}}
	a.f.bindings = []machine.Binding{managedUse(11, 1, 1, "acme/api")}
	a.start()
	a.waitReported(1, "ready 1 acme/api")
	if ack := a.offer(1, 11); !ack.Accepted {
		t.Fatalf("ack = %+v", ack)
	}
	a.stop()
	if after := snapshot(); after != before {
		t.Errorf("the checkout changed from\n%s\nto\n%s", before, after)
	}
	for _, c := range a.gh.Calls() {
		if strings.HasPrefix(c.Dir, theirs) || strings.Contains(c.Args, theirs) {
			t.Errorf("ran in it: %+v", c)
		}
	}
	if dir := a.sessions.started[0].Binding.Folder; dir == theirs {
		t.Errorf("the session works in %s", dir)
	}
}
