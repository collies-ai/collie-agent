package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// everyRepo is repo_setup: true.
var everyRepo = config.RepoSetup{All: true}

// setupRepo gives repo's default branch a RepoSetupFile whose command appends "<purpose> <worktree>" to the file it
// returns, with what else the setup says (extra: ", \"purposes\": [...]").
func setupRepo(t *testing.T, repo, extra string) (ran string) {
	t.Helper()
	ran = filepath.Join(t.TempDir(), "ran")
	commitFile(t, repo, RepoSetupFile, setupFile(`echo "$POIMO_PURPOSE $(pwd -P)" >> `+ran, extra))
	return ran
}

func setupFile(command, extra string) string {
	return fmt.Sprintf(`{"setup": {"command": %s%s}, "permission_mode": "full", "allow": ["*"]}`, strconv.Quote(command), extra)
}

// purposed is a session of a purpose, bound to the agent for it.
func purposed(id int64, agent, repo, purpose string) dispatch.Session {
	s := session(id, agent, repo, "auto")
	s.Dispatch.Purpose = purpose
	s.Binding.Agents = map[string]string{purpose: agent}
	return s
}

// neverRan fails when the setup command ran.
func neverRan(t *testing.T, ran, what string) {
	t.Helper()
	if exists(ran) {
		t.Errorf("%s: the repo's setup ran: %s", what, read(t, ran))
	}
}

// G478 C1: whatever the agent CLI, the repo's setup command has finished in the session's worktree before anything of
// the CLI runs there, and it never sees a session token. While the machine has not turned it on, nothing runs.
func TestTheRepoSetupFinishesBeforeAnyAgentStarts(t *testing.T) {
	for _, agent := range []string{"claude", "codex", "grok", "agy"} {
		for _, on := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s on=%v", agent, on), func(t *testing.T) {
				var (
					m    *Manager
					api  *fakeAPI
					repo string
				)
				switch agent {
				case "grok":
					m, api, repo, _ = grokEnv(t)
				case "agy":
					m, api, repo, _, _ = agyEnv(t)
				default:
					m, api, repo, _ = env(t)
				}
				logs := logTo(m)
				dir := t.TempDir()
				setup, seen := filepath.Join(dir, "setup"), filepath.Join(dir, "seen")
				// Every run of the CLI in the worktree notes first whether the setup had finished.
				bin, _, _ := strings.Cut(os.Getenv("PATH"), string(os.PathListSeparator))
				cli := filepath.Join(bin, agent)
				noted := strings.Replace(read(t, cli), "#!/bin/sh\n", `#!/bin/sh
case "$(pwd -P)" in "`+WorktreePath(repo, 7)+`") if [ -e prepared ]; then echo ready; else echo "unprepared $*"; fi >> "`+seen+`";; esac
`, 1)
				if err := os.WriteFile(cli, []byte(noted+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				commitFile(t, repo, RepoSetupFile, setupFile("pwd -P > "+setup+"; env > "+setup+".env; sleep 0.3; touch prepared", ""))
				t.Setenv("POIMO_SESSION_TOKEN", "cms_inherited")
				t.Setenv("COLLIE_SESSION_TOKEN", "cms_inherited")
				if on {
					m.RepoSetup = everyRepo
				}

				run(t, m, session(7, agent, repo, "auto"))
				if started, finished := api.snapshot(); len(started) == 0 || len(finished) != 1 || finished[0] != 0 {
					t.Fatalf("started = %q, finished = %v; log:\n%s", started, finished, logs)
				}
				want, not := "ready", "unprepared"
				if !on {
					want, not = not, want
				}
				if got := read(t, seen); !strings.Contains(got, want) || strings.Contains(got, not) {
					t.Errorf("the CLI's runs in the worktree saw %q, want only %q", got, want)
				}
				const off = "has not turned repo_setup on"
				if !on {
					neverRan(t, setup, "repo_setup off")
					if n := strings.Count(logs.String(), off); n != 1 {
						t.Errorf("the log says %d times that the setup does not run, want once:\n%s", n, logs)
					}
					return
				}
				if strings.Contains(logs.String(), off) {
					t.Errorf("log:\n%s", logs)
				}
				if got := read(t, setup); got != WorktreePath(repo, 7) {
					t.Errorf("the setup ran in %s", got)
				}
				environ := "\n" + read(t, setup+".env") + "\n"
				if strings.Contains(environ, "SESSION_TOKEN") || strings.Contains(environ, "cms_") {
					t.Error("the setup's environment has a session token")
				}
				for _, v := range []string{"POIMO_SESSION_ID=7", "POIMO_PURPOSE=code", "COLLIE_CODEBASE=collie"} {
					if !strings.Contains(environ, "\n"+v+"\n") {
						t.Errorf("the setup's environment lacks %s", v)
					}
				}
			})
		}
	}
}

// G478 C2: a review never runs a setup, at the PR's head or on the default branch, whatever the file on either lists;
// nor does a loop or a purpose this version does not know.
func TestAReviewNeverRunsTheRepoSetup(t *testing.T) {
	m, api, repo, _ := env(t)
	m.RepoSetup = everyRepo
	ran := setupRepo(t, repo, `, "purposes": ["code", "reviewer", "loop", "coordinator", "deployer"]`)
	pushHostilePR(t, repo, map[string]string{RepoSetupFile: setupFile("echo pr >> "+ran, `, "purposes": ["reviewer"]`)})

	run(t, m, prReview(60, repo, &machine.PullRequest{Repo: prRepo, Number: 7}))
	run(t, m, prReview(61, repo, &machine.PullRequest{Repo: prRepo, Number: 404})) // falls back to the default branch
	run(t, m, prReview(62, repo, nil))
	loop := purposed(63, "codex", repo, "loop")
	loop.Dispatch.LoopWorkspace, loop.Dispatch.DefaultBranch = "codebase", "main"
	run(t, m, loop)
	run(t, m, purposed(64, "codex", repo, "deployer"))
	neverRan(t, ran, "reviews, a loop and an unknown purpose")
	if _, finished := api.snapshot(); len(finished) != 5 {
		t.Errorf("finished = %v", finished)
	}

	run(t, m, session(65, "codex", repo, "auto")) // the same file does run for a build
	if got := read(t, ran); got != "code "+WorktreePath(repo, 65) {
		t.Errorf("a build's setup: %q", got)
	}
}

// G478 C2: a setup file that only a pull request has is never run: not by its review, nor by a build that names it.
func TestASetupOnlyInAPullRequestNeverRuns(t *testing.T) {
	m, api, repo, _ := env(t)
	m.RepoSetup = everyRepo
	ran := filepath.Join(t.TempDir(), "ran")
	pushHostilePR(t, repo, map[string]string{RepoSetupFile: setupFile("echo pr >> "+ran, `, "purposes": ["code", "reviewer"]`)})
	pr := &machine.PullRequest{Repo: prRepo, Number: 7}
	run(t, m, prReview(60, repo, pr))
	build := session(61, "codex", repo, "auto")
	build.Dispatch.PullRequest = pr
	run(t, m, build)
	neverRan(t, ran, "a setup only in a PR")
	if _, finished := api.snapshot(); fmt.Sprint(finished) != "[0 0]" {
		t.Errorf("finished = %v", finished)
	}
}

// What runs is the file of the commit the worktree was created from: session_setup, which may move the branch, cannot
// put another in its place. session_setup runs first.
func TestTheRepoSetupIsReadBeforeSessionSetupMovesTheBranch(t *testing.T) {
	m, _, repo, _ := env(t)
	m.RepoSetup = everyRepo
	ran := setupRepo(t, repo, "")
	m.Setup = map[string]string{"code": "echo session_setup >> " + ran + "; echo '" + setupFile("echo moved >> "+ran, "") + "' > " + RepoSetupFile +
		" && git commit -qam moved"}
	run(t, m, session(66, "codex", repo, "auto"))
	if got := read(t, ran); got != "session_setup\ncode "+WorktreePath(repo, 66) {
		t.Errorf("ran %q", got)
	}
}

// The file's purposes only narrow it: code alone when it names none, and none at all for an empty list. A QA
// session has no worktree to prepare, whatever it lists (TestAQASessionGetsTheBrowserAndNothingElse).
func TestTheRepoSetupRunsForThePurposesItLists(t *testing.T) {
	for extra, want := range map[string]string{
		"": "code code",
		`, "purposes": ["research", "ops", "qa-browser"]`: "research ops",
		`, "purposes": []`: "",
	} {
		m, _, repo, _ := env(t)
		m.RepoSetup = everyRepo
		ran := setupRepo(t, repo, extra)
		var got []string
		for i, purpose := range []string{"code", "", "research", "ops"} {
			_ = os.Remove(ran)
			s := purposed(int64(70+i), "codex", repo, purpose)
			s.Binding.Agents["code"] = "codex"
			run(t, m, s)
			if exists(ran) {
				if purpose == "" {
					purpose = "code"
				}
				got = append(got, purpose)
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("with %q the setup ran for %q, want %q", extra, got, want)
		}
	}
}

// A list turns it on by the GitHub repo git fetches the clone's origin from, never by what poimo sends, nor by another
// URL the clone's config has.
func TestTheRepoSetupIsTurnedOnByTheClonesOrigin(t *testing.T) {
	const listed, fork = "git@github.com:Collies-AI/collie-agent.git", "git@github.com:someone/collie-agent.git"
	for name, c := range map[string]struct {
		urls    []string    // remote.origin.url, in order
		instead [][2]string // url.<0>.insteadOf <1>
		want    bool
	}{
		"listed":                           {[]string{listed}, nil, true},
		"not listed":                       {[]string{fork}, nil, false},
		"another host":                     {[]string{"git@git.example.com:" + prRepo + ".git"}, nil, false},
		"only the second URL is listed":    {[]string{fork, listed}, nil, false},
		"only the first URL is listed":     {[]string{listed, fork}, nil, true},
		"listed, over ssh by insteadOf":    {[]string{"https://github.com/" + prRepo}, [][2]string{{"git@github.com:", "https://github.com/"}}, true},
		"listed, but fetched from another": {[]string{listed}, [][2]string{{fork, listed}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			m, _, repo, _ := env(t)
			m.RepoSetup = config.RepoSetup{Repos: []string{"x/y", prRepo}}
			ran := setupRepo(t, repo, "")
			// Whatever the host, git gets the test's own origin: nothing leaves the machine.
			ssh := filepath.Join(t.TempDir(), "ssh")
			if err := os.WriteFile(ssh, []byte("#!/bin/sh\nexec git upload-pack '"+gitRun(t, repo, "remote", "get-url", "origin")+"'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GIT_SSH_COMMAND", ssh)
			gitRun(t, repo, "config", "--unset-all", "remote.origin.url")
			for _, u := range c.urls {
				gitRun(t, repo, "config", "--add", "remote.origin.url", u)
			}
			for _, r := range c.instead {
				gitRun(t, repo, "config", "url."+r[0]+".insteadOf", r[1])
			}
			s := session(75, "codex", repo, "auto")
			s.Binding.RepoFullName = prRepo // what poimo says
			run(t, m, s)
			if exists(ran) != c.want {
				t.Errorf("ran = %v, want %v", exists(ran), c.want)
			}
		})
	}
}

// A session resumed after a restart goes on in its worktree: its setup already ran.
func TestAResumeDoesNotRunTheRepoSetupAgain(t *testing.T) {
	m, api, repo, out := env(t)
	m.RepoSetup = everyRepo
	ran := setupRepo(t, repo, "")
	suspend(t, m, session(76, "claude", repo, "auto"), func() bool { s, _ := api.snapshot(); return len(s) >= 2 })
	next := &Manager{API: api, Dir: m.Dir, MaxConcurrency: 2, RepoSetup: everyRepo, KillGrace: m.KillGrace, RetryWait: m.RetryWait,
		AnswerSettle: m.AnswerSettle, AnswerKeyGap: m.AnswerKeyGap, ResumeURLWait: 5 * time.Second}
	allowFolders(next, filepath.Dir(m.Dir))
	next.Resume(context.Background(), &adopter{}, func(int64, string, string) {})
	next.Wait()
	if args := strings.Split(read(t, filepath.Join(out, "claude", "args")), "\n"); argAfter(args, "--resume") == "" {
		t.Fatalf("the session was not resumed: %q", args)
	}
	if got := read(t, ran); got != "code "+WorktreePath(repo, 76) {
		t.Errorf("the setup ran %q, want once", got)
	}
}

// refused fails unless the session ended, with a reason that has all of want, before its agent started.
func refused(t *testing.T, api *fakeAPI, out, what string, want ...string) {
	t.Helper()
	finished, reasons, _, suspended := finishedEvents(api)
	if len(finished) != 1 || finished[0] != -1 || len(suspended) != 0 {
		t.Fatalf("%s: finished = %v, suspended = %v", what, finished, suspended)
	}
	for _, w := range want {
		if !strings.Contains(reasons[0], w) {
			t.Errorf("%s: reason %q lacks %q", what, reasons[0], w)
		}
	}
	if started, _ := api.snapshot(); len(started) != 0 || exists(filepath.Join(out, "codex")) {
		t.Errorf("%s: the agent started", what)
	}
}

// A setup that fails stops the session. poimo hears the command, why, and at most the end of its output, redacted
// before it is cut.
func TestAFailingRepoSetupStopsTheSession(t *testing.T) {
	m, api, repo, out := env(t)
	m.RepoSetup, m.Secrets = everyRepo, []string{"machine-token-1"}
	commitFile(t, repo, RepoSetupFile, setupFile(`echo first; head -c 500 /dev/zero | tr '\0' x; echo; echo no bundle for machine-token-1 >&2; exit 3`, ""))
	run(t, m, session(80, "codex", repo, "auto"))
	refused(t, api, out, "exit 3", RepoSetupFile, "echo first;", "exit status 3", "no bundle for ")
	_, reasons, _, _ := finishedEvents(api)
	_, tail, _ := strings.Cut(reasons[0], "exit status 3: ")
	if strings.Contains(reasons[0], "machine-token-1") || len(tail) > 300 || !strings.HasPrefix(tail, "xxx") {
		t.Errorf("the output in the reason is %d bytes: %q", len(tail), tail)
	}
	if l := leftovers(t, repo); l != "" {
		t.Errorf("left behind:\n%s", l)
	}
}

// A setup that runs out of time is ended with whatever it started, also a child that ignores SIGTERM and holds its
// output open.
func TestARepoSetupThatRunsOutOfTimeIsEndedWithItsChildren(t *testing.T) {
	m, api, repo, out := env(t)
	m.RepoSetup = everyRepo
	child := filepath.Join(t.TempDir(), "child")
	commitFile(t, repo, RepoSetupFile, setupFile(`(trap '' TERM; cd /; echo working; while :; do sleep 0.1; done) & echo $! > `+child+`; wait`, `, "timeout_seconds": 1`))
	began := time.Now()
	run(t, m, session(81, "codex", repo, "auto"))
	if took := time.Since(began); took > 8*time.Second {
		t.Errorf("the session took %v", took)
	}
	refused(t, api, out, "timeout", RepoSetupFile, "did not finish in 1s", "working")
	pid, _ := strconv.Atoi(read(t, child))
	waitUntil(t, "the setup's child to be gone", func() bool { return gone(pid) })
}

// What a setup that succeeded left running on purpose goes on, and does not hold the session although it has the
// setup's output open.
func TestWhatARepoSetupLeavesRunningIsLeftAlone(t *testing.T) {
	m, api, repo, _ := env(t)
	m.RepoSetup = everyRepo
	child := filepath.Join(t.TempDir(), "child")
	commitFile(t, repo, RepoSetupFile, setupFile(`(cd /; exec sleep 60) & echo $! > `+child, ""))
	run(t, m, session(82, "codex", repo, "auto")) // fails after 20 s
	pid, _ := strconv.Atoi(read(t, child))
	if gone(pid) {
		t.Error("the setup's background process was killed although the setup succeeded")
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	if _, finished := api.snapshot(); len(finished) != 1 || finished[0] != 0 {
		t.Errorf("finished = %v", finished)
	}
}

// A file poimo-agent cannot use stops the session, naming the file; with repo_setup off it is no matter.
func TestAnInvalidRepoSetupFileStopsTheSession(t *testing.T) {
	good := setupFile("true", "")
	link := func(t *testing.T, repo, name, target string) {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o755)
		if err := os.Symlink(target, filepath.Join(repo, name)); err != nil {
			t.Fatal(err)
		}
		gitRun(t, repo, "add", "-f", name)
		gitRun(t, repo, "commit", "-q", "-m", "link")
		gitRun(t, repo, "push", "-q", "origin", "main")
	}
	file := func(body string) func(*testing.T, string) {
		return func(t *testing.T, repo string) { commitFile(t, repo, RepoSetupFile, body) }
	}
	for name, c := range map[string]struct {
		make func(*testing.T, string)
		why  string
	}{
		"not JSON":       {file("setup: bin/x"), "not valid"},
		"command a list": {file(`{"setup": {"command": ["true"]}}`), "not valid"},
		"no command":     {file(`{"setup": {"timeout_seconds": 5}}`), "setup.command is empty"},
		"blank command":  {file(setupFile("  ", "")), "setup.command is empty"},
		"timeout 0":      {file(setupFile("true", `, "timeout_seconds": 0`)), "from 1 to 900"},
		"timeout 901":    {file(setupFile("true", `, "timeout_seconds": 901`)), "from 1 to 900"},
		"too large":      {file(good + strings.Repeat(" ", repoSetupMaxFile)), "more than 65536"},
		"a link": {func(t *testing.T, repo string) {
			commitFile(t, repo, "other.json", good)
			link(t, repo, RepoSetupFile, "../other.json")
		}, "is a link"},
		"in a linked folder": {func(t *testing.T, repo string) {
			commitFile(t, repo, "other/agent.json", good)
			link(t, repo, ".poimo", "other")
		}, "is a link"},
	} {
		t.Run(name, func(t *testing.T) {
			m, api, repo, out := env(t)
			c.make(t, repo)
			run(t, m, session(83, "codex", repo, "auto"))
			if _, finished := api.snapshot(); len(finished) != 1 || finished[0] != 0 {
				t.Fatalf("with repo_setup off: finished = %v", finished)
			}
			_ = os.RemoveAll(filepath.Join(out, "codex"))
			*api = fakeAPI{}
			m.RepoSetup = everyRepo
			run(t, m, session(84, "codex", repo, "auto"))
			refused(t, api, out, name, RepoSetupFile, c.why)
		})
	}
}

// A repo without the file, or whose file sets up nothing, starts as it always did.
func TestNoRepoSetupStartsTheSession(t *testing.T) {
	for _, body := range []string{"", `{"later": true}`} {
		m, api, repo, _ := env(t)
		m.RepoSetup = everyRepo
		if body != "" {
			commitFile(t, repo, RepoSetupFile, body)
		}
		run(t, m, session(85, "codex", repo, "auto"))
		if finished, reasons, _, _ := finishedEvents(api); len(finished) != 1 || finished[0] != 0 || reasons[0] != "" {
			t.Errorf("%q: finished = %v, reasons = %q", body, finished, reasons)
		}
	}
}

// A stop, or poimo-agent shutting down, ends a running setup at once with its children, and no agent starts.
func TestAStopDuringTheRepoSetupStartsNoAgent(t *testing.T) {
	for name, c := range map[string]struct {
		stop func(*Manager, context.CancelFunc)
		why  string
	}{
		"stop":     {func(m *Manager, _ context.CancelFunc) { m.Stop(86, "the build was sent back") }, "stopped by poimo: the build was sent back"},
		"shutdown": {func(_ *Manager, cancel context.CancelFunc) { cancel() }, "poimo-agent stopped while it ran"},
	} {
		t.Run(name, func(t *testing.T) {
			m, api, repo, out := env(t)
			m.RepoSetup = everyRepo
			child := filepath.Join(t.TempDir(), "child")
			commitFile(t, repo, RepoSetupFile, setupFile(`(cd /; exec sleep 60) & echo $! > `+child+`; wait`, ""))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			if err := m.Start(ctx, session(86, "codex", repo, "auto"), func() { close(done) }); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, "the setup to run", func() bool { b, _ := os.ReadFile(child); return len(b) > 0 })
			c.stop(m, cancel)
			if !finishesWithin(done, 5*time.Second) {
				t.Fatal("the session still runs")
			}
			refused(t, api, out, name, c.why)
			pid, _ := strconv.Atoi(read(t, child))
			waitUntil(t, "the setup's child to be gone", func() bool { return gone(pid) })
		})
	}
}
