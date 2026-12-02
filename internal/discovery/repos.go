package discovery

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// MaxDepth is how deep under a root folder the scan looks for repos.
const MaxDepth = 4

// skipDirs are never descended into: dependencies and build output hold no repos of interest and can be huge.
var skipDirs = map[string]bool{"node_modules": true, "vendor": true, "target": true, "dist": true, "build": true, "Library": true}

// Remote is a [remote "<name>"] of a repo's git config.
type Remote struct {
	Name string
	URL  string
}

// Repo is a git repo found on disk.
type Repo struct {
	// Path is the repo root with symlinks resolved: the main checkout, also when it was reached through one of its
	// worktrees, or the worktree itself when there is no main checkout to follow (a bare repo's worktree).
	Path     string
	Remotes  []Remote // as written in the repo's git config, in file order
	Worktree bool     // Path is a linked worktree, not a main checkout
	Branch   string   // the checked-out branch ("" when detached or unknown)
	// Source is where the repo was found: SourceRoot, SourceClaude, SourceCodex or SourceScan ("" when not set).
	Source string
	// LastUsed is when the person last worked in the repo (zero when unknown). Matching ranks recently used clones
	// first.
	LastUsed time.Time

	commonDir string // the git dir holding config and refs (the main .git of a worktree)
	configErr error  // why the git config could not be read (nil when it was, or when there is none)
}

// ScanRepos walks the root folders (up to MaxDepth) and returns the git repos it finds, resolved with ResolveRepo:
// a worktree is followed to its main checkout and every repo appears once, by its symlink-free root. It does not
// descend into a repo, hidden directories (collie's and Claude Code's worktrees live under .claude/worktrees) or
// dependency folders, and does not follow symlinks below a root. A repo resolved outside its root (a worktree of a
// clone kept elsewhere) is not reported.
func ScanRepos(roots []string) []Repo {
	return scanRepos(roots, SourceRoot, nil)
}

// scanRepos is ScanRepos telling c which folders it skipped (a root that is missing or blocks, a repo that blocks or
// whose git config cannot be read), as found through source.
func scanRepos(roots []string, source string, c *collector) []Repo {
	var out []Repo
	seen := map[string]bool{}
	for _, root := range roots {
		root = filepath.Clean(root)
		found, reason := probe(root, RootTimeout, func() []Repo { return walkRoot(root, source, c) })
		if reason != "" {
			c.skip(root, source, reason)
		}
		for _, r := range found {
			if !seen[r.Path] {
				seen[r.Path] = true
				out = append(out, r)
			}
		}
	}
	return out
}

// walkRoot returns the repos under one root folder (see ScanRepos). Each repo is read with probe, so one that blocks is
// skipped and the walk goes on.
func walkRoot(root, source string, c *collector) []Repo {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		c.skip(root, source, "cannot open it: "+errText(err))
		return nil
	}
	var out []Repo
	seen := map[string]bool{}
	base := strings.Count(root, string(filepath.Separator))
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				c.skip(root, source, "cannot read it: "+errText(err))
				return filepath.SkipDir
			}
			return nil // unreadable entry: skip it, keep walking
		}
		if !d.IsDir() {
			return nil
		}
		if path != root && (strings.HasPrefix(d.Name(), ".") || skipDirs[d.Name()]) {
			return filepath.SkipDir
		}
		if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
			// A worktree whose main checkout lies outside the root is left out: a binding there would be refused.
			r, ok := resolveProbed(path, source, c)
			if ok && !seen[r.Path] && within(r.Path, realRoot) {
				seen[r.Path] = true
				out = append(out, r)
			}
			return filepath.SkipDir
		}
		if strings.Count(path, string(filepath.Separator))-base >= MaxDepth {
			return filepath.SkipDir
		}
		return nil
	})
	return out
}

// resolveProbed is ResolveRepo bounded by FolderTimeout. A folder that blocks, or a repo whose git config cannot be
// read (its remotes are unknown, so it can match no codebase), is told to c and left out.
func resolveProbed(path, source string, c *collector) (Repo, bool) {
	type result struct {
		repo Repo
		ok   bool
	}
	res, reason := probe(path, FolderTimeout, func() result {
		r, ok := ResolveRepo(path)
		return result{r, ok}
	})
	if reason != "" {
		c.skip(path, source, reason)
		return Repo{}, false
	}
	if res.ok && res.repo.configErr != nil {
		c.skip(res.repo.Path, source, "cannot read its git config: "+errText(res.repo.configErr))
		return Repo{}, false
	}
	return res.repo, res.ok
}

// errText is err without the path os errors repeat (the path is already told next to the reason).
func errText(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// within tells whether path is root or under it (both symlink-free).
func within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// ResolveRepo finds the git repo a folder belongs to, without running git: it walks up from the folder to the first
// .git. A .git directory makes that folder the main checkout. A .git file ("gitdir: ...") is a linked worktree, followed
// through its commondir to the main checkout; when the common git dir is not the .git of a checkout (a bare repo),
// the worktree itself is the repo, flagged Worktree. Symlinks are resolved, so two paths to one clone give the same
// Path. ok is false when the folder is in no repo or the .git file points nowhere.
func ResolveRepo(folder string) (Repo, bool) {
	dir, err := filepath.EvalSymlinks(folder)
	if err != nil {
		return Repo{}, false
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return Repo{}, false
	}
	for {
		dotGit := filepath.Join(dir, ".git")
		if info, err := os.Stat(dotGit); err == nil {
			if info.IsDir() {
				return newRepo(dir, dotGit, dotGit, false), true
			}
			return resolveGitFile(dir, dotGit)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return Repo{}, false
		}
		dir = parent
	}
}

// resolveGitFile follows a .git file (worktree or submodule) of the checkout at dir.
func resolveGitFile(dir, dotGit string) (Repo, bool) {
	gitDir := readPointer(dotGit, "gitdir:", dir)
	if gitDir == "" {
		return Repo{}, false
	}
	if info, err := os.Stat(gitDir); err != nil || !info.IsDir() {
		return Repo{}, false
	}
	common := readPointer(filepath.Join(gitDir, "commondir"), "", gitDir)
	if common == "" {
		return newRepo(dir, gitDir, gitDir, false), true // not a worktree (a submodule): its own git dir
	}
	if filepath.Base(common) == ".git" {
		main := filepath.Dir(common)
		if info, err := os.Stat(filepath.Join(main, ".git")); err == nil && info.IsDir() {
			return newRepo(main, common, common, false), true
		}
	}
	return newRepo(dir, gitDir, common, true), true
}

// readPointer reads a one-line file holding a path (after prefix, when given), resolved against base when relative
// and with symlinks resolved. "" when the file or the path it names is missing.
func readPointer(file, prefix, base string) string {
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(b), "\n")
	line = strings.TrimSpace(line)
	if prefix != "" {
		rest, ok := strings.CutPrefix(line, prefix)
		if !ok {
			return ""
		}
		line = strings.TrimSpace(rest)
	}
	if line == "" {
		return ""
	}
	if !filepath.IsAbs(line) {
		line = filepath.Join(base, line)
	}
	p, err := filepath.EvalSymlinks(line)
	if err != nil {
		return ""
	}
	return filepath.Clean(p)
}

// newRepo reads the repo at path: remotes from the common git dir's config, the branch from headDir's HEAD.
func newRepo(path, headDir, commonDir string, worktree bool) Repo {
	remotes, err := readRemotes(filepath.Join(commonDir, "config"))
	return Repo{
		Path:      path,
		Remotes:   remotes,
		Worktree:  worktree,
		Branch:    readHeadBranch(filepath.Join(headDir, "HEAD")),
		commonDir: commonDir,
		configErr: err,
	}
}

// readHeadBranch returns the branch a HEAD file points to, or "" when detached or unreadable.
func readHeadBranch(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	ref, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "ref:")
	if !ok {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(ref), "refs/heads/")
}

// defaultBranch returns the default branch of a remote as recorded by git (refs/remotes/<remote>/HEAD), or "" when
// git has not recorded it.
func (r Repo) defaultBranch(remote string) string {
	if r.commonDir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(r.commonDir, "refs", "remotes", remote, "HEAD"))
	if err != nil {
		return ""
	}
	ref, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "ref:")
	if !ok {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(ref), "refs/remotes/"+remote+"/")
}

// onDefaultBranch tells whether the repo has the remote's default branch checked out (main or master when git has
// not recorded the remote's default).
func (r Repo) onDefaultBranch(remote string) bool {
	if r.Branch == "" {
		return false
	}
	if d := r.defaultBranch(remote); d != "" {
		return r.Branch == d
	}
	return r.Branch == "main" || r.Branch == "master"
}

var (
	sectionRe = regexp.MustCompile(`^\[\s*remote\s+"([^"]*)"\s*\]$`)
	urlRe     = regexp.MustCompile(`^url\s*=\s*(.+)$`)
)

// readRemotes reads the name and url of every [remote "..."] section of a git config file, without running git. A
// missing file has no remotes; any other error opening it is returned.
func readRemotes(path string) ([]Remote, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Remote
	name := ""
	inRemote := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			m := sectionRe.FindStringSubmatch(line)
			inRemote = m != nil
			if inRemote {
				name = m[1]
			}
			continue
		}
		if inRemote {
			if m := urlRe.FindStringSubmatch(line); m != nil {
				out = append(out, Remote{Name: name, URL: strings.Trim(strings.TrimSpace(m[1]), `"`)})
			}
		}
	}
	return out, nil
}
