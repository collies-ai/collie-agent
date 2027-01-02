package session

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These inject the read error: permission bits do not stop root.

var errUnreadable = errors.New("made-up read error")

// unreadable makes listing any folder whose path ends in suffix fail, after the entries it has (as os.ReadDir may).
func unreadable(t *testing.T, suffix string) {
	t.Helper()
	real := agyReadDir
	t.Cleanup(func() { agyReadDir = real })
	agyReadDir = func(dir string) ([]os.DirEntry, error) {
		entries, err := real(dir)
		if err == nil && strings.HasSuffix(dir, suffix) {
			err = &fs.PathError{Op: "readdirent", Path: dir, Err: errUnreadable}
		}
		return entries, err
	}
}

// The servers listed before the error say nothing about the rest: poimo's alone is not a good answer.
func TestAgyServersListedOnlyInPartAreNotChecked(t *testing.T) {
	m, api, repo, _, _ := agyEnv(t)
	t.Setenv("FAKE_REVIEW", validReview)
	unreadable(t, filepath.Join("antigravity-cli", "mcp"))
	run(t, m, agyReview(t, repo, "full"))
	if api.reviews[0] != nil || api.finished[0] == 0 || !strings.Contains(api.reasons[0], "could not check which MCP servers Antigravity loaded") ||
		!strings.Contains(api.reasons[0], errUnreadable.Error()) {
		t.Errorf("finished %v, review %s, reason %q", api.finished, api.reviews[0], api.reasons[0])
	}
	if m.Blocked("agy") == "" {
		t.Error("agy is not blocked")
	}
	noTokenOnDisk(t, m.Dir)
}

func TestAnAgySessionNeverStartsWhereAFolderCannotBeRead(t *testing.T) {
	for _, c := range []struct{ file, folder string }{
		{"src/deep/main.go", "src/deep"},
		{".agents/skills/x/SKILL.md", ".agents"},
		{"sub/_agents/rules/x.md", "sub/_agents"},
	} {
		t.Run(c.folder, func(t *testing.T) {
			m, api, repo, out, _ := agyEnv(t)
			commitFile(t, repo, c.file, "x")
			unreadable(t, filepath.Join("collie-session-7", c.folder))
			run(t, m, session(7, "agy", repo, "full"))
			if _, err := os.Stat(filepath.Join(out, "session.env")); err == nil {
				t.Error("the session started")
			}
			if api.finished[0] == 0 || !strings.Contains(api.reasons[0], "reading "+c.folder+": "+errUnreadable.Error()) || strings.Contains(api.reasons[0], repo) {
				t.Errorf("finished %v, reason %q", api.finished, api.reasons[0])
			}
			noTokenOnDisk(t, m.Dir)
		})
	}
}

// .git is left out on purpose: agy loads nothing from it.
func TestAgyConfigurationIsNotLookedForInGitsFolder(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub", ".git", ".agents", "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	unreadable(t, ".git")
	if found, err := agyRepoConfigIn(root); err != nil || len(found) != 0 {
		t.Errorf("found %v, %v", found, err)
	}
}
