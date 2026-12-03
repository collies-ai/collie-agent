package discovery

import (
	"context"
	"strings"
)

// GhCheck is whether the GitHub CLI is ready for the sessions of the process that ran CheckGh. Sessions open their PRs
// with gh, and collie asks a stacked build to make its chain of PRs a GitHub stack (`gh stack link`), which needs the
// github/gh-stack extension. Neither stops the agent: a session without them says so in its handoff.
type GhCheck struct {
	Path    string // the gh found in PATH ("" when none)
	Version string // the first line of `gh --version`
	// Stack tells whether the github/gh-stack extension is installed.
	Stack bool
	// Error says what does not work ("" when gh runs and lists its extensions).
	Error string
}

// OK tells whether gh works and has the stack extension.
func (c GhCheck) OK() bool { return c.Error == "" && c.Stack }

// CheckGh checks that gh is in PATH, runs, and has the github/gh-stack extension, as the sessions of this process would
// find it. Each step is bounded by GitTimeout.
func CheckGh(ctx context.Context) GhCheck {
	path, err := LookPath("gh")
	if err != nil {
		return GhCheck{Error: "gh is not installed, or not in collie-agent's PATH"}
	}
	c := GhCheck{Path: path}
	out, err := runTool(ctx, path, "--version")
	if err != nil {
		c.Error = "`gh --version` failed: " + err.Error()
		return c
	}
	c.Version = firstLine(out)
	out, err = runTool(ctx, path, "extension", "list")
	if err != nil {
		c.Error = "`gh extension list` failed: " + err.Error()
		return c
	}
	c.Stack = hasStackExtension(out)
	return c
}

// hasStackExtension tells whether `gh extension list` output lists github/gh-stack.
func hasStackExtension(list string) bool {
	for _, line := range strings.Split(list, "\n") {
		for _, field := range strings.Fields(line) {
			if field == "github/gh-stack" {
				return true
			}
		}
	}
	return false
}

// GhHint is what to do about a GhCheck that is not OK ("" when it is).
func GhHint(c GhCheck) string {
	switch {
	case c.OK():
		return ""
	case c.Path == "":
		return "install the GitHub CLI (https://cli.github.com), log in with `gh auth login`, then run `collie-agent service install` from a shell where `gh` works, so the service gets its PATH"
	case c.Error != "":
		return ""
	}
	return "gh extension install github/gh-stack (stacked builds link their PRs into a GitHub stack with it)"
}
