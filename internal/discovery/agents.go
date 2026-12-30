// Package discovery finds what this machine can offer collie: the agent CLIs installed and the git repos under the
// root folders whose remote matches one of collie's codebases.
package discovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// KnownAgents are the agent CLIs poimo-agent has an adapter for, by the name collie uses. The heartbeat sends them as
// supported_agents, so collie can tell an agent that is not installed here from one this version does not know.
var KnownAgents = []string{"claude", "codex", Grok, Agy}

// InstallCommand is how a person installs the agent's CLI.
func InstallCommand(agent string) string {
	switch agent {
	case "claude":
		return "curl -fsSL https://claude.ai/install.sh | bash"
	case "codex":
		return "npm install -g @openai/codex"
	case Grok:
		return "curl -fsSL https://x.ai/cli/unified/install.sh | bash"
	case Agy:
		return "curl -fsSL https://antigravity.google/cli/install.sh | bash"
	}
	return ""
}

// LoginCommand is how a person signs the agent's CLI in.
func LoginCommand(agent string) string {
	switch agent {
	case "claude":
		return "claude auth login"
	case Agy:
		return AgyLoginCommand()
	}
	return agent + " login"
}

// AgentLabel is the agent's name as people read it.
func AgentLabel(agent string) string {
	switch agent {
	case "claude":
		return "Claude Code"
	case "codex":
		return "Codex"
	case Grok:
		return GrokLabel
	case Agy:
		return AgyLabel
	}
	return agent
}

// LookPath and Version are replaced by tests.
var (
	LookPath = exec.LookPath
	Version  = cliVersion
)

// FindAgents returns the known agent CLIs found in PATH, with the first line of `<cli> --version`.
func FindAgents(ctx context.Context) []machine.Agent {
	var out []machine.Agent
	for _, name := range KnownAgents {
		path, err := LookPath(name)
		if err != nil {
			continue
		}
		version := Version(ctx, path)
		if name == Grok && !IsGrokVersion(version) {
			continue // some other program called grok
		}
		out = append(out, machine.Agent{Name: name, Version: version})
	}
	return out
}

// AgentFiles says, without running anything, which files the known agents' CLIs are now: it changes when one is
// installed, updated or removed, so a caller knows when FindAgents has news.
func AgentFiles() string {
	var b strings.Builder
	for _, name := range KnownAgents {
		path, err := LookPath(name)
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "%s=%s\n", name, FileID(path))
	}
	return b.String()
}

// FileID tells one build of the program at path from the next: the file it resolves to, its size and its time.
func FileID(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	fi, err := os.Stat(path)
	if err != nil {
		return path
	}
	return fmt.Sprintf("%s %d %d", path, fi.Size(), fi.ModTime().UnixNano())
}

// cliVersion is the first line of `path --version`, "" when it fails. path can be a wrapper whose own children keep the
// output open: they are stopped with it at the time limit, and never waited for longer than WaitDelay.
func cliVersion(ctx context.Context, path string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	b, err := cmd.Output()
	// ErrWaitDelay: it answered and ended well, and only a child of it still holds the output.
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	if len(line) > 100 {
		line = line[:100]
	}
	return strings.TrimSpace(line)
}
