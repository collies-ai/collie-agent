// Package scripts tests the release scripts as the Release workflow runs them, against a local remote.
package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	// What GitHub answers when GITHUB_TOKEN may not push a ref because of its workflow files (run 53162802814).
	workflowRefusal = "refusing to allow a GitHub App to create or update workflow `.github/workflows/ci.yml` without `workflows` permission"
	ruleRefusal     = "GH013: Repository rule violations found for this tag."
)

// releaseRepo is a remote with main, tagged and released as v0.1.0, and the clone a release run works in.
type releaseRepo struct {
	t                         *testing.T
	remote, clone, bin, state string
}

func newReleaseRepo(t *testing.T) *releaseRepo {
	t.Helper()
	dir := t.TempDir()
	r := &releaseRepo{t, filepath.Join(dir, "remote.git"), filepath.Join(dir, "clone"), filepath.Join(dir, "bin"), filepath.Join(dir, "releases")}
	for _, d := range []string{r.bin, r.state} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// gh release view <tag>: the assets of a published release. goreleaser: publishes the tag that is checked out,
	// with the commits since the previous tag as its notes, as GoReleaser does.
	r.write(filepath.Join(r.bin, "gh"), "#!/bin/sh\n[ -f \"$RELEASES/$3\" ] || exit 1\nfor a in $ASSETS; do echo \"$a\"; done\n")
	r.write(filepath.Join(r.bin, "goreleaser"), `#!/bin/sh
set -eu
tag="$(git describe --tags --exact-match)"
previous="$(git describe --tags --abbrev=0 "$tag^")"
git log --no-merges --format=%s "$previous..$tag" >"$RELEASES/$tag"
`)
	r.git(dir, "init", "--quiet", "--bare", "--initial-branch=main", r.remote)
	// Refuses the tag of a commit that has a file with its sha in refuse/, with what the file says. Before
	// that it moves main to the commit in move, when there is one: a merge that lands during the push. With a file
	// named lose-main it drops main, so the next fetch of it fails.
	r.write(filepath.Join(r.remote, "hooks", "update"), `#!/bin/sh
case "$1" in refs/tags/*) ;; *) exit 0 ;; esac
commit="$(git rev-parse "$3^{commit}")"
[ ! -f move ] || git update-ref refs/heads/main "$(cat move)"
[ ! -f lose-main ] || git update-ref -d refs/heads/main
[ -f "refuse/$commit" ] || exit 0
cat "refuse/$commit" >&2
exit 1
`)
	r.git(dir, "clone", "--quiet", r.remote, r.clone)
	r.git(r.clone, "checkout", "--quiet", "-B", "main")
	r.merge("feat: first", "ci.yml", "one")
	r.git(r.clone, "tag", "-a", "v0.1.0", "-m", "v0.1.0")
	r.git(r.clone, "push", "--quiet", "origin", "v0.1.0")
	r.write(filepath.Join(r.state, "v0.1.0"), "feat: first\n")
	return r
}

func (r *releaseRepo) write(path, content string) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		r.t.Fatal(err)
	}
}

func (r *releaseRepo) env() []string {
	return append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"PATH="+r.bin+string(os.PathListSeparator)+os.Getenv("PATH"), "RELEASES="+r.state)
}

func (r *releaseRepo) git(dir string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, r.env()
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// merge lands a pull request of one commit on main, which writes content to file (a name under .github/workflows, or
// a path), and returns the merge commit.
func (r *releaseRepo) merge(subject, file, content string) string {
	r.t.Helper()
	if !strings.Contains(file, "/") {
		file = filepath.Join(".github", "workflows", file)
	}
	if out, _ := exec.Command("git", "-C", r.clone, "rev-parse", "-q", "--verify", "main").Output(); len(out) == 0 {
		r.git(r.clone, "commit", "--quiet", "--allow-empty", "-m", "chore: root")
	}
	r.git(r.clone, "checkout", "--quiet", "-B", "pr", "main")
	r.write(filepath.Join(r.clone, file), content)
	r.git(r.clone, "add", "-A")
	r.git(r.clone, "commit", "--quiet", "-m", subject)
	r.git(r.clone, "checkout", "--quiet", "main")
	r.git(r.clone, "merge", "--quiet", "--no-ff", "-m", "Merge pull request: "+subject, "pr")
	r.git(r.clone, "push", "--quiet", "origin", "main")
	return r.git(r.clone, "rev-parse", "HEAD")
}

func (r *releaseRepo) refuse(commit, message string) {
	r.t.Helper()
	r.write(filepath.Join(r.remote, "refuse", commit), message+"\n")
}

// release runs release.sh for a push of commit to main, in a fresh clone as the workflow does.
func (r *releaseRepo) release(commit string) (string, error) {
	r.t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		r.t.Fatal(err)
	}
	script := filepath.Join(wd, "release.sh")
	source, err := os.ReadFile(script)
	if err != nil {
		r.t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(source), "\nassets=\"")
	assets, _, _ := strings.Cut(rest, "\"")
	run := filepath.Join(r.t.TempDir(), "run")
	r.git(r.clone, "clone", "--quiet", r.remote, run)
	r.git(run, "checkout", "--quiet", "-B", "main", commit)
	cmd := exec.Command(script)
	cmd.Dir, cmd.Env = run, append(r.env(), "TAG_COMMITS=true", "ASSETS="+assets)
	out, err := cmd.CombinedOutput()
	r.t.Logf("release.sh for %.7s (error: %v):\n%s", commit, err, out)
	return string(out), err
}

// want checks the remote's tags after v0.1.0 ("tag commit" each) and the notes of each one's release.
func (r *releaseRepo) want(tags map[string]string, notes map[string]string) {
	r.t.Helper()
	pushed := map[string]bool{}
	for _, line := range strings.Split(r.git(r.remote, "for-each-ref", "refs/tags", "--format=%(refname:short) %(*objectname)"), "\n") {
		tag, commit, _ := strings.Cut(line, " ")
		pushed[tag] = true
		if tag != "v0.1.0" && tags[tag] != commit {
			r.t.Errorf("tag %s is on %.7s, want it on %.7s", tag, commit, tags[tag])
		}
	}
	for tag := range tags {
		if !pushed[tag] {
			r.t.Errorf("tag %s is not on the remote", tag)
		}
		got, err := os.ReadFile(filepath.Join(r.state, tag))
		if err != nil {
			r.t.Errorf("%s has no release", tag)
		} else if string(got) != notes[tag] {
			r.t.Errorf("notes of %s: %q, want %q", tag, got, notes[tag])
		}
	}
	entries, err := os.ReadDir(r.state)
	if err != nil {
		r.t.Fatal(err)
	}
	if len(entries) != len(tags)+1 {
		r.t.Errorf("%d releases, want %d: %v", len(entries), len(tags)+1, entries)
	}
}

func TestReleaseCarriesAMergeWhoseTagGitHubRefuses(t *testing.T) {
	r := newReleaseRepo(t)
	older := r.merge("feat: older", "ci.yml", "two")
	newer := r.merge("fix: newer", "ci.yml", "three")
	r.refuse(older, workflowRefusal)
	if _, err := r.release(newer); err != nil {
		t.Errorf("the run failed: %v", err)
	}
	r.want(map[string]string{"v0.2.0": newer}, map[string]string{"v0.2.0": "fix: newer\nfeat: older\n"})
}

func TestReleaseCarriesSeveralRefusedMergesOnADocsCommit(t *testing.T) {
	r := newReleaseRepo(t)
	first := r.merge("feat: one", "ci.yml", "two")
	second := r.merge("fix: two", "ci.yml", "three")
	docs := r.merge("docs: three", "ci.yml", "four")
	r.refuse(first, workflowRefusal)
	r.refuse(second, workflowRefusal)
	if _, err := r.release(docs); err != nil {
		t.Errorf("the run failed: %v", err)
	}
	r.want(map[string]string{"v0.2.0": docs}, map[string]string{"v0.2.0": "docs: three\nfix: two\nfeat: one\n"})
}

// main moved on while the run of the older merge was working: that run has nothing to tag, and the next one does it.
func TestReleaseOfARefusedMergeLeavesItToTheNextRun(t *testing.T) {
	r := newReleaseRepo(t)
	older := r.merge("feat: older", "ci.yml", "two")
	newer := r.merge("fix: newer", "ci.yml", "three")
	r.refuse(older, workflowRefusal)
	if _, err := r.release(older); err != nil {
		t.Errorf("the older merge's run failed: %v", err)
	}
	r.want(nil, nil)
	if _, err := r.release(newer); err != nil {
		t.Errorf("the newer merge's run failed: %v", err)
	}
	r.want(map[string]string{"v0.2.0": newer}, map[string]string{"v0.2.0": "fix: newer\nfeat: older\n"})
}

// The same, when main moves after the run fetched it: what it knows of main is old by the time GitHub refuses.
func TestReleaseOfAMergeRefusedAsMainMoves(t *testing.T) {
	r := newReleaseRepo(t)
	older := r.merge("feat: older", "ci.yml", "two")
	newer := r.merge("fix: newer", "ci.yml", "three")
	r.git(r.remote, "update-ref", "refs/heads/main", older)
	r.write(filepath.Join(r.remote, "move"), newer)
	r.refuse(older, workflowRefusal)
	if _, err := r.release(older); err != nil {
		t.Errorf("the run failed: %v", err)
	}
	r.want(nil, nil)
}

func TestReleaseFailsWhenATagIsRefusedForAnotherReason(t *testing.T) {
	r := newReleaseRepo(t)
	older := r.merge("feat: older", "ci.yml", "two")
	newer := r.merge("fix: newer", "ci.yml", "three")
	r.refuse(older, ruleRefusal)
	out, err := r.release(newer)
	if err == nil || !strings.Contains(out, ruleRefusal) {
		t.Errorf("error %v, want a failure that shows %q", err, ruleRefusal)
	}
	r.want(nil, nil)
}

// No later merge can carry main's latest commit: its refusal is a failure, whatever GitHub says.
func TestReleaseFailsWhenTheTagOfMainsLatestCommitIsRefused(t *testing.T) {
	r := newReleaseRepo(t)
	latest := r.merge("feat: latest", "ci.yml", "two")
	r.refuse(latest, workflowRefusal)
	out, err := r.release(latest)
	if err == nil || !strings.Contains(out, workflowRefusal) {
		t.Errorf("error %v, want a failure that shows GitHub's message", err)
	}
	r.want(nil, nil)
}

// GitHub took v0.45.1 on a merge whose workflow files were no longer main's.
func TestReleaseTagsAnOlderMergeGitHubAccepts(t *testing.T) {
	r := newReleaseRepo(t)
	older := r.merge("feat: older", "docs/notes.md", "two")
	newer := r.merge("fix: newer", "ci.yml", "three")
	if _, err := r.release(newer); err != nil {
		t.Errorf("the run failed: %v", err)
	}
	r.want(map[string]string{"v0.2.0": older, "v0.2.1": newer},
		map[string]string{"v0.2.0": "feat: older\n", "v0.2.1": "fix: newer\n"})
}

// Whether main left the commit behind cannot be told: nothing is skipped.
func TestReleaseFailsWhenMainCannotBeFetchedAgain(t *testing.T) {
	r := newReleaseRepo(t)
	older := r.merge("feat: older", "ci.yml", "two")
	newer := r.merge("fix: newer", "ci.yml", "three")
	r.refuse(older, workflowRefusal)
	r.write(filepath.Join(r.remote, "lose-main"), "")
	out, err := r.release(newer)
	if err == nil || !strings.Contains(out, workflowRefusal) || !strings.Contains(out, "refs/heads/main") {
		t.Errorf("error %v, want a failure that shows GitHub's message and git's", err)
	}
	r.want(nil, nil)
}

// git diff exits with 1 when the files differ and with more when it could not compare them: that is no difference.
func TestReleaseFailsWhenTheWorkflowFilesCannotBeCompared(t *testing.T) {
	r := newReleaseRepo(t)
	older := r.merge("feat: older", "ci.yml", "two")
	newer := r.merge("fix: newer", "ci.yml", "three")
	r.refuse(older, workflowRefusal)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	r.write(filepath.Join(r.bin, "git"), `#!/bin/sh
case "$1" in diff*) echo "fatal: unable to read tree" >&2; exit 128 ;; esac
exec "`+git+`" "$@"
`)
	out, err := r.release(newer)
	if err == nil || !strings.Contains(out, workflowRefusal) || !strings.Contains(out, "unable to read tree") {
		t.Errorf("error %v, want a failure that shows GitHub's message and git's", err)
	}
	r.want(nil, nil)
}

// The workflow files are main's, so they are not why GitHub refused the tag.
func TestReleaseFailsWhenTheRefusedMergeHasMainsWorkflowFiles(t *testing.T) {
	r := newReleaseRepo(t)
	older := r.merge("feat: older", "docs/notes.md", "two")
	newer := r.merge("fix: newer", "docs/notes.md", "three")
	r.refuse(older, workflowRefusal)
	out, err := r.release(newer)
	if err == nil || !strings.Contains(out, workflowRefusal) {
		t.Errorf("error %v, want a failure that shows GitHub's message", err)
	}
	r.want(nil, nil)
}
