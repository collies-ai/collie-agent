package clones

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Cloner makes the clones of a Store.
type Cloner struct {
	Store *Store
	// Access tells why a repository could not be cloned.
	Access Checker
	// Timeout bounds a whole clone, and Stall how long git may go without saying anything: it tells its progress all the
	// time, so a silent one hangs (0: the defaults).
	Timeout, Stall time.Duration
}

const (
	defaultCloneTimeout = 2 * time.Hour
	defaultStall        = 10 * time.Minute
	// lowDisk is how little free space makes a failed clone one for lack of it.
	lowDisk = 50 << 20
)

// Error is why a repository could not be cloned or fetched, as one of the Reasons. It carries nothing git said.
type Error struct{ Reason string }

func (e *Error) Error() string { return e.Reason }

// Retry says whether trying again later may work with nobody doing anything.
func (e *Error) Retry() bool {
	return e.Reason == ReasonNetwork || e.Reason == ReasonTimeout || e.Reason == ReasonInterrupted
}

var errStalled = errors.New("git said nothing for too long")

// Clone clones repo into the store and returns its folder. Nothing half made is ever in a clone's place: it is made in a
// temporary folder, marked and moved once git finished. An error is an *Error, except when ctx ended or the gate stopped
// allowing the repository, which say nothing about it.
func (c Cloner) Clone(ctx context.Context, repo Repo) (string, error) {
	if err := repo.check(); err != nil {
		return "", err
	}
	tmp, err := c.Store.temporary()
	if err != nil {
		return "", &Error{diskReason(err, c.Store.Dir)}
	}
	defer os.RemoveAll(tmp) // after the move there is none
	dir := filepath.Join(tmp, "clone")
	err = c.clone(ctx, repo, dir, repo.httpsURL())
	if err != nil {
		reason := c.why(ctx, repo, err, tmp)
		if reason == ReasonNoGh || reason == ReasonNoGhLogin {
			// gh gives no login: the person's SSH key may do.
			if os.RemoveAll(dir) == nil {
				reason = c.sshReason(c.clone(ctx, repo, dir, repo.sshURL()), reason, tmp)
			}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if gone := repo.check(); gone != nil {
			return "", gone
		}
		if reason != "" {
			return "", &Error{reason}
		}
	}
	// A repository with no commits clones well, and no session can start in it.
	if _, err := (command{repo: repo.FullName(), dir: dir}).run(ctx, "git", "rev-parse", "--verify", "--quiet", "refs/remotes/origin/HEAD^{commit}"); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", &Error{ReasonOther}
	}
	kept, err := c.Store.keep(dir, repo)
	if err != nil {
		if errors.Is(err, errNotAllowed) {
			return "", err
		}
		return "", &Error{diskReason(err, tmp)}
	}
	return kept, nil
}

// sshReason is why the clone over SSH, tried because gh gives no login, failed; "" when it did not. What passes by itself
// and a full disk are told as they are. Anything else keeps the reason of the login, which is what the person can fix.
func (c Cloner) sshReason(err error, login, dir string) string {
	if err == nil {
		return ""
	}
	switch reason := gitReason(err); {
	case reason == ReasonNoDisk || freeSpace(dir) < lowDisk:
		return ReasonNoDisk
	case reason == ReasonTimeout || reason == ReasonInterrupted || reason == ReasonNetwork:
		return reason
	}
	return login
}

// errRewritten is a url.*.insteadOf of the person's git config that sends a repository's whole address elsewhere. Of two
// rules as long git takes the first it reads, which is never the clone's own: nothing the clone saves can win.
var errRewritten = errors.New("the git config of this machine rewrites the repository's address")

// direct checks that git, run in dir, goes to address itself for a repository that is not there yet.
func direct(ctx context.Context, repo Repo, dir, address string) error {
	out, err := command{repo: repo.FullName(), dir: dir}.run(ctx, "git", "-c", "url."+address+".insteadOf="+address, "ls-remote", "--get-url", address)
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) != address {
		return errRewritten
	}
	return nil
}

// originIs checks that the fetches and the pushes of the clone in dir go to the repository fullName and nowhere else.
func originIs(ctx context.Context, dir, fullName string) error {
	for _, args := range [][]string{{"--all"}, {"--push", "--all"}} {
		out, err := command{repo: fullName, dir: dir}.run(ctx, "git", append(append([]string{"remote", "get-url"}, args...), "origin")...)
		if err != nil {
			return err
		}
		if to := strings.TrimSpace(out); to != httpsURL(fullName) && to != sshURL(fullName) {
			return errRewritten
		}
	}
	return nil
}

// failedGit is a git command that failed, with what it said. Error leaves that out.
type failedGit struct {
	err  error
	said string
}

func (e *failedGit) Error() string { return e.err.Error() }
func (e *failedGit) Unwrap() error { return e.err }

func (c Cloner) clone(ctx context.Context, repo Repo, dir, address string) error {
	timeout, stall := c.Timeout, c.Stall
	if timeout <= 0 {
		timeout = defaultCloneTimeout
	}
	if stall <= 0 {
		stall = defaultStall
	}
	ctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watch := time.AfterFunc(stall, func() { cancel(errStalled) })
	defer watch.Stop()
	said := &tail{heard: func() { watch.Reset(stall) }}
	if err := direct(ctx, repo, filepath.Dir(dir), address); err != nil {
		return err
	}

	// The settings are saved in the clone, so the fetches and pushes of its sessions work whatever the person's global
	// config says, and that config is never changed:
	//   - gh is the only credential helper for github.com, by name (a gh wrapper first in PATH is the one sessions use),
	//     for no fixed username;
	//   - the rule for the whole address wins over any global insteadOf, except one for that same address (errRewritten);
	//   - an explicit pushurl turns off any global pushInsteadOf.
	args := []string{"clone", "--progress", "--origin", "origin"}
	if address == repo.httpsURL() {
		args = append(args, "-c", "credential.https://github.com.helper=",
			"-c", "credential.https://github.com.helper=!gh auth git-credential",
			"-c", "credential.https://github.com.username=")
	}
	args = append(args, "-c", "url."+address+".insteadOf="+address, "-c", "remote.origin.pushurl="+address, "--", address, dir)
	cmd := command{repo: repo.FullName(), dir: filepath.Dir(dir), env: []string{sshCommand, "LC_ALL=C"}, stderr: said}
	_, err := cmd.allowed(ctx, repo, "git", args...)
	if err == nil {
		return originIs(ctx, dir, repo.FullName()) // the config can have rules for some folders only
	}
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	return &failedGit{err, said.String()}
}

// why is the reason a clone failed: the disk, GitHub's own answer about the repository, or what git said.
func (c Cloner) why(ctx context.Context, repo Repo, err error, dir string) string {
	reason := gitReason(err)
	if reason == ReasonNoDisk || freeSpace(dir) < lowDisk {
		return ReasonNoDisk
	}
	if reason == ReasonTimeout || reason == ReasonInterrupted {
		return reason
	}
	if errors.Is(err, errRewritten) {
		return ReasonOther // GitHub has nothing to say about it
	}
	a, aerr := c.Access.Check(ctx, repo)
	if aerr == nil && (a.Read != Yes || a.Reason == ReasonNoGh || a.Reason == ReasonNoGhLogin) && a.Reason != ReasonOther {
		return a.Reason
	}
	return reason
}

// gitReason is the reason for a git command that failed, from how it ended and what it said (in English: LC_ALL=C).
func gitReason(err error) string {
	var failed *failedGit
	said := ""
	if errors.As(err, &failed) {
		said = failed.said
	}
	has := func(parts ...string) bool {
		for _, p := range parts {
			if strings.Contains(said, p) {
				return true
			}
		}
		return false
	}
	var exit *exec.ExitError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, errStalled):
		return ReasonTimeout
	case has("No space left on device", "Disk quota exceeded"):
		return ReasonNoDisk
	case errors.As(err, &exit) && !exit.Exited():
		return ReasonInterrupted // killed by a signal
	case has("could not read Username", "could not read Password", "Authentication failed"):
		return ReasonNoGhLogin
	case has("Repository not found", "returned error: 403", "returned error: 404", "Permission denied"):
		return ReasonNoAccess
	case has("unable to access", "Could not resolve host", "Couldn't resolve host", "Failed to connect", "Could not connect", "Couldn't connect", "Connection refused",
		"Connection reset", "Connection timed out", "Operation timed out", "Network is unreachable", "early EOF", "unexpected disconnect",
		"RPC failed", "Recv failure", "SSL_", "returned error: 5", "Connection closed by", "Broken pipe", "hung up unexpectedly"):
		return ReasonNetwork
	case has("died of signal"): // one of git's own children
		return ReasonInterrupted
	}
	return ReasonOther
}

func diskReason(err error, dir string) string {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || freeSpace(dir) < lowDisk {
		return ReasonNoDisk
	}
	return ReasonOther
}

// freeSpace is how many bytes this user can still write where dir is; a lot when that cannot be told.
func freeSpace(dir string) uint64 {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 1 << 62
	}
	return uint64(st.Bavail) * uint64(st.Bsize) //nolint:unconvert // the types differ by system
}

// tail keeps the end of what a command says, and calls heard each time it says something.
type tail struct {
	heard func()

	mu sync.Mutex
	b  []byte
}

const tailSize = 16 << 10

func (t *tail) Write(p []byte) (int, error) {
	if t.heard != nil {
		t.heard()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > tailSize {
		t.b = append([]byte(nil), t.b[len(t.b)-tailSize:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

// fetchTimeout bounds each of Fetch's commands.
const fetchTimeout = 5 * time.Minute

// fetching has a lock per clone (its folder): two sessions that start together must not fail each other's fetch.
var fetching sync.Map

// lockTries is how many times a git command that found a ref or the config locked (by an agent's own git in a worktree of
// the clone) runs, and lockWait how long it waits in between.
const (
	lockTries = 5
	lockWait  = time.Second
)

func locked(said string) bool {
	return strings.Contains(said, "cannot lock ref") || strings.Contains(said, "unable to update local ref") || strings.Contains(said, ".lock': File exists")
}

// Fetch gets the latest code of a marked clone, before a session starts in it: branch, or the default branch GitHub names
// now when it is "", which origin/HEAD then follows. It returns the branch. An error is an *Error, unless ctx ended: the
// clone may hold old code, and no session must start from it.
func Fetch(ctx context.Context, dir, branch string) (string, error) {
	fullName, ok := Marked(dir)
	if !ok {
		return "", errors.New("not a clone of poimo-agent's own")
	}
	held, _ := fetching.LoadOrStore(dir, &sync.Mutex{})
	held.(*sync.Mutex).Lock()
	defer held.(*sync.Mutex).Unlock()
	try := func(args ...string) (string, string, error) {
		gctx, cancel := context.WithTimeout(ctx, fetchTimeout)
		defer cancel()
		said := &tail{}
		out, err := command{repo: fullName, dir: dir, env: []string{sshCommand, "LC_ALL=C"}, stderr: said}.run(gctx, "git", args...)
		return out, said.String(), err
	}
	git := func(args ...string) (string, error) {
		for n := 1; ; n++ {
			out, said, err := try(args...)
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if err == nil {
				return out, nil
			}
			if n == lockTries || !locked(said) {
				return "", &Error{gitReason(&failedGit{err, said})}
			}
			select {
			case <-ctx.Done():
			case <-time.After(lockWait):
			}
		}
	}
	if err := originIs(ctx, dir, fullName); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", &Error{ReasonOther}
	}
	head := branch == ""
	if head {
		out, err := git("ls-remote", "--symref", "origin", "HEAD")
		if err != nil {
			return "", err
		}
		if branch = headBranch(out); branch == "" {
			return "", &Error{ReasonOther}
		}
	}
	remote := "refs/remotes/origin/" + branch
	if _, err := git("fetch", "--quiet", "origin", "+refs/heads/"+branch+":"+remote); err != nil {
		return "", err
	}
	if head {
		if _, err := git("symbolic-ref", "refs/remotes/origin/HEAD", remote); err != nil {
			return "", err
		}
	}
	return branch, nil
}

// headBranch reads the branch from `git ls-remote --symref origin HEAD` ("ref: refs/heads/main\tHEAD").
func headBranch(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
			if branch, target, ok := strings.Cut(rest, "\t"); ok && strings.TrimSpace(target) == "HEAD" {
				return branch
			}
		}
	}
	return ""
}
