package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// worktreeMeta is the session's record, written in its directory (0600): which repo and worktree it belongs to, so a
// sweep after a crash can remove them, and what poimo-agent needs to resume the session after a restart. Branch is
// set only once git created it: cleanup deletes only a branch this session created. Worktree is empty in the metadata
// of versions that kept the worktree in the session directory (<session dir>/worktree). It never holds the session
// token: a resume gets a new one from collie (ReissueSessionToken).
type worktreeMeta struct {
	Repo     string `json:"repo"`
	Worktree string `json:"worktree,omitempty"`
	Branch   string `json:"branch,omitempty"`
	// FetchRef is the temporary ref a review session's PR head was fetched into (prHead). It lives only until the
	// session branch is created at it; cleanup deletes it too, in case a crash came in between.
	FetchRef string `json:"fetch_ref,omitempty"`
	// PRHead is the PR head commit a review session's worktree was started at (prHead). The worktree then holds code
	// nobody vetted yet, so the agent is launched without the repo's own agent configuration (Launch.PRCheckout), on a
	// resume too.
	PRHead string `json:"pr_head,omitempty"`
	// PRBase is the default branch's commit a review's worktree was prepared against (prCheckoutPreparer), so a resume
	// prepares it again against the same instructions.
	PRBase string `json:"pr_base,omitempty"`

	SessionID int64 `json:"session_id,omitempty"`
	// Dispatch is the offer as collie sent it: dispatch id, runner, kind, purpose, reference, project and codebase.
	Dispatch       *machine.Dispatch `json:"dispatch,omitempty"`
	Agent          string            `json:"agent,omitempty"`
	PermissionMode string            `json:"permission_mode,omitempty"`
	// PermissionFrom is where PermissionMode came from (bindings.Binding.PermissionFrom): a resume keeps full only when
	// this machine's config set it. Empty in the records of versions that did not save it.
	PermissionFrom string `json:"permission_from,omitempty"`
	// AgentSession is the agent's own id for the session: the Claude Code session uuid (--session-id) or the Codex
	// thread id (thread.started). Without it the session cannot be resumed.
	AgentSession string `json:"agent_session,omitempty"`
	// ReviewSchema and ReviewFile are a review session's output schema and answer, in the session dir.
	ReviewSchema string `json:"review_schema,omitempty"`
	ReviewFile   string `json:"review_file,omitempty"`
	// Usage is what the agent's output reported before it was suspended (codex): a resume adds to it.
	Usage *machine.Usage `json:"usage,omitempty"`
	// Resumes counts the times poimo-agent resumed it.
	Resumes int `json:"resumes,omitempty"`
	// RefusalResumes counts the times it went on after a run that ended on a refused step (maxRefusalResumes).
	RefusalResumes int `json:"refusal_resumes,omitempty"`
	// RefusalPending says its last run ended on a refused step and no run started since: the next one, after a restart
	// of poimo-agent too, drops the review that run left and tells the agent of the refusal.
	RefusalPending bool `json:"refusal_pending,omitempty"`
}

// resumable reports whether the record has all a resume needs. A loop session is never resumed, even one that runs
// in a worktree (a loop that targets a codebase): the loop runs again on its next trigger, so a shutdown ends it and
// its worktree is removed.
func (m worktreeMeta) resumable() bool {
	return m.SessionID != 0 && m.Dispatch != nil && m.Dispatch.Purpose != bindings.LoopPurpose && m.Agent != "" &&
		m.AgentSession != "" && m.Repo != "" && m.Worktree != "" && m.Branch != ""
}

// readMeta reads a session's record.
func readMeta(sessionDir string) (worktreeMeta, error) {
	var m worktreeMeta
	b, err := os.ReadFile(filepath.Join(sessionDir, metaFile))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("%s: %w", metaFile, err)
	}
	return m, nil
}

// updateMeta changes a session's record, keeping what it does not touch. The file is replaced in one step (0600), so
// a crash leaves the old record or the new one.
func updateMeta(sessionDir string, change func(*worktreeMeta)) error {
	m, err := readMeta(sessionDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	change(&m)
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	path := filepath.Join(sessionDir, metaFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

const metaFile = "session.json"

// worktreesDir is where session worktrees live inside the bound repo: the folder Claude Code's own --worktree uses.
// Inside the repo, a session inherits what the agent CLI already knows about the repo.
const worktreesDir = ".claude/worktrees"

// WorktreePath is where the session's worktree goes: <repo>/.claude/worktrees/collie-session-<id>.
func WorktreePath(repo string, id int64) string {
	return filepath.Join(repo, filepath.FromSlash(worktreesDir), fmt.Sprintf("collie-session-%d", id))
}

// ownedWorktree reports whether path is a place poimo-agent puts a session worktree: a collie-session-* folder in the
// repo's worktrees folder, or the old <session dir>/worktree. removeWorktree never touches anything else, whatever the
// metadata says.
func ownedWorktree(repo, sessionDir, path string) bool {
	path = filepath.Clean(path)
	if path == filepath.Join(sessionDir, "worktree") {
		return true
	}
	return filepath.Dir(path) == filepath.Join(repo, filepath.FromSlash(worktreesDir)) &&
		strings.HasPrefix(filepath.Base(path), "collie-session-")
}

// mainCheckout is the root of the main checkout of the repo folder is in: folder's own, or the one it is a linked
// worktree of. It fails for a worktree of a repo with no main checkout (a bare one).
func mainCheckout(ctx context.Context, folder string) (string, error) {
	gitDir, err := git(ctx, folder, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	common, err := git(ctx, folder, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(folder, common)
	}
	for _, dir := range []*string{&gitDir, &common} {
		if *dir, err = filepath.EvalSymlinks(*dir); err != nil {
			return "", err
		}
	}
	switch {
	case gitDir == common:
		return git(ctx, folder, "rev-parse", "--show-toplevel")
	case filepath.Base(common) == ".git":
		return filepath.Dir(common), nil
	}
	return "", fmt.Errorf("%s is a worktree of %s, which has no main checkout poimo-agent can tell", folder, common)
}

// excludeWorktrees keeps the worktrees folder out of the repo's `git status` when its .gitignore does not already: it
// adds it to the repo's local exclude file (.git/info/exclude), which is never committed. Best effort.
func excludeWorktrees(ctx context.Context, repo string) {
	if _, err := git(ctx, repo, "check-ignore", "-q", worktreesDir+"/collie-session-0"); err == nil {
		return // already ignored
	}
	path, err := git(ctx, repo, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(repo, path)
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString("\n# collie-agent session worktrees\n/" + worktreesDir + "/\n")
}

// git runs git in dir and returns its trimmed output.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = clones.GitEnv(os.Environ(), dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// defaultBase is where a session's branch starts: the remote's default branch, never the checkout the repo happens to
// be on (a feature branch would carry its commits into the session's PR). It is origin/HEAD when the repo knows it,
// else what origin says its HEAD is. The branch is fetched first, best effort: offline it starts from the last fetch.
//
// In one of poimo-agent's own clones it is the branch GitHub names now, which origin/HEAD then follows, and a fetch that
// fails is an error (freshBase).
func defaultBase(ctx context.Context, repo string) (string, error) {
	if own, ok := clones.Marked(repo); ok {
		return freshBase(ctx, repo, own, "")
	}
	branch := ""
	if ref, err := git(ctx, repo, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil {
		branch = strings.TrimPrefix(ref, "refs/remotes/origin/")
	} else {
		lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		out, lerr := git(lctx, repo, "ls-remote", "--symref", "origin", "HEAD")
		cancel()
		if lerr != nil {
			return "", fmt.Errorf("cannot tell the default branch of %s: origin/HEAD is not set and origin did not answer (%v); run `git remote set-head origin --auto` there", repo, lerr)
		}
		branch = remoteHead(out)
		if branch == "" {
			return "", fmt.Errorf("cannot tell the default branch of %s: origin/HEAD is not set and origin did not say; run `git remote set-head origin <branch>` there", repo)
		}
	}
	return fetchBase(ctx, repo, branch)
}

// namedBase is where a session's branch starts when collie names the default branch (a codebase loop's
// default_branch): origin/<branch>, fetched first, whatever origin/HEAD says locally. A clone made before the default
// branch was renamed keeps the old origin/HEAD; collie knows the current one. Empty means defaultBase.
func namedBase(ctx context.Context, repo, branch string) (string, error) {
	if branch == "" {
		return defaultBase(ctx, repo)
	}
	if strings.HasPrefix(branch, "-") || strings.Contains(branch, ":") {
		return "", fmt.Errorf("collie named %q as the default branch: not a branch name", branch)
	}
	if _, err := git(ctx, repo, "check-ref-format", "--branch", branch); err != nil {
		return "", fmt.Errorf("collie named %q as the default branch: not a branch name", branch)
	}
	if own, ok := clones.Marked(repo); ok {
		return freshBase(ctx, repo, own, branch)
	}
	return fetchBase(ctx, repo, branch)
}

// staleClone is a clone of poimo-agent's own whose latest code could not be fetched. Its text goes to poimo: it has no
// folder and nothing git said.
type staleClone struct{ repo, reason string }

func (e staleClone) Error() string {
	return fmt.Sprintf("poimo-agent could not fetch the latest code of %s from GitHub (%s), so it started no session on old code; `poimo-agent clones` on the machine says what to do", e.repo, e.reason)
}

// freshBase is fetchBase in a clone of poimo-agent's own (of the GitHub repo own): nobody else keeps it up to date, so
// without the latest code no session starts there.
func freshBase(ctx context.Context, repo, own, branch string) (string, error) {
	branch, err := clones.Fetch(ctx, repo, branch)
	if err != nil {
		var failed *clones.Error
		if errors.As(err, &failed) {
			return "", staleClone{repo: own, reason: failed.Reason}
		}
		return "", err
	}
	return "origin/" + branch, nil
}

// fetchBase fetches origin's branch, best effort (offline it starts from the last fetch), and returns origin/<branch>.
func fetchBase(ctx context.Context, repo, branch string) (string, error) {
	fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, _ = git(fctx, repo, "fetch", "--quiet", "origin", "+refs/heads/"+branch+":refs/remotes/origin/"+branch)
	if _, err := git(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch+"^{commit}"); err != nil {
		return "", fmt.Errorf("the default branch origin/%s of %s is not fetched and origin did not answer", branch, repo)
	}
	return "origin/" + branch, nil
}

// remoteHead reads the branch from `git ls-remote --symref origin HEAD` ("ref: refs/heads/main\tHEAD").
func remoteHead(out string) string {
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(line, "ref: refs/heads/")
		if !ok {
			continue
		}
		if branch, target, ok := strings.Cut(rest, "\t"); ok && strings.TrimSpace(target) == "HEAD" {
			return branch
		}
	}
	return ""
}

// addWorktree creates wt as a worktree of repo on a new branch from the default branch (base when collie names it, see
// namedBase; else defaultBase), and records it in sessionDir
// so a sweep can remove it if poimo-agent dies. A branch that already exists is an error, never reused or deleted;
// so is a taken path.
//
// The branch is created on its own first (`git branch` refuses one that exists, atomically) and recorded as the
// session's right away, so cleanup deletes it whatever happens to the checkout after: a stop, a failing hook. That
// step runs on its own short context, so a stop cannot leave a branch created but not recorded.
func addWorktree(ctx context.Context, repo, sessionDir, wt, branch, base string) error {
	return addWorktreeAt(ctx, repo, sessionDir, wt, branch, base, "")
}

// addWorktreeAt is addWorktree with the branch started at commit instead, when it is not empty (a review session's PR
// head, see prHead). Everything else, the record and so cleanup and Sweep, is the same.
func addWorktreeAt(ctx context.Context, repo, sessionDir, wt, branch, base, commit string) error {
	// `poimo-agent clones clean` does not remove the clone from here until the worktree is in it, which keeps it.
	release, err := clones.Hold(ctx, repo)
	if err != nil {
		return err
	}
	defer release()
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		return err
	}
	// The repo first, so a sweep can prune a half-made worktree. What else the record holds is kept.
	if err := updateMeta(sessionDir, func(m *worktreeMeta) { m.Repo, m.Worktree, m.Branch = repo, wt, "" }); err != nil {
		return err
	}
	if commit != "" {
		base = commit
	} else {
		var err error
		if base, err = namedBase(ctx, repo, base); err != nil {
			return err
		}
	}
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	_, err = git(bctx, repo, "branch", "--no-track", branch, base)
	cancel()
	if err != nil {
		if strings.Contains(err.Error(), "already exists") {
			return fmt.Errorf("branch %s already exists in %s: poimo-agent does not reuse or delete it", branch, repo)
		}
		return err
	}
	if err := updateMeta(sessionDir, func(m *worktreeMeta) { m.Branch = branch }); err != nil {
		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, _ = git(dctx, repo, "branch", "-D", branch)
		cancel()
		return err
	}
	excludeWorktrees(ctx, repo)
	_, err = git(ctx, repo, "worktree", "add", wt, branch)
	return err
}

// removeWorktree stops the processes still running in the session's worktree or scratch dir (stopProcessesIn), removes
// the worktree and its local branch (whatever the agent pushed stays on the remote), then the session's directory. It returns how
// many processes it stopped, keeps going on errors and returns the first one.
func removeWorktree(ctx context.Context, sessionDir string) (int, error) {
	var first error
	stopped := 0
	keep := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	// A session without a repo works in the session dir: a QA session's browser can outlive it there.
	if scratch := ScratchPath(sessionDir); isDir(scratch) {
		stopped = stopProcessesIn(ctx, scratch)
	}
	b, err := os.ReadFile(filepath.Join(sessionDir, metaFile))
	if err == nil {
		var m worktreeMeta
		if json.Unmarshal(b, &m) == nil && m.Repo != "" {
			wt := m.Worktree
			if wt == "" {
				wt = filepath.Join(sessionDir, "worktree")
			}
			if !ownedWorktree(m.Repo, sessionDir, wt) {
				keep(fmt.Errorf("%s: worktree %q is not a session worktree; left alone", metaFile, wt))
			} else if _, statErr := os.Stat(wt); statErr == nil {
				stopped = stopProcessesIn(ctx, wt)
				_, err := git(ctx, m.Repo, "worktree", "remove", "--force", wt)
				keep(err)
			}
			_, _ = git(ctx, m.Repo, "worktree", "prune")
			if m.Branch != "" {
				_, _ = git(ctx, m.Repo, "branch", "-D", m.Branch)
			}
			if strings.HasPrefix(m.FetchRef, fetchRefPrefix) {
				_, _ = git(ctx, m.Repo, "update-ref", "-d", m.FetchRef)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		keep(err)
	}
	keep(os.RemoveAll(sessionDir))
	return stopped, first
}

// Sweep removes the worktrees of sessions that are not running: what a crash or a kill left behind. A session whose
// record can resume it is never removed: Manager.Resume resumes it or reports that it could not. It returns how many
// it removed.
func Sweep(ctx context.Context, sessionsDir string, running func(name string) bool) (int, error) {
	entries, err := os.ReadDir(sessionsDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	var first error
	for _, e := range entries {
		if !e.IsDir() || (running != nil && running(e.Name())) {
			continue
		}
		if m, err := readMeta(filepath.Join(sessionsDir, e.Name())); err == nil && m.resumable() {
			continue
		}
		if _, err := removeWorktree(ctx, filepath.Join(sessionsDir, e.Name())); err != nil && first == nil {
			first = err
		}
		n++
	}
	return n, first
}

// RecordIn is a session of sessionsDir, by name, whose repo is folder or inside it, "" for none. A record that cannot be
// read is an error: it could be one.
func RecordIn(sessionsDir, folder string) (string, error) {
	entries, err := os.ReadDir(sessionsDir)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		m, err := readMeta(filepath.Join(sessionsDir, e.Name()))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return "", err
		}
		if m.Repo != "" && bindings.Inside(m.Repo, folder) {
			return e.Name(), nil
		}
	}
	return "", nil
}

// fileAt is the text of a file of repo at a commit, following links inside that commit's tree only, or "" when there is
// none (or it is not a file).
func fileAt(ctx context.Context, repo, commit, path string) string {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "cat-file", "--batch", "--follow-symlinks")
	cmd.Env = clones.GitEnv(os.Environ(), repo)
	cmd.Stdin = strings.NewReader(commit + ":" + path + "\n")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	header, body, _ := strings.Cut(string(out), "\n") // "<oid> blob <size>", or why there is no file
	if f := strings.Fields(header); len(f) != 3 || f[1] != "blob" {
		return ""
	}
	return body
}

// fetchRefPrefix is where prHead fetches a PR's head: one temporary ref per session, deleted once the session branch
// is created at it, and by cleanup.
const fetchRefPrefix = "refs/collie-agent/"

// fetchRef is session id's temporary ref for its PR head.
func fetchRef(id int64) string { return fmt.Sprintf("%ssession-%d/pr-head", fetchRefPrefix, id) }

// prHead fetches pull/<N>/head into the session's temporary ref (recorded in sessionDir first, so cleanup deletes it
// whatever happens next) and returns the commit, checked against what collie said: the PR's head_sha, or a
// descendant of it when the PR moved on since. With no head_sha the fetched head is taken as it is. It runs here, in
// poimo-agent, outside any agent sandbox: it works for a branch this machine never had, a stale one, or a fork's.
// PR numbers belong to one repo, so it fetches only from a remote whose URL is the PR's repo (prRemote), and the
// binding's repo (want, "owner/name"), when known, must be the PR's too. After a rename on GitHub either may still have
// one of the PR's former names; someone else may have taken that name since, so a remote that has one is used only
// when no remote has the current name and there is a head_sha to check the fetched commit against.
// The caller deletes the temporary ref once the session branch exists (dropFetchRef).
func prHead(ctx context.Context, repo, sessionDir, want string, id int64, pr machine.PullRequest) (string, error) {
	if pr.Number <= 0 {
		return "", fmt.Errorf("pull request number %d is not one", pr.Number)
	}
	head := strings.ToLower(pr.HeadSHA)
	if head != "" && !isSHA(head) {
		return "", fmt.Errorf("head_sha %q is not a commit sha", pr.HeadSHA)
	}
	if want != "" && !namesRepo(want, append([]string{pr.Repo}, pr.FormerRepos...)) {
		return "", fmt.Errorf("pull request of %q, but this binding is %q", pr.Repo, want)
	}
	var former []string
	if head != "" {
		former = pr.FormerRepos
	}
	remote, err := prRemote(ctx, repo, pr.Repo, former)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		return "", err
	}
	ref := fetchRef(id)
	if err := updateMeta(sessionDir, func(m *worktreeMeta) { m.Repo, m.FetchRef = repo, ref }); err != nil {
		return "", err
	}
	fctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	_, err = git(fctx, repo, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", remote,
		fmt.Sprintf("+refs/pull/%d/head:%s", pr.Number, ref))
	cancel()
	if err != nil {
		return "", err
	}
	got, err := git(ctx, repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("pull/%d/head was fetched but is not a commit", pr.Number)
	}
	if head != "" && got != head {
		if _, err := git(ctx, repo, "merge-base", "--is-ancestor", head, got); err != nil {
			return "", fmt.Errorf("pull/%d/head is %s, neither the expected %s nor a descendant of it", pr.Number, got, head)
		}
	}
	return got, nil
}

// prRemote is the remote of repo whose URL (as configured, before any url.*.insteadOf rewrite) is the GitHub repo
// name ("owner/name"): origin when it is, else another one, such as the upstream of a fork's clone. When
// none is, the same goes for the repo's former names. None is an error.
func prRemote(ctx context.Context, repo, name string, former []string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("the pull request names no repo")
	}
	out, err := git(ctx, repo, "remote")
	if err != nil {
		return "", err
	}
	remotes := []string{"origin"}
	for _, r := range strings.Fields(out) {
		if r != "origin" && !strings.HasPrefix(r, "-") {
			remotes = append(remotes, r)
		}
	}
	var seen []string
	formerRemote := ""
	for _, r := range remotes {
		url, err := git(ctx, repo, "config", "--get", "remote."+r+".url")
		if err != nil {
			continue
		}
		got := discovery.RepoFullName(url)
		if strings.EqualFold(got, name) {
			return r, nil
		}
		if formerRemote == "" && namesRepo(got, former) {
			formerRemote = r
		}
		seen = append(seen, fmt.Sprintf("%s is %q", r, got))
	}
	if formerRemote != "" {
		return formerRemote, nil
	}
	return "", fmt.Errorf("no remote of %s is %s (%s)", repo, name, strings.Join(seen, ", "))
}

// namesRepo reports whether repo ("owner/name", never empty) is one of names, as GitHub compares them.
func namesRepo(repo string, names []string) bool {
	return repo != "" && slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(strings.TrimSpace(n), repo) })
}

// dropFetchRef deletes the session's temporary PR ref and forgets it: the session branch holds the commit now.
func dropFetchRef(ctx context.Context, repo, sessionDir string) {
	m, err := readMeta(sessionDir)
	if err != nil || !strings.HasPrefix(m.FetchRef, fetchRefPrefix) {
		return
	}
	if _, err := git(ctx, repo, "update-ref", "-d", m.FetchRef); err == nil {
		_ = updateMeta(sessionDir, func(m *worktreeMeta) { m.FetchRef = "" })
	}
}

// isSHA reports whether s is a full lowercase hex commit id (sha-1 or sha-256).
func isSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
