package agent

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
)

func TestCheckGitIsRecordedAndLoggedOnChange(t *testing.T) {
	var buf bytes.Buffer
	result := discovery.GitCheck{Path: "/usr/bin/git", Error: "`git --version` failed: fatal: unable to access '/Volumes/X/gitconfig': Operation not permitted"}
	p := testProfile(t, "")
	r := &Runner{Profile: p, Log: log.New(&buf, "", 0), state: &config.State{},
		CheckGit: func(context.Context) discovery.GitCheck { return result }}

	r.checkGit(context.Background())
	r.checkGit(context.Background())
	if n := strings.Count(buf.String(), "git does not work"); n != 1 {
		t.Fatalf("logged the failure %d times:\n%s", n, buf.String())
	}
	st, _ := p.LoadState()
	if st.Git == nil || st.Git.Error != result.Error || st.Git.CheckedAt.IsZero() {
		t.Fatalf("state git = %+v", st.Git)
	}

	result = discovery.GitCheck{Path: "/usr/bin/git", Version: "git version 2.50.1"}
	r.checkGit(context.Background())
	r.checkGit(context.Background())
	if n := strings.Count(buf.String(), "git works again: git version 2.50.1"); n != 1 {
		t.Fatalf("logged the recovery %d times:\n%s", n, buf.String())
	}
	st, _ = p.LoadState()
	if st.Git.Error != "" || st.Git.Version != "git version 2.50.1" {
		t.Fatalf("state git = %+v", st.Git)
	}
}

func TestSkippedFoldersAreRecordedAndLoggedOnce(t *testing.T) {
	var buf bytes.Buffer
	p := testProfile(t, "")
	r := &Runner{Profile: p, Log: log.New(&buf, "", 0), state: &config.State{}}
	stuck := discovery.Skipped{Path: "/Users/m/.openclaw/workspace", Source: discovery.SourceClaude, Reason: "blocked: reading it did not finish in 10s"}

	r.noteSkipped([]discovery.Skipped{stuck})
	stuck.Reason = "still blocked: reading it has not returned since 2026-12-02T15:00:00-03:00"
	r.noteSkipped([]discovery.Skipped{stuck})
	if n := strings.Count(buf.String(), "skipped /Users/m/.openclaw/workspace (claude): blocked"); n != 1 {
		t.Fatalf("logged the skip %d times:\n%s", n, buf.String())
	}
	st, _ := p.LoadState()
	if len(st.Skipped) != 1 || st.Skipped[0].Reason != stuck.Reason {
		t.Fatalf("state skipped = %+v", st.Skipped)
	}

	r.noteSkipped(nil)
	if !strings.Contains(buf.String(), "/Users/m/.openclaw/workspace is read again") {
		t.Fatalf("no recovery logged:\n%s", buf.String())
	}
	st, _ = p.LoadState()
	if st.Skipped != nil {
		t.Fatalf("state skipped = %+v, want none", st.Skipped)
	}
}

func TestCheckGhIsRecordedAndLoggedOnChange(t *testing.T) {
	var buf bytes.Buffer
	result := discovery.GhCheck{Path: "/opt/homebrew/bin/gh", Version: "gh version 2.83.0"}
	p := testProfile(t, "")
	r := &Runner{Profile: p, Log: log.New(&buf, "", 0), state: &config.State{},
		CheckGh: func(context.Context) discovery.GhCheck { return result }}

	r.checkGh(context.Background())
	r.checkGh(context.Background())
	if n := strings.Count(buf.String(), "gh is not ready for the sessions collie-agent starts: the github/gh-stack extension is not installed (gh extension install github/gh-stack"); n != 1 {
		t.Fatalf("logged the missing extension %d times:\n%s", n, buf.String())
	}
	st, _ := p.LoadState()
	if st.Gh == nil || st.Gh.Stack || st.Gh.Version != result.Version || st.Gh.CheckedAt.IsZero() {
		t.Fatalf("state gh = %+v", st.Gh)
	}

	result.Stack = true
	r.checkGh(context.Background())
	r.checkGh(context.Background())
	if n := strings.Count(buf.String(), "gh is ready again: gh version 2.83.0 with gh-stack"); n != 1 {
		t.Fatalf("logged the recovery %d times:\n%s", n, buf.String())
	}
	st, _ = p.LoadState()
	if !st.Gh.Stack {
		t.Fatalf("state gh = %+v", st.Gh)
	}
}
