package clones

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/clones/githubtest"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

func cloner(t *testing.T, gh *githubtest.Server) Cloner {
	t.Helper()
	return Cloner{Store: &Store{Dir: filepath.Join(t.TempDir(), "repos")}, Access: Checker{Transport: gh.Transport()}}
}

func mustClone(t *testing.T, c Cloner, repo Repo) string {
	t.Helper()
	dir, err := c.Clone(context.Background(), repo)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	return dir
}

// nothingServed checks that there is no clone of repo, that a new start finds none, and that it leaves nothing half made.
func nothingServed(t *testing.T, c Cloner, repo Repo) {
	t.Helper()
	if dir := c.Store.Find(repo.FullName()); dir != "" {
		t.Errorf("found %s", dir)
	}
	again := &Store{Dir: c.Store.Dir}
	if err := again.Load(); err != nil {
		t.Fatal(err)
	}
	if got := again.Folders(); len(got) != 0 {
		t.Errorf("a new start serves %v", got)
	}
	if left, _ := os.ReadDir(filepath.Join(c.Store.Dir, tmpDir)); len(left) != 0 {
		t.Errorf("a new start leaves %v", left)
	}
}

// With real git, a global config that would send it elsewhere as someone else, and no identity in the service's own
// environment: the clone works, and so do the fetch and the push of a session in a worktree of it, by its own settings.
func TestACloneWorksFromItsWorktreesWhateverTheGlobalConfig(t *testing.T) {
	gh := githubtest.New(t)
	gh.Commit("Acme/API", "trunk", "a.txt", "1")
	c := cloner(t, gh)
	repo := allowed(t, gateFor(&config.CloneRepos{All: true}, "Acme/API"))
	dir := mustClone(t, c, repo)

	if want := filepath.Join("acme", "api"); !strings.HasSuffix(dir, want) {
		t.Errorf("folder = %s, want .../%s", dir, want)
	}
	if name, ok := Marked(dir); !ok || name != "Acme/API" {
		t.Errorf("marker = %q, %v", name, ok)
	}
	for _, call := range gh.Calls() {
		if call.Purpose != "code" || call.Repo != "Acme/API" {
			t.Errorf("ran without a session's identity: %+v", call)
		}
		if strings.Contains(call.Args, githubtest.Token) {
			t.Errorf("the token is in the arguments: %+v", call)
		}
	}

	wt := filepath.Join(dir, ".claude", "worktrees", "collie-session-1")
	gh.Git(dir, "worktree", "add", "--quiet", "-b", "poimo/session-1", wt, "origin/trunk")
	newer := gh.Commit("Acme/API", "trunk", "b.txt", "2")
	gh.Git(wt, "fetch", "--quiet", "origin")
	if got := gh.Git(wt, "rev-parse", "origin/trunk"); got != newer {
		t.Errorf("fetched %s, want %s", got, newer)
	}
	gh.Git(wt, "push", "--quiet", "--dry-run", "origin", "HEAD:refs/heads/poimo/session-1")
	if got := gh.Git(gh.Bare("Acme/API"), "for-each-ref", "--format=%(refname)"); got != "refs/heads/trunk" {
		t.Errorf("the dry run pushed: %s", got)
	}

	_ = filepath.WalkDir(c.Store.Dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if b, _ := os.ReadFile(path); strings.Contains(string(b), githubtest.Token) {
				t.Errorf("%s has the token", path)
			}
		}
		return nil
	})

	again := &Store{Dir: c.Store.Dir}
	if err := again.Load(); err != nil || again.Find("acme/api") != dir {
		t.Errorf("a new start found %q, %v", again.Find("acme/api"), err)
	}
}

// git killed from outside halfway.
func TestAKilledCloneIsNeverServed(t *testing.T) {
	gh := githubtest.New(t)
	gh.Commit("acme/api", "main", "a.txt", "1")
	c := cloner(t, gh)
	repo := allowed(t, gateFor(&config.CloneRepos{All: true}, "acme/api"))
	gh.Hang(true)
	done := make(chan error, 1)
	go func() { _, err := c.Clone(context.Background(), repo); done <- err }()
	gh.WaitHung()
	for _, call := range gh.Calls() {
		if strings.HasPrefix(call.Args, "clone") {
			pid, _ := strconv.Atoi(call.PID)
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
		}
	}
	var failed *Error
	if err := <-done; !errors.As(err, &failed) || failed.Reason != ReasonInterrupted || !failed.Retry() {
		t.Errorf("err = %v, want an interruption to try again", err)
	}
	nothingServed(t, c, repo)
	gh.Hang(false)
	mustClone(t, c, repo)
}

// poimo-agent stopped in the middle, both ways: asked to (git is stopped with it) and killed (what it left is there).
func TestACloneCutByARestartIsNeverServed(t *testing.T) {
	gh := githubtest.New(t)
	gh.Commit("acme/api", "main", "a.txt", "1")
	c := cloner(t, gh)
	repo := allowed(t, gateFor(&config.CloneRepos{All: true}, "acme/api"))
	gh.Hang(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := c.Clone(ctx, repo); done <- err }()
	gh.WaitHung()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	for _, call := range gh.Calls() {
		pid, _ := strconv.Atoi(call.PID)
		for n := 0; strings.HasPrefix(call.Args, "clone") && syscall.Kill(-pid, 0) == nil; n++ {
			if n == 100 { // a killed process is there until the system collects it
				t.Fatal("git still runs")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	nothingServed(t, c, repo)

	// Killed after git finished and before the clone moved to its place: whole, and still not served.
	left, err := c.Store.temporary()
	if err != nil {
		t.Fatal(err)
	}
	gh.Git(left, "init", "--quiet", "clone")
	if err := writeMarker(filepath.Join(left, "clone"), "acme/api"); err != nil {
		t.Fatal(err)
	}
	// A folder without the marker in a clone's place is not poimo-agent's: not served, and not deleted either.
	theirs := filepath.Join(c.Store.Dir, "acme", "api")
	if err := os.MkdirAll(filepath.Join(theirs, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	nothingServed(t, c, repo)
	if _, err := os.Stat(theirs); err != nil {
		t.Errorf("the folder without a marker is gone: %v", err)
	}
	gh.Hang(false)
	if dir := mustClone(t, c, repo); filepath.Base(dir) != "api-2" {
		t.Errorf("cloned into %s", dir)
	}
}

// git finds the disk full while it writes the files: it leaves a repository that looks whole, and exits 128.
func TestAFullDiskIsNeverServed(t *testing.T) {
	gh := githubtest.New(t)
	gh.Commit("acme/api", "main", "a.txt", "1")
	c := cloner(t, gh)
	repo := allowed(t, gateFor(&config.CloneRepos{All: true}, "acme/api"))
	gh.InClone("for last; do :; done\nmkdir -p \"$last/.git\"\necho 'error: unable to write file a.txt' >&2\n" +
		"echo 'fatal: cannot create directory: No space left on device' >&2\necho 'warning: Clone succeeded, but checkout failed.' >&2\nexit 128\n")
	_, err := c.Clone(context.Background(), repo)
	var failed *Error
	if !errors.As(err, &failed) || failed.Reason != ReasonNoDisk || failed.Retry() {
		t.Errorf("err = %v, want no_disk, which waits for a person", err)
	}
	nothingServed(t, c, repo)
	gh.InClone("")
	mustClone(t, c, repo)
}

// The same with a disk that is really full.
func TestAReallyFullDiskIsNeverServed(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs hdiutil to make a small disk")
	}
	image, mount := filepath.Join(t.TempDir(), "small.dmg"), t.TempDir()
	hdiutil := func(args ...string) error { // it can hang when macOS's disk image service is busy
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "hdiutil", args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) } // with its helpers
		return cmd.Run()
	}
	if err := hdiutil("create", "-quiet", "-size", "12m", "-fs", "HFS+", "-volname", "poimo-test", image); err != nil {
		t.Skipf("hdiutil create: %v", err)
	}
	defer func() { _ = hdiutil("detach", "-quiet", "-force", mount) }()
	if err := hdiutil("attach", "-quiet", "-nobrowse", "-mountpoint", mount, image); err != nil {
		t.Skipf("hdiutil attach: %v", err)
	}

	gh := githubtest.New(t)
	gh.Commit("acme/api", "main", "zeros", strings.Repeat("0", 40<<20)) // tiny to download, too big to check out
	c := cloner(t, gh)
	c.Store.Dir = filepath.Join(mount, "repos")
	repo := allowed(t, gateFor(&config.CloneRepos{All: true}, "acme/api"))
	_, err := c.Clone(context.Background(), repo)
	var failed *Error
	if !errors.As(err, &failed) || failed.Reason != ReasonNoDisk {
		t.Errorf("err = %v, want no_disk", err)
	}
	nothingServed(t, c, repo)
}

// git ends by itself and leaves a helper behind: the helper is stopped too.
func TestAHelperGitLeavesBehindIsStopped(t *testing.T) {
	gh := githubtest.New(t)
	left := filepath.Join(t.TempDir(), "pid")
	gh.InClone("sleep 60 &\necho $! > '" + left + "'\nexit 128\n")
	c := cloner(t, gh)
	if _, err := c.Clone(context.Background(), allowed(t, gateFor(&config.CloneRepos{All: true}, "acme/api"))); err == nil {
		t.Fatal("cloned")
	}
	b, _ := os.ReadFile(left)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; syscall.Kill(pid, 0) == nil; n++ {
		if n == 100 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the helper still runs")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWhyACloneFailed(t *testing.T) {
	for _, tc := range []struct {
		name, repo string
		change     func(gh *githubtest.Server, c *Cloner)
		reason     string
		retry      bool
	}{
		{"it does not exist", "acme/none", func(*githubtest.Server, *Cloner) {}, ReasonNoAccess, false},
		{"no connection", "acme/api", func(gh *githubtest.Server, _ *Cloner) { gh.Down(true) }, ReasonNetwork, true},
		{"it hangs", "acme/api", func(gh *githubtest.Server, c *Cloner) { gh.Hang(true); c.Stall = 2 * time.Second }, ReasonTimeout, true},
		{"no commits", "acme/empty", func(gh *githubtest.Server, _ *Cloner) {
			if err := os.MkdirAll(gh.Bare("acme/empty"), 0o755); err != nil {
				t.Fatal(err)
			}
			gh.Git(gh.Bare("acme/empty"), "init", "--quiet", "--bare")
		}, ReasonOther, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh := githubtest.New(t)
			gh.Commit("acme/api", "main", "a.txt", "1")
			c := cloner(t, gh)
			tc.change(gh, &c)
			repo := allowed(t, gateFor(&config.CloneRepos{All: true}, tc.repo))
			_, err := c.Clone(context.Background(), repo)
			var failed *Error
			if !errors.As(err, &failed) || failed.Reason != tc.reason || failed.Retry() != tc.retry {
				t.Errorf("err = %v, want %s (retry %v)", err, tc.reason, tc.retry)
			}
			nothingServed(t, c, repo)
		})
	}
}

// A repository the owner stops allowing while it is cloned is not kept, and one that is not allowed runs nothing.
func TestACloneAsksTheGate(t *testing.T) {
	gh := githubtest.New(t)
	gh.Commit("acme/api", "main", "a.txt", "1")
	c := cloner(t, gh)
	g := gateFor(&config.CloneRepos{All: true}, "acme/api")
	repo := allowed(t, g)
	gh.Hang(true)
	done := make(chan error, 1)
	go func() { _, err := c.Clone(context.Background(), repo); done <- err }()
	gh.WaitHung()
	g.SetSetting(&config.CloneRepos{})
	for _, call := range gh.Calls() {
		if pid, _ := strconv.Atoi(call.PID); strings.HasPrefix(call.Args, "clone") {
			_ = syscall.Kill(-pid, syscall.SIGTERM)
		}
	}
	if err := <-done; !errors.Is(err, errNotAllowed) {
		t.Errorf("err = %v", err)
	}
	nothingServed(t, c, repo)
	gh.ForgetCalls()
	if _, err := c.Clone(context.Background(), repo); !errors.Is(err, errNotAllowed) || len(gh.Calls()) != 0 {
		t.Errorf("err = %v, ran %+v", err, gh.Calls())
	}
}

func TestFetchGetsTheLatestCode(t *testing.T) {
	gh := githubtest.New(t)
	gh.Commit("acme/api", "main", "a.txt", "1")
	c := cloner(t, gh)
	repo := allowed(t, gateFor(&config.CloneRepos{All: true}, "acme/api"))
	dir := mustClone(t, c, repo)
	gh.ForgetCalls()

	// The default branch changes on GitHub.
	want := gh.Commit("acme/api", "trunk", "b.txt", "2")
	gh.Git(gh.Bare("acme/api"), "symbolic-ref", "HEAD", "refs/heads/trunk")
	if branch, err := Fetch(context.Background(), dir, ""); err != nil || branch != "trunk" {
		t.Fatalf("fetch = %q, %v", branch, err)
	}
	if got := gh.Git(dir, "rev-parse", "origin/HEAD"); got != want {
		t.Errorf("origin/HEAD = %s, want %s", got, want)
	}
	if branch, err := Fetch(context.Background(), dir, "main"); err != nil || branch != "main" {
		t.Errorf("fetch main = %q, %v", branch, err)
	}
	for _, call := range gh.Calls() {
		if call.Purpose != "code" || call.Repo != "acme/api" {
			t.Errorf("ran without a session's identity: %+v", call)
		}
	}

	// Sessions that start together do not fail each other's.
	gh.Commit("acme/api", "trunk", "c.txt", "3")
	var all sync.WaitGroup
	for range 4 {
		all.Add(1)
		go func() {
			defer all.Done()
			if _, err := Fetch(context.Background(), dir, ""); err != nil {
				t.Errorf("together: %v", err)
			}
		}()
	}
	all.Wait()

	gh.Down(true)
	var failed *Error
	if _, err := Fetch(context.Background(), dir, ""); !errors.As(err, &failed) || failed.Reason != ReasonNetwork {
		t.Errorf("without a connection: %v", err)
	}
	if _, err := Fetch(context.Background(), t.TempDir(), ""); err == nil || errors.As(err, new(*Error)) {
		t.Errorf("in a folder that is no clone of poimo-agent's: %v", err)
	}
}

// After a rename on GitHub the clone follows it where it is, and the old name's rules are gone.
func TestRenameKeepsTheFolderAndItsSettingsTogether(t *testing.T) {
	gh := githubtest.New(t)
	gh.Commit("acme/api", "main", "a.txt", "1")
	c := cloner(t, gh)
	g := gateFor(&config.CloneRepos{All: true}, "acme/api")
	dir := mustClone(t, c, allowed(t, g))
	wt := filepath.Join(dir, ".claude", "worktrees", "collie-session-1")
	gh.Git(dir, "worktree", "add", "--quiet", "-b", "s1", wt, "origin/main")

	gh.Rename("acme/api", "acme/server")
	g.SetCodebases([]machine.Codebase{{CodebaseID: 1, RepoFullName: "acme/server"}})
	repo := allowed(t, g)
	if renamed, err := c.Store.Rename(context.Background(), "acme/api", repo); err != nil || !renamed {
		t.Fatalf("rename = %v, %v", renamed, err)
	}
	if c.Store.Find("acme/server") != dir || c.Store.Find("acme/api") != "" {
		t.Errorf("found %q and %q, want only %s", c.Store.Find("acme/server"), c.Store.Find("acme/api"), dir)
	}
	b, _ := os.ReadFile(filepath.Join(dir, ".git", "config"))
	if strings.Contains(string(b), "acme/api") || strings.Count(string(b), "https://github.com/acme/server.git") != 4 {
		t.Errorf("config = %s", b)
	}
	gh.Git(wt, "fetch", "--quiet", "origin")
	gh.Git(wt, "push", "--quiet", "--dry-run", "origin", "HEAD:refs/heads/s1")
	if renamed, err := c.Store.Rename(context.Background(), "acme/api", repo); err != nil || renamed {
		t.Errorf("again = %v, %v", renamed, err)
	}

	// While another git changes the config nothing is changed by halves.
	g.SetCodebases([]machine.Codebase{{CodebaseID: 1, RepoFullName: "acme/third"}})
	if err := os.WriteFile(filepath.Join(dir, ".git", "config.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Store.Rename(context.Background(), "acme/server", allowed(t, g)); err == nil {
		t.Error("renamed over another git's lock")
	}
	if after, _ := os.ReadFile(filepath.Join(dir, ".git", "config")); string(after) != string(b) || c.Store.Find("acme/server") != dir {
		t.Errorf("changed to %s", after)
	}
}

// The person's git config has a rule for the whole address, which no setting of the clone can win: nothing is cloned,
// fetched or renamed, wherever the rule applies.
func TestAnAddressThatIsRewrittenIsNotUsed(t *testing.T) {
	const url = "https://github.com/acme/"
	rule := func(name string) string {
		return "[url \"https://elsewhere.invalid/" + name + "\"]\n\tinsteadOf = " + url + name + ".git\n"
	}
	isOther := func(t *testing.T, err error) {
		t.Helper()
		var failed *Error
		if !errors.As(err, &failed) || failed.Reason != ReasonOther {
			t.Errorf("err = %v, want other", err)
		}
	}
	start := func(t *testing.T) (*githubtest.Server, Cloner, *Gate) {
		gh := githubtest.New(t)
		gh.Commit("acme/api", "main", "a.txt", "1")
		return gh, cloner(t, gh), gateFor(&config.CloneRepos{All: true}, "acme/api")
	}
	t.Run("before the clone", func(t *testing.T) {
		gh, c, g := start(t)
		gh.GlobalConfig(rule("api"))
		_, err := c.Clone(context.Background(), allowed(t, g))
		isOther(t, err)
		for _, call := range gh.Calls() {
			if strings.HasPrefix(call.Args, "clone") {
				t.Errorf("ran %+v", call)
			}
		}
		nothingServed(t, c, allowed(t, g))
	})
	t.Run("only inside the clone", func(t *testing.T) {
		gh, c, g := start(t)
		only := filepath.Join(t.TempDir(), "only")
		if err := os.WriteFile(only, []byte(rule("api")), 0o600); err != nil {
			t.Fatal(err)
		}
		gh.GlobalConfig("[includeIf \"gitdir:**/clone/.git\"]\n\tpath = " + only + "\n")
		_, err := c.Clone(context.Background(), allowed(t, g))
		if err == nil {
			t.Error("cloned")
		}
		nothingServed(t, c, allowed(t, g))
	})
	t.Run("before a session", func(t *testing.T) {
		gh, c, g := start(t)
		dir := mustClone(t, c, allowed(t, g))
		gh.GlobalConfig(rule("api"))
		gh.ForgetCalls()
		_, err := Fetch(context.Background(), dir, "")
		isOther(t, err)
		for _, call := range gh.Calls() {
			if !strings.HasPrefix(call.Args, "remote get-url") {
				t.Errorf("ran %+v", call)
			}
		}
	})
	t.Run("pushes only", func(t *testing.T) {
		gh, c, g := start(t)
		dir := mustClone(t, c, allowed(t, g))
		gh.Git(dir, "remote", "set-url", "--push", "origin", "https://elsewhere.invalid/api")
		_, err := Fetch(context.Background(), dir, "")
		isOther(t, err)
	})
	t.Run("at a rename", func(t *testing.T) {
		gh, c, g := start(t)
		dir := mustClone(t, c, allowed(t, g))
		before, _ := os.ReadFile(filepath.Join(dir, ".git", "config"))
		gh.GlobalConfig(rule("server"))
		g.SetCodebases([]machine.Codebase{{CodebaseID: 1, RepoFullName: "acme/server"}})
		if renamed, err := c.Store.Rename(context.Background(), "acme/api", allowed(t, g)); err == nil || renamed {
			t.Errorf("rename = %v, %v", renamed, err)
		}
		if after, _ := os.ReadFile(filepath.Join(dir, ".git", "config")); string(after) != string(before) || c.Store.Find("acme/server") != "" {
			t.Errorf("config = %s", after)
		}
	})
}

// gh gives no login and the clone over SSH fails: what passes by itself is tried again, and otherwise the person hears
// about the login. A second try clones.
func TestAFailedCloneOverSSHSaysWhy(t *testing.T) {
	for _, tc := range []struct{ name, ssh, reason string }{
		{"cut", "echo 'Connection closed by 140.82.121.4 port 22' >&2; exit 128", ReasonNetwork},
		{"killed", "kill -9 $$", ReasonInterrupted},
		{"silent", "exec sleep 60", ReasonTimeout},
		{"full disk", "echo 'fatal: write error: No space left on device' >&2; exit 128", ReasonNoDisk},
		{"no key", "echo 'git@github.com: Permission denied (publickey).' >&2; exit 128", ReasonNoGhLogin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh := githubtest.New(t)
			gh.Commit("acme/api", "main", "a.txt", "1")
			c := cloner(t, gh)
			c.Stall = 2 * time.Second
			repo := allowed(t, gateFor(&config.CloneRepos{All: true}, "acme/api"))
			https := "case \"$*\" in *'-- https'*) echo 'fatal: could not read Username' >&2; exit 128;; esac\n"
			gh.InClone(https + tc.ssh + "\n")
			gh.NoLogin()
			var failed *Error
			if _, err := c.Clone(context.Background(), repo); !errors.As(err, &failed) || failed.Reason != tc.reason {
				t.Errorf("err = %v, want %s", err, tc.reason)
			}
			nothingServed(t, c, repo)
			// What git does over SSH once the connection is back.
			gh.InClone(https + "for last; do :; done\n" + gh.RealGit() + " clone --quiet --origin origin '" + gh.Bare("acme/api") + "' \"$last\" && cd \"$last\" && " +
				gh.RealGit() + " remote set-url origin " + repo.sshURL() + "\n")
			mustClone(t, c, repo)
		})
	}
}

// A clone someone deletes is not served from memory.
func TestADeletedCloneIsForgotten(t *testing.T) {
	gh := githubtest.New(t)
	gh.Commit("acme/api", "main", "a.txt", "1")
	c := cloner(t, gh)
	repo := allowed(t, gateFor(&config.CloneRepos{All: true}, "acme/api"))
	dir := mustClone(t, c, repo)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if got := c.Store.Find("acme/api"); got != "" || len(c.Store.Folders()) != 0 {
		t.Errorf("found %q", got)
	}
	mustClone(t, c, repo)
}

func TestGitEnvIsASessionsOnlyInItsOwnClones(t *testing.T) {
	theirs, own := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(own, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeMarker(own, "acme/api"); err != nil {
		t.Fatal(err)
	}
	base := []string{"HOME=/h", "GH_REPO=x/y"}
	if got := GitEnv(slices.Clone(base), theirs); !slices.Equal(got, append(slices.Clone(base), "GIT_TERMINAL_PROMPT=0")) {
		t.Errorf("the person's checkout: %q", got)
	}
	got := GitEnv(slices.Clone(base), own)
	if !slices.Contains(got, "COLLIE_PURPOSE=code") || !slices.Contains(got, "GH_REPO=acme/api") || slices.Contains(got, "GH_REPO=x/y") {
		t.Errorf("poimo-agent's clone: %q", got)
	}
}
