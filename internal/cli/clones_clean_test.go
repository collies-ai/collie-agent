package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/clones/githubtest"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// cleanEnv is a paired machine with real clones of its own, and a poimo that says which uses it has.
type cleanEnv struct {
	*harness
	t  *testing.T
	gh *githubtest.Server
	p  config.Profile

	mu        sync.Mutex
	down      bool
	asked     int
	raw       map[string]func(w http.ResponseWriter) // answers in place of the lists, by path
	onAsk     func(n int)                            // runs at each question for the bindings
	bindings  []machine.Binding
	codebases []machine.Codebase
}

func newCleanEnv(t *testing.T) *cleanEnv {
	t.Helper()
	t.Setenv("POIMO_AGENT_DATA_DIR", t.TempDir())
	e := &cleanEnv{harness: newHarness(t, "linux"), t: t, gh: githubtest.New(t), bindings: []machine.Binding{}, codebases: []machine.Codebase{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.down {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if raw := e.raw[r.URL.Path]; raw != nil {
			raw(w)
			return
		}
		switch r.URL.Path {
		case "/machine/v1/bindings":
			if r.URL.Query().Get("managed_clones") != "1" {
				t.Error("asked for the bindings without the managed uses")
			}
			e.asked++
			if e.onAsk != nil {
				e.onAsk(e.asked)
			}
			_ = json.NewEncoder(w).Encode(e.bindings)
		case "/machine/v1/codebases":
			_ = json.NewEncoder(w).Encode(e.codebases)
		default:
			t.Errorf("asked for %s", r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	var err error
	if e.p, err = config.Resolve(""); err != nil {
		t.Fatal(err)
	}
	if err := e.p.SaveCredentials(&config.Credentials{Server: srv.URL, MachineID: "7", MachineToken: "x"}); err != nil {
		t.Fatal(err)
	}
	return e
}

// set changes what poimo answers while its server runs.
func (e *cleanEnv) set(change func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change()
}

func (e *cleanEnv) clone(name string) string {
	e.t.Helper()
	e.gh.Commit(name, "main", "a.txt", "1")
	g := &clones.Gate{}
	g.SetSetting(&config.CloneRepos{All: true})
	g.SetCodebases([]machine.Codebase{{CodebaseID: 1, RepoFullName: name}})
	repo, reason := g.Allow(1)
	if reason != "" {
		e.t.Fatal(reason)
	}
	dir, err := clones.Cloner{Store: &clones.Store{Dir: e.p.ReposDir}, Access: clones.Checker{Transport: e.gh.Transport()}}.Clone(context.Background(), repo)
	if err != nil {
		e.t.Fatal(err)
	}
	return dir
}

func (e *cleanEnv) write(path, text string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func there(dir string) bool { _, err := os.Stat(dir); return err == nil }

// Every kind of work that is only in the clone, and everything that uses it, keeps it, with its reason in the list.
func TestCleanKeepsWhatIsUsedOrNotOnGitHub(t *testing.T) {
	managed := machine.Binding{RunnerID: 3, Project: "shop", Codebase: "api", CodebaseID: 1, RepoFullName: "Acme/API", Purpose: "code", FolderSource: machine.FolderManaged}
	for name, tc := range map[string]struct {
		do   func(e *cleanEnv, dir string)
		want string
	}{
		"a live worktree": {func(e *cleanEnv, dir string) {
			e.gh.Git(dir, "worktree", "add", "-q", "-b", "poimo/session-9", filepath.Join(dir, ".claude", "worktrees", "collie-session-9"), "origin/main")
		}, "it has a worktree, "},
		"a worktree elsewhere": {func(e *cleanEnv, dir string) {
			e.gh.Git(dir, "worktree", "add", "-q", "--detach", filepath.Join(e.t.TempDir(), "wt"), "origin/main")
		}, "it has a worktree, "},
		"a worktree whose folder is gone": {func(e *cleanEnv, dir string) {
			wt := filepath.Join(e.t.TempDir(), "wt")
			e.gh.Git(dir, "worktree", "add", "-q", "--detach", wt, "origin/main")
			_ = os.RemoveAll(wt)
		}, "whose folder is gone"},
		"a changed file": {func(e *cleanEnv, dir string) { e.write(filepath.Join(dir, "a.txt"), "changed") }, "not committed, in a.txt"},
		"a staged file": {func(e *cleanEnv, dir string) {
			e.write(filepath.Join(dir, "b.txt"), "b")
			e.gh.Git(dir, "add", "b.txt")
		}, "not committed, in b.txt"},
		"an untracked file": {func(e *cleanEnv, dir string) { e.write(filepath.Join(dir, "sub", "new.txt"), "x") }, "does not track, sub/new.txt"},
		"untracked, hidden by the config": {func(e *cleanEnv, dir string) {
			e.gh.Git(dir, "config", "status.showUntrackedFiles", "no")
			e.write(filepath.Join(dir, "new.txt"), "x")
		}, "does not track, new.txt"},
		"an ignored file": {func(e *cleanEnv, dir string) {
			e.write(filepath.Join(dir, ".git", "info", "exclude"), ".env\n")
			e.write(filepath.Join(dir, ".env"), "KEY=1")
		}, "git ignores, .env"},
		"an ignored folder with a file": {func(e *cleanEnv, dir string) {
			e.write(filepath.Join(dir, ".git", "info", "exclude"), "/build/\n")
			e.write(filepath.Join(dir, "build", "x", "notes.txt"), "x")
		}, "git ignores, build/"},
		"a change git was told not to see": {func(e *cleanEnv, dir string) {
			e.gh.Git(dir, "update-index", "--skip-worktree", "a.txt")
			e.write(filepath.Join(dir, "a.txt"), "changed")
		}, "told not to check, a.txt"},
		"an unpushed commit": {func(e *cleanEnv, dir string) { e.gh.Git(dir, "commit", "-q", "--allow-empty", "-m", "x") }, "not on GitHub (1)"},
		"an unpushed commit on another branch": {func(e *cleanEnv, dir string) {
			e.gh.Git(dir, "checkout", "-q", "-b", "other")
			e.gh.Git(dir, "commit", "-q", "--allow-empty", "-m", "x")
			e.gh.Git(dir, "checkout", "-q", "main")
		}, "not on GitHub (1)"},
		"a commit only on another remote": {func(e *cleanEnv, dir string) {
			e.gh.Git(dir, "commit", "-q", "--allow-empty", "-m", "x")
			e.gh.Git(dir, "update-ref", "refs/remotes/backup/main", "HEAD")
		}, "not on GitHub (1)"},
		"a detached commit": {func(e *cleanEnv, dir string) {
			e.gh.Git(dir, "checkout", "-q", "--detach")
			e.gh.Git(dir, "commit", "-q", "--allow-empty", "-m", "x")
		}, "not on GitHub (1)"},
		"a stash": {func(e *cleanEnv, dir string) {
			e.write(filepath.Join(dir, "a.txt"), "changed")
			e.gh.Git(dir, "stash", "push", "-q")
		}, "it has a stash"},
		"submodules": {func(e *cleanEnv, dir string) { e.write(filepath.Join(dir, ".git", "modules", "lib", "HEAD"), "x") }, "it has submodules"},
		"files under a submodule that is not initialized": {func(e *cleanEnv, dir string) {
			e.gh.Git(dir, "update-index", "--add", "--cacheinfo", "160000,"+e.gh.Git(dir, "rev-parse", "HEAD")+",lib")
			e.gh.Git(dir, "commit", "-q", "-m", "lib")
			e.gh.Git(dir, "push", "-q", "origin", "HEAD:main")
			e.write(filepath.Join(dir, "lib", "notes"), "x")
			if out := e.gh.Git(dir, "status", "--porcelain", "--ignore-submodules=none"); out != "" {
				e.t.Fatalf("git does see it: %s", out)
			}
		}, "it has submodules"},
		"a folder git cannot read": {func(e *cleanEnv, dir string) {
			if os.Geteuid() == 0 {
				e.t.Skip("root reads everything")
			}
			closed := filepath.Join(dir, "closed")
			e.write(filepath.Join(closed, "notes"), "x")
			if err := os.Chmod(closed, 0); err != nil {
				e.t.Fatal(err)
			}
			e.t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
		}, "git could not check"},
		"a git check that fails": {func(e *cleanEnv, dir string) { e.write(filepath.Join(dir, ".git", "index"), "broken") }, "git could not check"},
		"no git":                 {func(e *cleanEnv, dir string) { e.t.Setenv("PATH", noGit(e.t)) }, "git could not check"},
		"a process running in it": {func(e *cleanEnv, dir string) {
			cmd := exec.Command("sleep", "60")
			cmd.Dir = dir
			if err := cmd.Start(); err != nil {
				e.t.Fatal(err)
			}
			e.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		}, "a process is running in it (pid "},
		"a session's record": {func(e *cleanEnv, dir string) {
			e.write(filepath.Join(e.p.Dir, "sessions", "41", "session.json"), fmt.Sprintf(`{"repo":%q}`, dir))
		}, "a session uses it, 41"},
		"a record that cannot be read": {func(e *cleanEnv, dir string) {
			e.write(filepath.Join(e.p.Dir, "sessions", "41", "session.json"), "{")
		}, "could not read which sessions use it"},
		"a managed use": {func(e *cleanEnv, dir string) { e.bindings = []machine.Binding{managed} }, "a use in poimo needs it, shop/api (code)"},
		"a managed use pinned elsewhere": {func(e *cleanEnv, dir string) {
			e.bindings = []machine.Binding{managed}
			e.write(e.p.SettingsPath(), fmt.Sprintf(`{"bindings":[{"runner_id":3,"folder":%q}]}`, e.t.TempDir()))
		}, "a use in poimo needs it, shop/api (code)"},
		"a managed use of its new name": {func(e *cleanEnv, dir string) {
			b := managed
			b.RepoFullName = "acme/server"
			e.bindings = []machine.Binding{b}
			e.codebases = []machine.Codebase{{CodebaseID: 1, RepoFullName: "acme/server", FormerRepoFullNames: []string{"acme/api"}}}
		}, "a use in poimo needs it, shop/api (code)"},
		"a use pinned to its folder": {func(e *cleanEnv, dir string) {
			e.bindings = []machine.Binding{{RunnerID: 5, Project: "shop", Codebase: "web", Purpose: "code", Folder: "/src/web"}}
			e.write(e.p.SettingsPath(), fmt.Sprintf(`{"bindings":[{"runner_id":5,"folder":%q}]}`, dir))
		}, "a use in poimo needs it, shop/web (code)"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCleanEnv(t)
			dir := e.clone("acme/api")
			tc.do(e, dir)
			if code := e.run("clones", "clean", "--yes"); code != exitOK {
				t.Fatalf("clean = %d: %s", code, e.err)
			}
			out := e.out.String()
			if !there(filepath.Join(dir, ".git", "HEAD")) {
				t.Fatalf("it was removed:\n%s", out)
			}
			if !strings.Contains(out, "To keep:\n  acme/api: ") || !strings.Contains(out, tc.want) || !strings.Contains(out, "nothing to remove") {
				t.Errorf("want %q in:\n%s", tc.want, out)
			}
		})
	}
}

// noGit is a PATH with what the command needs but git.
func noGit(t *testing.T) string {
	bin := t.TempDir()
	if lsof, err := exec.LookPath("lsof"); err == nil {
		if err := os.Symlink(lsof, filepath.Join(bin, "lsof")); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

// The list comes before the question, only a yes removes, and only what the list said. A clone where a session worked and
// pushed goes too, whatever the terminal's git environment names.
func TestCleanRemovesAfterAYes(t *testing.T) {
	e := newCleanEnv(t)
	idle, used := e.clone("acme/api"), e.clone("acme/web")
	wt := filepath.Join(idle, ".claude", "worktrees", "collie-session-9")
	e.write(filepath.Join(idle, ".git", "info", "exclude"), "/.claude/worktrees/\n")
	e.gh.Git(idle, "worktree", "add", "-q", "-b", "poimo/session-9", wt, "origin/main")
	e.gh.Git(wt, "commit", "-q", "--allow-empty", "-m", "work")
	e.gh.Git(wt, "push", "-q", "origin", "HEAD")
	e.gh.Git(idle, "worktree", "remove", "--force", wt)
	e.bindings = []machine.Binding{{RunnerID: 3, Project: "shop", Codebase: "web", CodebaseID: 2, RepoFullName: "acme/web", Purpose: "code", FolderSource: machine.FolderManaged}}
	t.Setenv("GIT_DIR", filepath.Join(used, ".git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "none"))
	list := "To remove:\n  acme/api (under 1 MB): no use needs it, and all its work is on GitHub\n    " + idle +
		"\nTo keep:\n  acme/web: a use in poimo needs it, shop/web (code)\n    " + used + "\n"

	if code := e.run("clones", "clean"); code != exitUsage || e.out.String() != list || !strings.Contains(e.err.String(), "--yes") {
		t.Errorf("without a terminal = %d:\n%s%s", code, e.out, e.err)
	}
	e.app.IsTerminal = func() bool { return true }
	for _, answer := range []string{"\n", "n\n", "", "sure\n"} {
		e.app.Stdin = strings.NewReader(answer)
		if code := e.run("clones", "clean"); code != exitOK || !strings.HasPrefix(e.out.String(), list+"Remove 1 clone? This cannot be undone. [y/N] ") || !strings.HasSuffix(e.out.String(), "Nothing was deleted.\n") {
			t.Errorf("answer %q = %d:\n%s%s", answer, code, e.out, e.err)
		}
	}
	if !there(idle) || !there(used) {
		t.Fatal("removed without a yes")
	}
	e.app.Stdin = strings.NewReader("y\n")
	if code := e.run("clones", "clean"); code != exitOK || !strings.HasSuffix(e.out.String(), "Removed acme/api.\n") {
		t.Errorf("clean = %d:\n%s%s", code, e.out, e.err)
	}
	if there(idle) || !there(used) {
		t.Errorf("acme/api there: %v, acme/web there: %v", there(idle), there(used))
	}
	if left, _ := os.ReadDir(filepath.Join(e.p.ReposDir, ".tmp")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// Whatever is not certain deletes nothing.
func TestCleanDeletesNothingWhenItCannotAsk(t *testing.T) {
	e := newCleanEnv(t)
	dir := e.clone("acme/api")
	e.set(func() { e.down = true })
	if code := e.run("clones", "clean", "--yes"); code != exitError || !strings.Contains(e.err.String(), "nothing was deleted") || !there(dir) {
		t.Errorf("poimo down = %d, there %v:\n%s%s", code, there(dir), e.out, e.err)
	}
	// It answers for the list, and is gone for the second look.
	e.set(func() {
		e.down, e.asked = false, 0
		e.onAsk = func(n int) {
			if n >= 2 { // the client asks again when a connection breaks
				panic(http.ErrAbortHandler)
			}
		}
	})
	if code := e.run("clones", "clean", "--yes"); code != exitOK || !strings.Contains(e.out.String(), "Kept acme/api: could not find out") || !there(dir) {
		t.Errorf("poimo down later = %d, there %v:\n%s%s", code, there(dir), e.out, e.err)
	}
	if err := e.p.DeleteCredentials(); err != nil {
		t.Fatal(err)
	}
	if code := e.run("clones", "clean", "--yes"); code != exitError || !strings.Contains(e.err.String(), "not paired") || !there(dir) {
		t.Errorf("not paired = %d: %s", code, e.err)
	}
}

// An answer without a list is not the answer of a machine with no uses, neither for the list nor for the second look.
func TestCleanDoesNotTakeAMissingListForNoUses(t *testing.T) {
	for name, answer := range map[string]func(w http.ResponseWriter){
		"no content": func(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) },
		"empty":      func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) },
		"null":       func(w http.ResponseWriter) { _, _ = w.Write([]byte("null")) },
	} {
		for _, path := range []string{"/machine/v1/bindings", "/machine/v1/codebases"} {
			t.Run(name+" "+filepath.Base(path), func(t *testing.T) {
				e := newCleanEnv(t)
				dir := e.clone("acme/api")
				raw := map[string]func(http.ResponseWriter){path: answer}
				e.set(func() { e.raw = raw })
				if code := e.run("clones", "clean", "--yes"); code != exitError || !strings.Contains(e.err.String(), "nothing was deleted") || !there(dir) {
					t.Errorf("clean = %d, there %v:\n%s%s", code, there(dir), e.out, e.err)
				}
				// The first answers are good. The question is asked with the answers of the second look already in place.
				e.set(func() { e.raw = nil })
				e.app.IsTerminal = func() bool { return true }
				e.app.Stdin = readFunc(func(b []byte) (int, error) {
					e.set(func() { e.raw = raw })
					return copy(b, "y\n"), nil
				})
				if code := e.run("clones", "clean"); code != exitOK || !strings.Contains(e.out.String(), "Kept acme/api: could not find out") || !there(dir) {
					t.Errorf("second look = %d, there %v:\n%s%s", code, there(dir), e.out, e.err)
				}
			})
		}
	}
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(b []byte) (int, error) { return f(b) }

// What changes between the list and the deletion counts: a use that appears, work that appears, a session that starts.
func TestCleanLooksAgainRightBeforeDeleting(t *testing.T) {
	for name, tc := range map[string]struct {
		do   func(e *cleanEnv, dir string)
		want string
	}{
		"a use": {func(e *cleanEnv, dir string) {
			e.bindings = []machine.Binding{{Project: "shop", Codebase: "api", RepoFullName: "acme/api", Purpose: "code", FolderSource: machine.FolderManaged}}
		}, "Kept acme/api: a use in poimo needs it"},
		"work": {func(e *cleanEnv, dir string) { e.write(filepath.Join(dir, "new.txt"), "x") }, "Kept acme/api: it has a file git does not track"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCleanEnv(t)
			dir := e.clone("acme/api")
			e.onAsk = func(n int) {
				if n == 2 {
					tc.do(e, dir)
				}
			}
			if code := e.run("clones", "clean", "--yes"); code != exitOK || !strings.Contains(e.out.String(), tc.want) || !there(dir) {
				t.Errorf("clean = %d, there %v:\n%s%s", code, there(dir), e.out, e.err)
			}
		})
	}
	t.Run("a session that is starting", func(t *testing.T) {
		e := newCleanEnv(t)
		dir := e.clone("acme/api")
		release, err := clones.Hold(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if code := e.run("clones", "clean", "--yes"); code != exitOK || !strings.Contains(e.out.String(), "Kept acme/api: a session is starting in it") || !there(dir) {
			t.Errorf("clean = %d, there %v:\n%s%s", code, there(dir), e.out, e.err)
		}
		release()
		if code := e.run("clones", "clean", "--yes"); code != exitOK || there(dir) {
			t.Errorf("after it ended = %d, there %v:\n%s%s", code, there(dir), e.out, e.err)
		}
	})
}

// Only finished clones in this profile's folder: not one without the mark, a link, one half made, nor one elsewhere.
func TestCleanTouchesOnlyItsOwnClones(t *testing.T) {
	e := newCleanEnv(t)
	marked := e.clone("acme/api")
	outside := filepath.Join(t.TempDir(), "acme", "out")
	if err := os.MkdirAll(filepath.Dir(outside), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(marked, outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, marked); err != nil {
		t.Fatal(err)
	}
	unmarked := e.clone("acme/web")
	if err := os.Remove(filepath.Join(unmarked, ".git", "poimo-agent-clone.json")); err != nil {
		t.Fatal(err)
	}
	making := filepath.Join(e.p.ReposDir, ".tmp", "abc")
	e.write(filepath.Join(making, ".git", "poimo-agent-clone.json"), `{"repo":"acme/new"}`)
	if code := e.run("clones", "clean", "--yes"); code != exitOK || !strings.Contains(e.out.String(), "has no clones of its own") {
		t.Errorf("clean = %d:\n%s%s", code, e.out, e.err)
	}
	for _, dir := range []string{outside, marked, unmarked, making} {
		if !there(dir) {
			t.Errorf("removed %s", dir)
		}
	}
}

// The lock is between processes: the agent is another one.
func TestCleanWaitsForAnotherProcess(t *testing.T) {
	e := newCleanEnv(t)
	dir := e.clone("acme/api")
	f, err := os.Open(filepath.Join(dir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	holder := exec.Command("sleep", "60")
	holder.ExtraFiles = []*os.File{f} // it has the lock now
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Process.Kill(); _ = holder.Wait() })
	f.Close()
	e.run("clones", "clean", "--yes")
	if !strings.Contains(e.out.String(), "a session is starting in it") || !there(dir) {
		t.Errorf("there %v:\n%s%s", there(dir), e.out, e.err)
	}
}
