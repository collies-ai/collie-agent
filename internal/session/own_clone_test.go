package session

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/clones/githubtest"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// ownClone makes poimo-agent's own clone of acme/api, on a stand-in github.com.
func ownClone(t *testing.T) (*Manager, *fakeAPI, *githubtest.Server, string, string) {
	t.Helper()
	m, api, _, out := env(t)
	gh := githubtest.New(t)
	gh.Commit("acme/api", "main", "a.txt", "1")
	g := &clones.Gate{}
	g.SetSetting(&config.CloneRepos{All: true})
	g.SetCodebases([]machine.Codebase{{CodebaseID: 1, RepoFullName: "acme/api"}})
	repo, reason := g.Allow(1)
	if reason != "" {
		t.Fatal(reason)
	}
	dir, err := clones.Cloner{Store: &clones.Store{Dir: filepath.Join(t.TempDir(), "repos")}, Access: clones.Checker{Transport: gh.Transport()}}.Clone(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	allowFolders(m, dir)
	gh.ForgetCalls()
	return m, api, gh, dir, out
}

// A session starts at the latest commit of the branch GitHub names now, and every git command in the clone's main folder,
// cleanup included, runs with a session's identity.
func TestASessionInItsOwnCloneStartsFromTheLatestCode(t *testing.T) {
	m, api, gh, dir, out := ownClone(t)
	want := gh.Commit("acme/api", "trunk", "b.txt", "2")
	gh.Git(gh.Bare("acme/api"), "symbolic-ref", "HEAD", "refs/heads/trunk")
	m.RepoSetup = config.RepoSetup{Repos: []string{"acme/api"}}
	run(t, m, session(1, "codex", dir, "auto"))
	if finished, reasons, _, _ := finishedEvents(api); len(finished) != 1 || finished[0] != 0 {
		t.Fatalf("finished = %v %q", finished, reasons)
	}
	if !exists(filepath.Join(out, "codex")) {
		t.Error("the agent did not run")
	}
	if got := gh.Git(dir, "rev-parse", "origin/HEAD"); got != want {
		t.Errorf("origin/HEAD = %s, want %s", got, want)
	}
	if got := gh.Git(dir, "branch", "--list", "poimo/*"); got != "" {
		t.Errorf("left branches: %s", got)
	}
	n := 0
	for _, c := range gh.Calls() {
		inMain := strings.HasPrefix(c.Args, "-C "+dir+" ") || c.Dir == dir
		if c.Tool != "git" || !inMain {
			continue
		}
		n++
		if c.Purpose != "code" || c.Repo != "acme/api" {
			t.Errorf("ran without a session's identity: %+v", c)
		}
	}
	if n < 8 {
		t.Errorf("only %d git commands seen in the clone", n)
	}
}

// Without the latest code no session starts there, and poimo hears why: with no folder and nothing git said.
func TestAFailedFetchInItsOwnCloneStartsNoSession(t *testing.T) {
	for name, loop := range map[string]bool{"a build": false, "a codebase loop": true} {
		t.Run(name, func(t *testing.T) {
			m, api, gh, dir, out := ownClone(t)
			gh.Down(true)
			s := session(1, "codex", dir, "auto")
			if loop {
				s.Dispatch.Kind, s.Dispatch.Purpose, s.Dispatch.LoopWorkspace, s.Dispatch.DefaultBranch = "loop", "loop", "codebase", "main"
			}
			run(t, m, s)
			refused(t, api, out, name, "could not fetch the latest code of acme/api", "(network)")
			if _, reasons, _, _ := finishedEvents(api); strings.Contains(reasons[0], dir) || strings.Contains(reasons[0], "https://") {
				t.Errorf("reason = %q", reasons[0])
			}
			if got := gh.Git(dir, "branch", "--list", "poimo/*"); got != "" {
				t.Errorf("left branches: %s", got)
			}
		})
	}
}

// The person's checkout keeps today's behavior: offline it starts from the last fetch, in the service's own environment.
func TestAFailedFetchInThePersonsCheckoutStillStarts(t *testing.T) {
	m, api, repo, out := env(t)
	gh := githubtest.New(t)
	gitRun(t, repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	run(t, m, session(1, "codex", repo, "auto"))
	if finished, reasons, _, _ := finishedEvents(api); len(finished) != 1 || finished[0] != 0 || !exists(filepath.Join(out, "codex")) {
		t.Errorf("finished = %v %q", finished, reasons)
	}
	for _, c := range gh.Calls() {
		if strings.HasPrefix(c.Args, "-C "+repo+" ") && (c.Purpose != "" || c.Repo != "") {
			t.Errorf("ran with another identity: %+v", c)
		}
	}
}
