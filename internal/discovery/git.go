package discovery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// GitTimeout bounds each step of CheckGit. Tests replace it.
var GitTimeout = 10 * time.Second

// GitCheck is whether git works for the process that ran CheckGit. Every session collie-agent starts runs git (the
// worktree, commits, pushes), and runs it with collie-agent's permissions: on macOS the files a session can read are
// the ones collie-agent may read, whatever the terminal may.
type GitCheck struct {
	Path    string // the git found in PATH ("" when none)
	Version string // the first line of `git --version`
	// Error says what does not work ("" when git runs and reads its whole configuration).
	Error string
}

// OK tells whether git works.
func (c GitCheck) OK() bool { return c.Error == "" }

// CheckGit checks that git is installed, runs, and can read its configuration, as the sessions of this process would
// need it:
//   - git is found in PATH;
//   - the global config files (GIT_CONFIG_GLOBAL, or ~/.gitconfig and $XDG_CONFIG_HOME/git/config) can be opened: git
//     ignores one it cannot read without a word, so a commit fails later for want of user.email;
//   - `git --version` works (on macOS /usr/bin/git fails without the command line tools);
//   - `git config --list --show-origin` works outside any repo: it reads the system and global files and follows their
//     include.path, and fails ("fatal: unable to access ...") wherever any git command would.
//
// A step that does not finish in GitTimeout fails: a file the OS keeps this process from reading can block open().
func CheckGit(ctx context.Context) GitCheck {
	path, err := LookPath("git")
	if err != nil {
		return GitCheck{Error: "git is not installed, or not in collie-agent's PATH"}
	}
	c := GitCheck{Path: path}
	// The files first: git reads its config before doing anything, even --version, and would block or fail on them
	// with a less clear message.
	for _, file := range globalGitConfigs() {
		openErr, reason := probe(file, GitTimeout, func() error {
			f, err := os.Open(file)
			if err != nil {
				return err
			}
			return f.Close()
		})
		switch {
		case reason != "":
			c.Error = fmt.Sprintf("cannot read %s: %s", file, reason)
			return c
		case openErr != nil && !errors.Is(openErr, fs.ErrNotExist):
			c.Error = fmt.Sprintf("cannot read %s: %s", file, errText(openErr))
			return c
		}
	}
	out, err := runTool(ctx, path, "--version")
	if err != nil {
		c.Error = "`git --version` failed: " + err.Error()
		return c
	}
	c.Version = firstLine(out)
	if _, err := runTool(ctx, path, "config", "--list", "--show-origin"); err != nil {
		c.Error = "`git config --list` failed: " + err.Error()
	}
	return c
}

// globalGitConfigs are the global config files git reads: GIT_CONFIG_GLOBAL when set, else ~/.gitconfig and
// $XDG_CONFIG_HOME/git/config (~/.config/git/config without XDG_CONFIG_HOME).
func globalGitConfigs() []string {
	if g := os.Getenv("GIT_CONFIG_GLOBAL"); g != "" {
		return []string{g}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		xdg = filepath.Join(home, ".config")
	}
	return []string{filepath.Join(home, ".gitconfig"), filepath.Join(xdg, "git", "config")}
}

// runTool runs a tool (git, gh) with args outside any repo (in the temp dir), for at most GitTimeout. The error is the
// first line of what it printed on stderr, or how it ended.
func runTool(ctx context.Context, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, GitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = os.TempDir()
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return "", fmt.Errorf("it did not finish in %s", GitTimeout)
	}
	if err != nil {
		if line := firstLine(stderr.String()); line != "" {
			return "", errors.New(line)
		}
		return "", err
	}
	return stdout.String(), nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if len(line) > 300 {
		line = line[:300]
	}
	return strings.TrimSpace(line)
}

// PrivacyHint is what to do when reading a file or folder failed for reason on goos: on macOS, an "Operation not
// permitted" or a read that blocks is most likely privacy protection (an external disk, Desktop, Documents...), which
// Full Disk Access for the collie-agent binary at exe lifts. "" when there is nothing to suggest.
func PrivacyHint(goos, exe, reason string) string {
	if goos != "darwin" {
		return ""
	}
	r := strings.ToLower(reason)
	if !strings.Contains(r, "operation not permitted") && !strings.Contains(r, "blocked") && !strings.Contains(r, "did not finish") {
		return ""
	}
	if exe == "" {
		exe = "the collie-agent binary"
	}
	return fmt.Sprintf("macOS is probably keeping collie-agent from reading it: add %s in System Settings > Privacy & Security > Full Disk Access, then run `collie-agent restart`", exe)
}

// GitHint is what to do about a failed GitCheck on goos, for the collie-agent binary at exe ("" when nothing better
// than the error itself).
func GitHint(goos, exe string, c GitCheck) string {
	switch {
	case c.OK():
		return ""
	case c.Path == "":
		if goos == "darwin" {
			return "install git (xcode-select --install, or brew install git), then run `collie-agent service install` from a shell where `git` works, so the service gets its PATH"
		}
		return "install git, then run `collie-agent service install` from a shell where `git` works, so the service gets its PATH"
	case goos == "darwin" && (strings.Contains(c.Error, "xcrun") || strings.Contains(c.Error, "xcode-select")):
		return "install the command line tools (xcode-select --install) or git from Homebrew"
	}
	return PrivacyHint(goos, exe, c.Error)
}
