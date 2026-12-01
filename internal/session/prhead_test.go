package session

import (
	"bytes"
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// prRepo is the repo name the PR tests bind to.
const prRepo = "collies-ai/collie-agent"

// pushPR makes a PR in env's origin: a commit "pr one" then "pr two" on top of main, published only as
// refs/pull/<n>/head (as GitHub does, fork or not), and gone from the clone. It also pushes "elsewhere", a commit that
// is not in the PR's history, as refs/heads/elsewhere. It returns the shas of "pr one", "pr two" and "elsewhere".
func pushPR(t *testing.T, repo string, n string) (one, two, elsewhere string) {
	t.Helper()
	gitRun(t, repo, "checkout", "-q", "-b", "pr")
	gitRun(t, repo, "commit", "-q", "--allow-empty", "-m", "pr one")
	one = gitRun(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, "commit", "-q", "--allow-empty", "-m", "pr two")
	two = gitRun(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, "push", "-q", "origin", "HEAD:refs/pull/"+n+"/head")
	gitRun(t, repo, "checkout", "-q", "main")
	gitRun(t, repo, "checkout", "-q", "-b", "elsewhere")
	gitRun(t, repo, "commit", "-q", "--allow-empty", "-m", "elsewhere")
	elsewhere = gitRun(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, "push", "-q", "origin", "elsewhere")
	gitRun(t, repo, "checkout", "-q", "main")
	gitRun(t, repo, "branch", "-q", "-D", "pr", "elsewhere")
	return one, two, elsewhere
}

// prReview is a review session of PR n of prRepo, bound to prRepo.
func prReview(id int64, repo string, pr *machine.PullRequest) dispatch.Session {
	s := reviewSession(id, "claude", repo)
	s.Binding.RepoFullName = prRepo
	s.Dispatch.PullRequest = pr
	return s
}

// syncBuf is a log sink the session goroutines can write while the test reads it.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func logTo(m *Manager) *syncBuf {
	b := &syncBuf{}
	m.Log = log.New(b, "", 0)
	return b
}

// leftovers lists what a session could leave in the repo: worktrees besides the main one, collie/session-* branches
// and collie-agent's fetch refs.
func leftovers(t *testing.T, repo string) string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(gitRun(t, repo, "worktree", "list", "--porcelain"), "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok && p != repo {
			out = append(out, "worktree "+p)
		}
	}
	if b := gitRun(t, repo, "branch", "--list", "collie/session-*"); b != "" {
		out = append(out, "branch "+b)
	}
	if r := gitRun(t, repo, "for-each-ref", fetchRefPrefix); r != "" {
		out = append(out, "ref "+r)
	}
	return strings.Join(out, "\n")
}

// A review with a PR starts on its session branch at the PR's head, which the clone never had, and says so in its
// prompt; when the PR moved on since collie read its head, at the newer head. Afterwards nothing is left.
func TestAReviewStartsAtThePRHead(t *testing.T) {
	for _, moved := range []bool{false, true} {
		m, api, repo, out := env(t)
		logs := logTo(m)
		one, two, _ := pushPR(t, repo, "7")
		head := two
		if moved {
			head = one // collie read the head before "pr two" was pushed
		}
		run(t, m, prReview(60, repo, &machine.PullRequest{Repo: "Collies-AI/collie-agent", Number: 7, HeadSHA: head}))
		if got := read(t, filepath.Join(out, "claude", "log")); got != "pr two\npr one\nfirst" {
			t.Errorf("moved %v: the review's history is %q, want the PR's", moved, got)
		}
		if got := read(t, filepath.Join(out, "claude", "branch")); got != "collie/session-60" {
			t.Errorf("moved %v: branch = %q", moved, got)
		}
		args := read(t, filepath.Join(out, "claude", "args"))
		if !strings.Contains(args, "already checked out at the head of pull request Collies-AI/collie-agent#7, commit "+two+", on the session branch collie/session-60") ||
			!strings.Contains(args, "Never fetch, pull or clone") {
			t.Errorf("moved %v: the prompt does not say the worktree is at the PR head:\n%s", moved, args)
		}
		if strings.Index(args, "already checked out") > strings.LastIndex(args, "<routine-fire-payload>") {
			t.Errorf("moved %v: the note comes after the payload:\n%s", moved, args)
		}
		if !strings.Contains(logs.String(), "starting at the head of Collies-AI/collie-agent#7, "+two) {
			t.Errorf("moved %v: log:\n%s", moved, logs)
		}
		if _, finished := api.snapshot(); len(finished) != 1 || finished[0] != 0 {
			t.Errorf("moved %v: finished = %v", moved, finished)
		}
		if l := leftovers(t, repo); l != "" {
			t.Errorf("moved %v: left behind:\n%s", moved, l)
		}
	}
}

// With no head_sha the fetched head is taken as it is; a binding that does not name its repo goes by origin's URL.
func TestAReviewWithoutHeadSHAStartsAtTheFetchedHead(t *testing.T) {
	m, _, repo, out := env(t)
	_, two, _ := pushPR(t, repo, "8")
	origin := gitRun(t, repo, "remote", "get-url", "origin")
	gitRun(t, repo, "remote", "set-url", "origin", "https://github.com/"+prRepo+".git")
	gitRun(t, repo, "config", "url."+origin+".insteadOf", "https://github.com/"+prRepo+".git")
	s := prReview(61, repo, &machine.PullRequest{Repo: prRepo, Number: 8})
	s.Binding.RepoFullName = ""
	run(t, m, s)
	if got := read(t, filepath.Join(out, "claude", "log")); got != "pr two\npr one\nfirst" {
		t.Errorf("the review's history is %q, want the PR's", got)
	}
	if args := read(t, filepath.Join(out, "claude", "args")); !strings.Contains(args, "commit "+two) {
		t.Errorf("the prompt does not name the head:\n%s", args)
	}
	if l := leftovers(t, repo); l != "" {
		t.Errorf("left behind:\n%s", l)
	}
}

// Whatever keeps the PR head from being used, the review starts from the default branch with today's prompt, the
// reason is logged, and nothing is left behind.
func TestAReviewFallsBackToTheDefaultBranch(t *testing.T) {
	cases := map[string]struct {
		pr  func(two, elsewhere string) *machine.PullRequest
		log string
	}{
		"no pull_request (older collie)": {func(string, string) *machine.PullRequest { return nil }, ""},
		"another repo": {func(two, _ string) *machine.PullRequest {
			return &machine.PullRequest{Repo: "someone/else", Number: 9, HeadSHA: two}
		}, "cannot start at the head of someone/else#9"},
		"failed fetch": {func(two, _ string) *machine.PullRequest {
			return &machine.PullRequest{Repo: prRepo, Number: 404, HeadSHA: two}
		}, "cannot start at the head of " + prRepo + "#404"},
		"head is not the PR's": {func(_, elsewhere string) *machine.PullRequest {
			return &machine.PullRequest{Repo: prRepo, Number: 9, HeadSHA: elsewhere}
		}, "neither the expected " + "%s"},
		"bad head_sha": {func(string, string) *machine.PullRequest {
			return &machine.PullRequest{Repo: prRepo, Number: 9, HeadSHA: "--upload-pack=x"}
		}, "is not a commit sha"},
		"bad number": {func(two, _ string) *machine.PullRequest {
			return &machine.PullRequest{Repo: prRepo, Number: 0, HeadSHA: two}
		}, "is not one"},
	}
	for name, c := range cases {
		m, api, repo, out := env(t)
		logs := logTo(m)
		_, two, elsewhere := pushPR(t, repo, "9")
		run(t, m, prReview(62, repo, c.pr(two, elsewhere)))
		if got := read(t, filepath.Join(out, "claude", "log")); got != "first" {
			t.Errorf("%s: the review's history is %q, want main's", name, got)
		}
		if got := read(t, filepath.Join(out, "claude", "branch")); got != "collie/session-62" {
			t.Errorf("%s: branch = %q", name, got)
		}
		args := read(t, filepath.Join(out, "claude", "args"))
		if strings.Contains(args, "already checked out") || !strings.Contains(args, strings.TrimSpace(PromptFor("reviewer", "", "collie work_goal #148 in collie"))) {
			t.Errorf("%s: the prompt is not today's:\n%s", name, args)
		}
		want := strings.ReplaceAll(c.log, "%s", elsewhere)
		if want != "" && !strings.Contains(logs.String(), want) {
			t.Errorf("%s: log does not say %q:\n%s", name, want, logs)
		}
		if want == "" && strings.Contains(logs.String(), "head of") {
			t.Errorf("%s: log:\n%s", name, logs)
		}
		if _, finished := api.snapshot(); len(finished) != 1 || finished[0] != 0 {
			t.Errorf("%s: finished = %v", name, finished)
		}
		if l := leftovers(t, repo); l != "" {
			t.Errorf("%s: left behind:\n%s", name, l)
		}
	}
}

// Only a review starts at a PR head: a build that somehow carries one starts from the default branch.
func TestOnlyReviewsStartAtThePRHead(t *testing.T) {
	m, _, repo, out := env(t)
	_, two, _ := pushPR(t, repo, "10")
	s := session(63, "claude", repo, "auto")
	s.Binding.RepoFullName = prRepo
	s.Dispatch.PullRequest = &machine.PullRequest{Repo: prRepo, Number: 10, HeadSHA: two}
	run(t, m, s)
	if got := read(t, filepath.Join(out, "claude", "log")); got != "first" {
		t.Errorf("a build's history is %q, want main's", got)
	}
}

// What a crash leaves of a review started at a PR head, before or after its branch was created, is swept: no
// worktree, session branch or fetch ref remains.
func TestSweepRemovesAReviewStartedAtAPRHead(t *testing.T) {
	m, _, repo, _ := env(t)
	_, two, _ := pushPR(t, repo, "11")
	ctx := context.Background()
	pr := machine.PullRequest{Repo: prRepo, Number: 11, HeadSHA: two}

	// Crashed after the fetch, before the branch: only the fetch ref.
	early := filepath.Join(m.Dir, "70")
	if _, err := prHead(ctx, repo, early, prRepo, 70, pr); err != nil {
		t.Fatal(err)
	}
	// Crashed with the worktree made, before the fetch ref was dropped.
	late := filepath.Join(m.Dir, "71")
	commit, err := prHead(ctx, repo, late, prRepo, 71, pr)
	if err != nil {
		t.Fatal(err)
	}
	if err := addWorktreeAt(ctx, repo, late, WorktreePath(repo, 71), "collie/session-71", "", commit); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, WorktreePath(repo, 71), "rev-parse", "HEAD"); got != two {
		t.Fatalf("setup: worktree at %s, want %s", got, two)
	}
	if gitRun(t, repo, "for-each-ref", fetchRefPrefix) == "" {
		t.Fatal("setup: no fetch ref")
	}
	m.Sweep(ctx)
	if l := leftovers(t, repo); l != "" {
		t.Errorf("left behind:\n%s", l)
	}
	for _, d := range []string{early, late} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s is still there", d)
		}
	}
	// The PR's objects may stay in the object store, as after any fetch, but no ref names the PR.
	if out, _ := exec.Command("git", "-C", repo, "for-each-ref", "--contains", two).Output(); strings.TrimSpace(string(out)) != "" {
		t.Errorf("a ref still holds the PR head:\n%s", out)
	}
}
