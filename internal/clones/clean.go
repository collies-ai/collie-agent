package clones

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	// checkTimeout is for each git command that looks for unsaved work. They only read the disk.
	checkTimeout = 2 * time.Minute
	// removeWait is how long Remove waits for a session that is starting in the clone.
	removeWait = 5 * time.Second
	holdPoll   = 50 * time.Millisecond
)

// Hold keeps Remove away from one of poimo-agent's own clones until release is called: a session holds it from before it
// looks at the clone until its worktree is there. Any other folder needs no hold.
func Hold(ctx context.Context, dir string) (release func(), err error) {
	if _, ok := Marked(dir); !ok {
		return func() {}, nil
	}
	return hold(ctx, dir, syscall.LOCK_SH)
}

// hold locks a clone, through its .git folder: that leaves no file behind, works between processes, and the lock ends
// with the process. The clone may have been moved away while it waited, so it looks again once it has the lock.
func hold(ctx context.Context, dir string, how int) (func(), error) {
	path := filepath.Join(dir, ".git")
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf("locking poimo-agent's clone: %w", err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(holdPoll):
		}
	}
	held, err := f.Stat()
	if err == nil {
		var now os.FileInfo
		if now, err = os.Stat(path); err == nil && !os.SameFile(held, now) {
			err = errors.New("poimo-agent's clone was replaced meanwhile")
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil // which unlocks it
}

// Clone is a finished clone in the store.
type Clone struct {
	Repo string // "owner/name", as its marker says
	Dir  string
}

// List is every finished clone in the store. It changes nothing, so another process than the one that uses the store may
// call it.
func (s *Store) List() ([]Clone, error) {
	root, err := filepath.EvalSymlinks(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return finished(root)
}

// finished finds the folders <root>/<owner>/<name> with the marker, never through a symlink.
func finished(root string) ([]Clone, error) {
	var out []Clone
	owners, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, o := range owners {
		if !o.IsDir() || strings.HasPrefix(o.Name(), ".") {
			continue
		}
		repos, err := os.ReadDir(filepath.Join(root, o.Name()))
		if err != nil {
			return out, err
		}
		for _, r := range repos {
			if !r.IsDir() { // nor a symlink
				continue
			}
			dir := filepath.Join(root, o.Name(), r.Name())
			if name, ok := Marked(dir); ok {
				out = append(out, Clone{Repo: name, Dir: dir})
			}
		}
	}
	return out, nil
}

// Remove deletes a finished clone of the store, unless keep, asked with the clone locked, gives a reason not to: then it
// returns that reason. The clone leaves its place in one step, so nobody ever finds half of it; a deletion that is cut
// short is finished when the agent starts (Load).
//
// This is the only way a finished clone is deleted, and only a person's `clones clean` calls it.
func (s *Store) Remove(ctx context.Context, c Clone, keep func() string) (kept string, err error) {
	all, err := s.List()
	if err != nil {
		return "", err
	}
	ours := false
	for _, o := range all {
		ours = ours || o == c
	}
	if !ours {
		return "it is not a clone poimo-agent made in its own folder", nil
	}
	hctx, cancel := context.WithTimeout(ctx, removeWait)
	defer cancel()
	release, err := hold(hctx, c.Dir, syscall.LOCK_EX)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return "a session is starting in it", nil
		}
		return "", err
	}
	defer release()
	if why := keep(); why != "" {
		return why, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	tmp, err := s.temporary()
	if err != nil {
		return "", err
	}
	if err := os.Rename(c.Dir, filepath.Join(tmp, "removed")); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return "", os.RemoveAll(tmp)
}

// Unsaved says what in a clone would be lost with it, "" for nothing: a worktree, a file that is not committed (ignored
// ones, such as .env, included), a stash, or a commit on no branch of origin. When it cannot tell, it says so: that is a
// reason to keep the clone too.
func Unsaved(ctx context.Context, dir string) string {
	const (
		cannotTell = "git could not check it for unsaved work"
		submodules = "it has submodules, which poimo-agent does not check for unsaved work"
	)
	git := func(args ...string) (string, bool) {
		out, err := inspect(ctx, dir, args...)
		return out, err == nil
	}

	out, ok := git("worktree", "list", "--porcelain")
	if !ok {
		return cannotTell
	}
	var worktrees []string
	for _, line := range strings.Split(out, "\n") {
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			worktrees = append(worktrees, path)
		}
	}
	switch {
	case len(worktrees) == 0:
		return cannotTell
	case len(worktrees) > 1: // the first is the clone itself
		if _, err := os.Stat(worktrees[1]); errors.Is(err, os.ErrNotExist) {
			return fmt.Sprintf("it has a worktree whose folder is gone, %s (if you deleted it, run `git worktree prune` in the clone)", worktrees[1])
		}
		return "it has a worktree, " + worktrees[1]
	}

	if entries, err := os.ReadDir(filepath.Join(dir, ".git", "modules")); err == nil && len(entries) > 0 || err != nil && !errors.Is(err, os.ErrNotExist) {
		return submodules
	}
	// One that was never initialized is only an entry of the index, and git says nothing about the files in its folder.
	if out, ok = git("ls-files", "--stage", "-z"); !ok {
		return cannotTell
	}
	for _, entry := range strings.Split(out, "\x00") {
		if strings.HasPrefix(entry, "160000 ") {
			return submodules
		}
	}

	if out, ok = git("status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching", "--ignore-submodules=none"); !ok {
		return cannotTell
	}
	for _, entry := range strings.Split(out, "\x00") {
		if entry == "" {
			continue
		}
		if len(entry) < 4 {
			return cannotTell
		}
		switch code, file := entry[:2], entry[3:]; {
		case code == "??":
			return "it has a file git does not track, " + file
		case code == "!!" && strings.HasSuffix(file, "/") && onlyFolders(filepath.Join(dir, file)):
			// Such as the folder of the sessions' worktrees, once they are gone.
		case code == "!!":
			return "it has files git ignores, " + file
		default:
			return "it has a change that is not committed, in " + file
		}
	}
	// Files git was told to take for unchanged: status says nothing about them.
	if out, ok = git("ls-files", "-v", "-z"); !ok {
		return cannotTell
	}
	for _, line := range strings.Split(out, "\x00") {
		if line != "" && (line[0] == 'S' || line[0] >= 'a' && line[0] <= 'z') {
			return "it has a file git was told not to check, " + strings.TrimSpace(line[1:])
		}
	}

	if out, ok = git("for-each-ref", "refs/stash"); !ok {
		return cannotTell
	}
	if strings.TrimSpace(out) != "" {
		return "it has a stash"
	}
	// --all is every ref, and the commit each worktree is at.
	if out, ok = git("rev-list", "--count", "--all", "--not", "--remotes=origin"); !ok {
		return cannotTell
	}
	switch n := strings.TrimSpace(out); n {
	case "0":
		return ""
	case "":
		return cannotTell
	default:
		return fmt.Sprintf("it has commits that are not on GitHub (%s)", n)
	}
}

// onlyFolders reports whether there is nothing but folders in dir. What cannot be read could be a file.
func onlyFolders(dir string) bool {
	return filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			err = errors.New("not a folder")
		}
		return err
	}) == nil
}

// inspect runs a git command that reads the clone in dir, and no other repository: not one around it when its .git is
// broken, nor one that the environment names. A warning is an error too: git exits 0 after skipping a folder it cannot
// read.
func inspect(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	fullName, ok := Marked(dir)
	if !ok {
		return "", errors.New("not a clone of poimo-agent's own")
	}
	var base []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			base = append(base, kv)
		}
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir=" + filepath.Join(dir, ".git"), "--work-tree=" + dir, "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(envFor(base, fullName), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	cmd.WaitDelay = killGrace
	var out, said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &said
	if err := cmd.Run(); err != nil {
		return "", err
	}
	if said.Len() > 0 {
		return "", errors.New("git gave a warning")
	}
	return out.String(), nil
}
