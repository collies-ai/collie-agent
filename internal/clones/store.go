package clones

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// markerFile, in a clone's .git, says that poimo-agent made the clone and finished it. It is written right before the
	// clone moves to its place.
	markerFile = "poimo-agent-clone.json"
	// tmpDir is where clones are made, inside the store so the move is a rename. No GitHub owner starts with a dot.
	tmpDir = ".tmp"
)

type marker struct {
	Repo string `json:"repo"` // "owner/name", as on GitHub now
}

// Marked says whether dir is the main folder of a clone poimo-agent made for itself, and of which repository
// ("owner/name").
func Marked(dir string) (fullName string, ok bool) {
	b, err := os.ReadFile(filepath.Join(dir, ".git", markerFile))
	if err != nil {
		return "", false
	}
	var m marker
	if json.Unmarshal(b, &m) != nil {
		return "", false
	}
	if _, _, ok := splitName(m.Repo); !ok {
		return "", false
	}
	return m.Repo, true
}

// Inside says whether dir, with its symlinks resolved, is a clone poimo-agent made for itself or is below one, whichever
// profile or config directory made it. The marker counts even when it cannot be read.
func Inside(dir string) bool {
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git", markerFile)); err == nil {
			return true
		}
		up := filepath.Dir(dir)
		if up == dir {
			return false
		}
		dir = up
	}
}

// GitEnv is the environment for a git command poimo-agent runs in dir: a session's identity (Env) in one of its own
// clones, and base with no prompts anywhere else, as always.
func GitEnv(base []string, dir string) []string {
	if fullName, ok := Marked(dir); ok {
		return append(envFor(base, fullName), sshCommand)
	}
	return append(base, "GIT_TERMINAL_PROMPT=0")
}

// Store is the folder of poimo-agent's own clones: Dir/<owner>/<name>, one per repository. Only one process uses it:
// the one that holds its profile's lock.
type Store struct {
	Dir string

	mu     sync.Mutex
	clones map[string]string // lowercase "owner/name" → folder, with its symlinks resolved
}

// Load finds the finished clones and deletes what an earlier run left half made. A folder without the marker is never
// taken for a clone, and never deleted: poimo-agent leaves none.
func (s *Store) Load() error {
	found := map[string]string{}
	defer func() {
		s.mu.Lock()
		s.clones = found
		s.mu.Unlock()
	}()
	root, err := filepath.EvalSymlinks(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	leftovers := os.RemoveAll(filepath.Join(root, tmpDir))
	owners, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, o := range owners {
		if !o.IsDir() || strings.HasPrefix(o.Name(), ".") {
			continue
		}
		repos, err := os.ReadDir(filepath.Join(root, o.Name()))
		if err != nil {
			return err
		}
		for _, r := range repos {
			dir := filepath.Join(root, o.Name(), r.Name())
			if !r.IsDir() { // nor a symlink
				continue
			}
			if name, ok := Marked(dir); ok && found[strings.ToLower(name)] == "" {
				found[strings.ToLower(name)] = dir
			}
		}
	}
	if leftovers != nil {
		return fmt.Errorf("deleting an unfinished clone: %w", leftovers)
	}
	return nil
}

// Find is the folder of a repository's finished clone, "" when there is none (any more).
func (s *Store) Find(fullName string) string {
	key := strings.ToLower(fullName)
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := s.clones[key]
	if dir == "" {
		return ""
	}
	if name, ok := Marked(dir); !ok || strings.ToLower(name) != key {
		delete(s.clones, key) // someone deleted it
		return ""
	}
	return dir
}

// Folders are the folders of every finished clone.
func (s *Store) Folders() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.clones))
	for _, dir := range s.clones {
		out = append(out, dir)
	}
	return out
}

// temporary makes an empty folder for a clone in the making.
func (s *Store) temporary() (string, error) {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(s.Dir)
	if err != nil {
		return "", err
	}
	name := make([]byte, 8)
	if _, err := rand.Read(name); err != nil {
		return "", err
	}
	dir := filepath.Join(root, tmpDir, hex.EncodeToString(name))
	return dir, os.MkdirAll(dir, 0o700)
}

// keep marks the clone made in tmp as finished and moves it to its place. When something else has that place (a clone
// whose repository was renamed since, a folder of the person's) it takes the next free one.
func (s *Store) keep(tmp string, repo Repo) (string, error) {
	if err := writeMarker(tmp, repo.FullName()); err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(s.Dir)
	if err != nil {
		return "", err
	}
	owner := filepath.Join(root, strings.ToLower(repo.owner))
	if err := os.MkdirAll(owner, 0o700); err != nil {
		return "", err
	}
	if err := repo.check(); err != nil {
		return "", err
	}
	dir := filepath.Join(owner, strings.ToLower(repo.name))
	for n := 2; ; n++ {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			break
		} else if err != nil {
			return "", err
		}
		dir = filepath.Join(owner, fmt.Sprintf("%s-%d", strings.ToLower(repo.name), n))
	}
	if err := os.Rename(tmp, dir); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clones == nil {
		s.clones = map[string]string{}
	}
	s.clones[strings.ToLower(repo.FullName())] = dir
	return dir, nil
}

// writeMarker writes a clone's marker in one step.
func writeMarker(dir, fullName string) error {
	b, err := json.Marshal(marker{Repo: fullName})
	if err != nil {
		return err
	}
	path := filepath.Join(dir, ".git", markerFile)
	if err := os.WriteFile(path+".new", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// Rename makes the clone of former, a name repo had on GitHub, the clone of repo: its remote, the settings the clone
// saved for it, and the marker. The folder stays where it is, because sessions may be running in its worktrees. It
// reports whether there was one to rename.
func (s *Store) Rename(ctx context.Context, former string, repo Repo) (bool, error) {
	dir := s.Find(former)
	if dir == "" || s.Find(repo.FullName()) != "" {
		return false, nil
	}
	if err := repo.check(); err != nil {
		return false, err
	}
	if err := setAddress(ctx, dir, repo); err != nil {
		return false, err
	}
	if err := originIs(ctx, dir, repo.FullName()); err != nil {
		return false, err
	}
	if err := writeMarker(dir, repo.FullName()); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.clones, strings.ToLower(former))
	s.clones[strings.ToLower(repo.FullName())] = dir
	return true, nil
}

// setAddress points a clone's origin at repo. It changes the config the way git does, in a copy (config.lock) that then
// replaces it, so the remote and the rules that protect it always go together, also for a git running meanwhile.
func setAddress(ctx context.Context, dir string, repo Repo) error {
	config := filepath.Join(dir, ".git", "config")
	git := func(file string, args ...string) (string, error) {
		return command{repo: repo.FullName(), dir: os.TempDir()}.run(ctx, "git", append([]string{"config", "--file", file}, args...)...)
	}
	old, err := git(config, "--get", "remote.origin.url")
	if err != nil {
		return fmt.Errorf("reading the clone's origin: %w", err)
	}
	old = strings.TrimSpace(old)
	address := repo.httpsURL()
	if strings.HasPrefix(old, "git@") {
		address = repo.sshURL()
	}
	if old == address {
		return nil
	}
	if err := direct(ctx, repo, dir, address); err != nil {
		return err
	}
	b, err := os.ReadFile(config)
	if err != nil {
		return err
	}
	lock := config + ".lock"
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer os.Remove(lock) // after the rename there is none
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	_, _ = git(lock, "--remove-section", "url."+old) // fails when there is none
	for _, set := range [][2]string{{"remote.origin.url", address}, {"remote.origin.pushurl", address}, {"url." + address + ".insteadOf", address}} {
		if _, err := git(lock, set[0], set[1]); err != nil {
			return fmt.Errorf("saving the clone's new address: %w", err)
		}
	}
	return os.Rename(lock, config)
}
