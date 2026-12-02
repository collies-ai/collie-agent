package discovery

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// gitHome gives the test a home of its own, with no system or global git config, and returns it.
func gitHome(t *testing.T) string {
	t.Helper()
	home := realDir(t, t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", "")
	_ = os.Unsetenv("XDG_CONFIG_HOME")
	_ = os.Unsetenv("GIT_CONFIG_GLOBAL")
	return home
}

func realGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

// fakeGit puts a git script in PATH (through LookPath) that runs body.
func fakeGit(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "git")
	writeFile(t, path, "#!/bin/sh\n"+body+"\n")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	old := LookPath
	LookPath = func(string) (string, error) { return path, nil }
	t.Cleanup(func() { LookPath = old })
}

func setGitTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := GitTimeout
	GitTimeout = d
	t.Cleanup(func() { GitTimeout = old })
}

func TestCheckGitPassesWithNoConfigAtAll(t *testing.T) {
	realGit(t)
	gitHome(t)
	c := CheckGit(context.Background())
	if !c.OK() || !strings.HasPrefix(c.Version, "git version ") || c.Path == "" {
		t.Fatalf("CheckGit = %+v, want ok with a version", c)
	}
}

func TestCheckGitWithoutGit(t *testing.T) {
	old := LookPath
	LookPath = func(string) (string, error) { return "", errors.New("not found") }
	t.Cleanup(func() { LookPath = old })
	c := CheckGit(context.Background())
	if c.OK() || c.Path != "" || !strings.Contains(c.Error, "not installed") {
		t.Fatalf("CheckGit = %+v", c)
	}
	if h := GitHint("darwin", "", c); !strings.Contains(h, "xcode-select --install") {
		t.Fatalf("hint = %q", h)
	}
}

func TestCheckGitWhenGitDoesNotRun(t *testing.T) {
	// What /usr/bin/git does on a Mac without the command line tools.
	fakeGit(t, `echo "xcrun: error: invalid active developer path (/Library/Developer/CommandLineTools)" >&2; exit 1`)
	c := CheckGit(context.Background())
	if c.OK() || !strings.Contains(c.Error, "invalid active developer path") {
		t.Fatalf("CheckGit = %+v", c)
	}
	if h := GitHint("darwin", "", c); !strings.Contains(h, "command line tools") {
		t.Fatalf("hint = %q", h)
	}
}

func TestCheckGitFailsOnAnIncludeItCannotRead(t *testing.T) {
	realGit(t)
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	home := gitHome(t)
	locked := filepath.Join(home, "external")
	writeFile(t, filepath.Join(locked, "gitconfig"), "[user]\n\temail = a@example.com\n")
	writeFile(t, filepath.Join(home, ".gitconfig"), "[include]\n\tpath = "+filepath.Join(locked, "gitconfig")+"\n")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	c := CheckGit(context.Background())
	// Every git command fails on it, --version included.
	if c.OK() || !strings.Contains(c.Error, "unable to access '"+filepath.Join(locked, "gitconfig")+"'") {
		t.Fatalf("CheckGit = %+v, want the include's error", c)
	}
	if h := GitHint("darwin", "", c); h != "" {
		t.Fatalf("a plain permission error got a hint: %q", h)
	}
}

func TestCheckGitFailsOnAGlobalConfigItCannotOpen(t *testing.T) {
	realGit(t)
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	home := gitHome(t)
	cfg := filepath.Join(home, ".gitconfig")
	writeFile(t, cfg, "[user]\n\temail = a@example.com\n")
	if err := os.Chmod(cfg, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfg, 0o644) })

	// git itself would skip it without a word.
	c := CheckGit(context.Background())
	if c.Error != "cannot read "+cfg+": permission denied" {
		t.Fatalf("CheckGit = %+v", c)
	}
	if h := GitHint("darwin", "", c); h != "" {
		t.Fatalf("a plain permission error got a Full Disk Access hint: %q", h)
	}
}

func TestCheckGitGivesUpOnAGlobalConfigThatBlocks(t *testing.T) {
	realGit(t)
	home := gitHome(t)
	setGitTimeout(t, 200*time.Millisecond)
	fifo := filepath.Join(home, ".gitconfig")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	t.Cleanup(func() {
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
	})
	c := CheckGit(context.Background())
	if c.OK() || !strings.Contains(c.Error, "blocked") {
		t.Fatalf("CheckGit = %+v", c)
	}
	if h := GitHint("darwin", "/Users/a/.local/bin/collie-agent", c); !strings.Contains(h, "Full Disk Access") || !strings.Contains(h, "/Users/a/.local/bin/collie-agent") {
		t.Fatalf("hint = %q", h)
	}
	if h := GitHint("linux", "", c); h != "" {
		t.Fatalf("linux hint = %q", h)
	}
}

func TestCheckGitGivesUpOnAGitThatHangs(t *testing.T) {
	gitHome(t)
	setGitTimeout(t, time.Second)
	fakeGit(t, `case "$1" in --version) echo "git version 2.99.0";; *) sleep 5;; esac`)
	start := time.Now()
	c := CheckGit(context.Background())
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("CheckGit waited %s for a hung git", took)
	}
	if c.OK() || c.Version != "git version 2.99.0" || !strings.Contains(c.Error, "did not finish") {
		t.Fatalf("CheckGit = %+v", c)
	}
}

func TestPrivacyHint(t *testing.T) {
	for reason, want := range map[string]bool{
		"cannot read its git config: operation not permitted": true,
		"blocked: reading it did not finish in 10s":           true,
		"cannot read its git config: permission denied":       false,
		"cannot open it: no such file or directory":           false,
	} {
		if got := PrivacyHint("darwin", "", reason) != ""; got != want {
			t.Errorf("PrivacyHint(%q) given = %v, want %v", reason, got, want)
		}
		if PrivacyHint("linux", "", reason) != "" {
			t.Errorf("PrivacyHint on linux for %q", reason)
		}
	}
}
