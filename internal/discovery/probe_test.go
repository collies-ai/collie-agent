package discovery

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// setFolderTimeout shortens FolderTimeout for the test.
func setFolderTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := FolderTimeout
	FolderTimeout = d
	t.Cleanup(func() { FolderTimeout = old })
}

// makeBlockingRepo makes a repo whose .git/config is a named pipe: opening it for reading blocks until a writer comes,
// as open() does on a folder macOS keeps collie-agent from reading. The returned func unblocks the reader.
func makeBlockingRepo(t *testing.T, dir string) func() {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, ".git", "config")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	unblocked := false
	unblock := func() {
		if unblocked {
			return
		}
		unblocked = true
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
	}
	t.Cleanup(unblock)
	return unblock
}

func waitUnblocked(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, still := blocked.Load(path); !still {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s is still marked blocked", path)
}

func TestABlockedRepoIsSkippedAndTheRestReported(t *testing.T) {
	setSSHConfig(t, "")
	setFolderTimeout(t, 100*time.Millisecond)
	root := realDir(t, t.TempDir())
	makeRepo(t, filepath.Join(root, "good"), map[string]string{"origin": "git@github.com:acme/good.git"})
	stuck := filepath.Join(root, "stuck")
	unblock := makeBlockingRepo(t, stuck)

	start := time.Now()
	repos, skipped := DiscoverAll("", nil, []string{root})
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("the scan waited for the blocked repo: %s", took)
	}
	if len(repos) != 1 || repos[0].Path != filepath.Join(root, "good") {
		t.Fatalf("repos = %+v, want only good", repos)
	}
	if len(skipped) != 1 || skipped[0].Path != stuck || skipped[0].Source != SourceRoot || !strings.HasPrefix(skipped[0].Reason, "blocked:") {
		t.Fatalf("skipped = %+v, want stuck as blocked", skipped)
	}

	// While the first read is still stuck, a new scan skips the folder right away instead of leaving another
	// goroutine behind.
	_, skipped = DiscoverAll("", nil, []string{root})
	if len(skipped) != 1 || !strings.HasPrefix(skipped[0].Reason, "still blocked:") {
		t.Fatalf("second scan skipped = %+v, want still blocked", skipped)
	}

	// Once the read returns (and the folder became readable), the folder is read again.
	unblock()
	waitUnblocked(t, stuck)
	if err := os.Remove(filepath.Join(stuck, ".git", "config")); err != nil {
		t.Fatal(err)
	}
	makeRepo(t, stuck, map[string]string{"origin": "git@github.com:acme/stuck.git"})
	repos, skipped = DiscoverAll("", nil, []string{root})
	if len(skipped) != 0 || len(repos) != 2 {
		t.Fatalf("after unblocking repos = %+v skipped = %+v, want both repos and none skipped", repos, skipped)
	}
}

func TestABlockedFolderTrustedByClaudeIsSkipped(t *testing.T) {
	setSSHConfig(t, "")
	setFolderTimeout(t, 100*time.Millisecond)
	base := realDir(t, t.TempDir())
	setTempDirs(t, filepath.Join(base, "tmp"))
	home := filepath.Join(base, "home")
	good := filepath.Join(base, "work", "good")
	stuck := filepath.Join(base, "external", "stuck")
	makeRepo(t, good, map[string]string{"origin": "git@github.com:acme/good.git"})
	makeBlockingRepo(t, stuck)
	writeFile(t, filepath.Join(home, ".claude.json"), claudeJSON(map[string]string{
		good:  `, "hasTrustDialogAccepted": true`,
		stuck: `, "hasTrustDialogAccepted": true`,
	}))

	repos, skipped := DiscoverAll(home, []string{SourceClaude}, nil)
	if len(repos) != 1 || repos[0].Path != good {
		t.Fatalf("repos = %+v, want only good", repos)
	}
	if len(skipped) != 1 || skipped[0].Path != stuck || skipped[0].Source != SourceClaude {
		t.Fatalf("skipped = %+v, want stuck from claude", skipped)
	}
}

func TestAnUnreadableGitConfigIsSkippedWithTheReason(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	setSSHConfig(t, "")
	root := realDir(t, t.TempDir())
	locked := filepath.Join(root, "locked")
	makeRepo(t, locked, map[string]string{"origin": "git@github.com:acme/locked.git"})
	cfg := filepath.Join(locked, ".git", "config")
	if err := os.Chmod(cfg, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfg, 0o644) })

	repos, skipped := DiscoverAll("", nil, []string{root})
	if len(repos) != 0 {
		t.Fatalf("repos = %+v, want none", repos)
	}
	if len(skipped) != 1 || skipped[0].Path != locked || skipped[0].Reason != "cannot read its git config: permission denied" {
		t.Fatalf("skipped = %+v", skipped)
	}
}

func TestAMissingRootIsSkippedButMissingScanFoldersAreNot(t *testing.T) {
	setSSHConfig(t, "")
	base := realDir(t, t.TempDir())
	missing := filepath.Join(base, "nope")
	// No ~/.claude.json: the claude source falls back to the common folders, none of which exist here.
	_, skipped := DiscoverAll(filepath.Join(base, "home"), []string{SourceClaude}, []string{missing})
	if len(skipped) != 1 || skipped[0].Path != missing || skipped[0].Reason != "cannot open it: no such file or directory" {
		t.Fatalf("skipped = %+v, want only the missing root", skipped)
	}
}
