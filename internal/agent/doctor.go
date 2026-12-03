package agent

import (
	"context"
	"os"
	"runtime"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
)

// checkGit checks git as this process's sessions will run it (discovery.CheckGit) and records the result in the state
// for `collie-agent status`. A failure is logged when it starts or changes, a recovery once.
func (r *Runner) checkGit(ctx context.Context) {
	check := r.CheckGit
	if check == nil {
		check = discovery.CheckGit
	}
	c := check(ctx)
	var prev *config.GitState
	r.updateState(func(st *config.State) {
		prev = st.Git
		st.Git = &config.GitState{Path: c.Path, Version: c.Version, Error: c.Error, CheckedAt: r.now()}
	})
	switch {
	case !c.OK() && (prev == nil || prev.Error != c.Error):
		msg := "git does not work for the sessions collie-agent starts: " + c.Error
		if hint := discovery.GitHint(runtime.GOOS, executable(), c); hint != "" {
			msg += " (" + hint + ")"
		}
		r.logger().Print(msg)
	case c.OK() && prev != nil && prev.Error != "":
		r.logger().Printf("git works again: %s", c.Version)
	}
}

// checkGh checks gh and its stack extension as this process's sessions will find them (discovery.CheckGh) and records
// the result for `collie-agent status`. What is missing is logged when it starts or changes, a recovery once.
func (r *Runner) checkGh(ctx context.Context) {
	check := r.CheckGh
	if check == nil {
		check = discovery.CheckGh
	}
	c := check(ctx)
	var prev *config.GhState
	r.updateState(func(st *config.State) {
		prev = st.Gh
		st.Gh = &config.GhState{Path: c.Path, Version: c.Version, Stack: c.Stack, Error: c.Error, CheckedAt: r.now()}
	})
	wasOK := prev != nil && prev.Error == "" && prev.Stack
	switch {
	case !c.OK() && (prev == nil || prev.Error != c.Error || prev.Stack != c.Stack):
		msg := "gh is not ready for the sessions collie-agent starts: " + ghProblem(c)
		if hint := discovery.GhHint(c); hint != "" {
			msg += " (" + hint + ")"
		}
		r.logger().Print(msg)
	case c.OK() && prev != nil && !wasOK:
		r.logger().Printf("gh is ready again: %s with gh-stack", c.Version)
	}
}

// ghProblem says what is wrong with a GhCheck that is not OK.
func ghProblem(c discovery.GhCheck) string {
	if c.Error != "" {
		return c.Error
	}
	return "the github/gh-stack extension is not installed"
}

// noteSkipped records the folders discovery skipped, and logs the ones skipped for the first time and the ones that
// are back.
func (r *Runner) noteSkipped(skipped []discovery.Skipped) {
	now := make([]config.SkippedFolder, 0, len(skipped))
	for _, s := range skipped {
		now = append(now, config.SkippedFolder{Path: s.Path, Source: s.Source, Reason: s.Reason})
	}
	var before []config.SkippedFolder
	r.updateState(func(st *config.State) {
		before = st.Skipped
		st.Skipped = now
		if len(now) == 0 {
			st.Skipped = nil
		}
	})
	was := map[string]bool{}
	for _, s := range before {
		was[s.Path] = true
	}
	is := map[string]bool{}
	for _, s := range now {
		is[s.Path] = true
		if was[s.Path] {
			continue
		}
		msg := "looking for repos: skipped " + s.Path + " (" + s.Source + "): " + s.Reason
		if hint := discovery.PrivacyHint(runtime.GOOS, executable(), s.Reason); hint != "" {
			msg += " (" + hint + ")"
		}
		r.logger().Print(msg)
	}
	for _, s := range before {
		if !is[s.Path] {
			r.logger().Printf("looking for repos: %s is read again", s.Path)
		}
	}
}

// executable is the path of this binary, for hints ("" when unknown).
func executable() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return exe
}
