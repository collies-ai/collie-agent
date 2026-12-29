package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

const newRepo = "poimo-ai/poimo-agent" // prRepo's name after the rename

// renamedPR is PR 7 as poimo sends it after the rename: the new name, the former one and the head.
func renamedPR(t *testing.T, head string) *machine.PullRequest {
	t.Helper()
	var d machine.Dispatch
	body := `{"pull_request":{"repo":"` + newRepo + `","number":7,"head_sha":"` + head + `","former_repos":["` + prRepo + `"]}}`
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	return d.PullRequest
}

// G523: poimo took the repository's new name and the clone's origin still has the old one: the review starts at the
// PR's head, whatever the agent, and whether or not the machine has synced its bindings since the rename.
func TestAReviewStartsAtThePRHeadAfterARename(t *testing.T) {
	for _, binding := range []string{newRepo, prRepo} {
		for _, agent := range []string{"claude", "codex", "grok", "agy"} {
			t.Run(agent+" bound to "+strings.ReplaceAll(binding, "/", "_"), func(t *testing.T) {
				var m *Manager
				var api *fakeAPI
				var repo, out string
				switch agent {
				case "grok":
					m, api, repo, out = grokEnv(t)
				case "agy":
					m, api, repo, out, _ = agyEnv(t)
				default:
					m, api, repo, out = env(t)
					out = filepath.Join(out, agent)
				}
				t.Setenv("FAKE_REVIEW", validReview)
				logs := logTo(m)
				_, two, _ := pushPR(t, repo, "7")
				s := prReview(7, repo, renamedPR(t, two))
				s.Agent, s.Binding.Agents, s.Binding.PermissionMode = agent, map[string]string{"reviewer": agent}, "full"
				s.Binding.RepoFullName = binding
				run(t, m, s)
				if want := "starting at the head of " + newRepo + "#7, " + two; !strings.Contains(logs.String(), want) {
					_, finished := api.snapshot()
					t.Errorf("log does not say %q\nfinished %v, reasons %q\nran in %s\nlog:\n%s", want, finished, api.reasons, out, logs)
				}
				if l := leftovers(t, repo); l != "" {
					t.Errorf("left behind:\n%s", l)
				}
			})
		}
	}
}

// The remote already has the new name (changed by hand), and the binding synced before the rename still says the old one.
func TestAReviewStartsAtThePRHeadWithAStaleBinding(t *testing.T) {
	m, _, repo, _ := env(t)
	logs := logTo(m)
	_, two, _ := pushPR(t, repo, "7")
	local := gitRun(t, repo, "remote", "get-url", "origin")
	gitRun(t, repo, "remote", "set-url", "origin", local)
	githubURL(t, repo, "origin", newRepo)
	s := prReview(7, repo, renamedPR(t, two))
	s.Binding.RepoFullName = prRepo
	run(t, m, s)
	if !strings.Contains(logs.String(), "starting at the head of "+newRepo+"#7, "+two) {
		t.Errorf("log:\n%s", logs)
	}
}

// Guard (passes before the fix too): a former name may belong to another repository now, so with no head_sha to check
// the fetched commit against, a remote that only has a former name is not used.
func TestAFormerNameNeedsTheHeadSHA(t *testing.T) {
	m, _, repo, _ := env(t)
	logs := logTo(m)
	pushPR(t, repo, "7")
	s := prReview(7, repo, renamedPR(t, ""))
	s.Binding.RepoFullName = newRepo
	run(t, m, s)
	if strings.Contains(logs.String(), "starting at the head of") {
		t.Errorf("log:\n%s", logs)
	}
}

// Someone else took the old name: what a remote with it serves is not the PR's head, so the review does not start there.
func TestAFormerNameThatServesAnotherCommitIsRefused(t *testing.T) {
	m, _, repo, _ := env(t)
	logs := logTo(m)
	_, _, elsewhere := pushPR(t, repo, "7")
	s := prReview(7, repo, renamedPR(t, elsewhere))
	run(t, m, s)
	if got := logs.String(); strings.Contains(got, "starting at the head of") || !strings.Contains(got, "nor a descendant of it") {
		t.Errorf("log:\n%s", got)
	}
}

// A remote with the current name wins over origin with a former one.
func TestTheRemoteWithTheCurrentNameIsFetched(t *testing.T) {
	m, _, repo, _ := env(t)
	logs := logTo(m)
	local := gitRun(t, repo, "remote", "get-url", "origin")
	_, two, _ := pushPR(t, repo, "7")
	// origin (the former name) answers nothing now; only the remote with the current name has the PR.
	gitRun(t, repo, "config", "--unset-all", "url."+local+".insteadOf")
	gitRun(t, repo, "config", "url."+filepath.Join(t.TempDir(), "gone")+".insteadOf", "https://github.com/"+prRepo+".git")
	gitRun(t, repo, "remote", "add", "renamed", local)
	githubURL(t, repo, "renamed", newRepo)
	run(t, m, prReview(7, repo, renamedPR(t, two)))
	if !strings.Contains(logs.String(), "starting at the head of "+newRepo+"#7, "+two) {
		t.Errorf("log:\n%s", logs)
	}
}

// The machine owner's repo_setup list has the old name and the clone's origin the new one. poimo naming the old one,
// in the dispatch or in a stale binding, does not turn the setup on.
func TestAFormerNameFromPoimoDoesNotTurnTheRepoSetupOn(t *testing.T) {
	for listed, want := range map[string]bool{prRepo: false, newRepo: true} {
		t.Run(strings.ReplaceAll(listed, "/", "_"), func(t *testing.T) {
			m, _, repo, _ := env(t)
			logs := logTo(m)
			m.RepoSetup = config.RepoSetup{Repos: []string{listed}}
			ran := setupRepo(t, repo, "")
			// The name is read after insteadOf, so git reaches the test's origin over a fake ssh.
			ssh := filepath.Join(t.TempDir(), "ssh")
			if err := os.WriteFile(ssh, []byte("#!/bin/sh\nexec git upload-pack '"+gitRun(t, repo, "remote", "get-url", "origin")+"'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GIT_SSH_COMMAND", ssh)
			gitRun(t, repo, "remote", "set-url", "origin", "git@github.com:"+newRepo+".git")
			s := session(75, "codex", repo, "auto")
			s.Binding.RepoFullName = prRepo
			s.Dispatch.PullRequest = renamedPR(t, "")
			run(t, m, s)
			if exists(ran) != want {
				t.Errorf("ran = %v, want %v\nlog:\n%s", exists(ran), want, logs)
			}
		})
	}
}
