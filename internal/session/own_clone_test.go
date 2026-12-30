package session

import (
	"context"
	"fmt"
	"os"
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

// While a session starts in its own clone, `clones clean` cannot remove it: from before the fetch until its worktree is
// ready, which then keeps it.
func TestAStartingSessionHoldsItsClone(t *testing.T) {
	m, _, _, dir, _ := ownClone(t)
	step := t.TempDir() // the checkout waits in a hook
	hook := fmt.Sprintf("#!/bin/sh\ntouch '%s/in'\nwhile [ ! -e '%s/go' ]; do sleep 0.05; done\n", step, step)
	if err := os.WriteFile(filepath.Join(dir, ".git", "hooks", "post-checkout"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	store := &clones.Store{Dir: filepath.Dir(filepath.Dir(dir))}
	clone := clones.Clone{Repo: "acme/api", Dir: dir}
	added := make(chan error, 1)
	wt := WorktreePath(dir, 5)
	go func() {
		added <- addWorktree(context.Background(), dir, filepath.Join(m.Dir, "5"), wt, "poimo/session-5", "")
	}()
	waitUntil(t, "the checkout", func() bool { return exists(filepath.Join(step, "in")) })
	asked := func() string { t.Error("asked whether to remove it while a session was starting"); return "no" }
	if kept, err := store.Remove(context.Background(), clone, asked); err != nil || kept == "" {
		t.Errorf("removed = %q, %v", kept, err)
	}
	if err := os.WriteFile(filepath.Join(step, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-added; err != nil {
		t.Fatal(err)
	}
	kept, err := store.Remove(context.Background(), clone, func() string { return clones.Unsaved(context.Background(), dir) })
	if err != nil || kept != "it has a worktree, "+wt || !exists(wt) {
		t.Errorf("with its worktree = %q, %v", kept, err)
	}
	if name, err := RecordIn(m.Dir, dir); err != nil || name != "5" {
		t.Errorf("record = %q, %v", name, err)
	}
}
