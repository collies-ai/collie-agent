package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/config"
)

func TestClonesOnOffList(t *testing.T) {
	h := newHarness(t, "linux")
	path := filepath.Join(h.base, "poimo-agent", "config.json")
	if code := h.run("clones"); code != 0 || !strings.Contains(h.out.String(), "Repository access: off") {
		t.Errorf("list = %d %q", code, h.out)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("listing wrote config.json")
	}
	for _, tc := range []struct{ args, saved, says string }{
		{"on", `"clone_repos": true`, "on for every owner"},
		{"on Acme other", `"acme"`, "on for acme, other"},
		{"off", `"clone_repos": false`, "off"},
	} {
		if code := h.run(append([]string{"clones"}, strings.Fields(tc.args)...)...); code != 0 || !strings.Contains(h.out.String(), tc.says) {
			t.Errorf("clones %s = %d %q %q", tc.args, code, h.out, h.err)
		}
		if b, _ := os.ReadFile(path); !strings.Contains(string(b), tc.saved) {
			t.Errorf("clones %s saved %s", tc.args, b)
		}
		if h.run("clones", "list"); !strings.Contains(h.out.String(), "Repository access: "+tc.says) {
			t.Errorf("list after %s = %q", tc.args, h.out)
		}
	}
	before, _ := os.ReadFile(path)
	for _, args := range [][]string{{"clones", "on", "acme/api"}, {"clones", "on", "--all"}, {"clones", "off", "acme"}, {"clones", "maybe"}} {
		if code := h.run(args...); code != exitUsage {
			t.Errorf("%v = %d", args, code)
		}
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Errorf("a wrong command changed config.json to %s", after)
	}
}

func TestClonesListShowsEachRepository(t *testing.T) {
	h := newHarness(t, "linux")
	h.run("clones", "on")
	p, err := config.Resolve("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := p.SaveState(&config.State{RepoAccess: []config.RepoAccessState{
		{Repo: "acme/api", Read: "yes", Push: "yes", CheckedAt: now},
		{Repo: "acme/docs", Read: "yes", Push: "no", Reason: "read_only", CheckedAt: now},
		{Repo: "acme/fresh", Read: "unknown", Push: "unknown", Reason: "sso_required", CheckedAt: now, SSOLink: "https://github.com/orgs/acme/sso?fresh"},
		{Repo: "acme/old", Read: "unknown", Push: "unknown", Reason: "sso_required", CheckedAt: now.Add(-2 * time.Hour), SSOLink: "https://github.com/orgs/acme/sso?old"},
		{Repo: "bad\x1b[2J", Read: "unknown", Push: "unknown", Reason: "other", CheckedAt: now},
	}}); err != nil {
		t.Fatal(err)
	}
	h.run("clones")
	out := h.out.String()
	for _, want := range []string{"acme/api: read yes, push yes", "acme/docs: read yes, push no", "Ask its owner for write access", "sso?fresh"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in %s", want, out)
		}
	}
	if strings.Contains(out, "sso?old") || strings.Contains(out, "\x1b") {
		t.Errorf("shows an expired link or a control character: %q", out)
	}
	h.run("status", "--json")
	if strings.Contains(h.out.String(), "sso?") {
		t.Errorf("status --json has the link: %s", h.out)
	}
}

// Every reason has its own explanation.
func TestEveryAccessReasonIsExplained(t *testing.T) {
	seen := map[string]string{}
	for _, reason := range []string{clones.ReasonOff, clones.ReasonOwnerNotAllowed, clones.ReasonNoGh, clones.ReasonNoGhLogin, clones.ReasonNoAccess, clones.ReasonReadOnly,
		clones.ReasonArchived, clones.ReasonSSORequired, clones.ReasonNetwork, clones.ReasonTimeout, clones.ReasonOther} {
		text := accessHelp(reason)
		if text == "" || seen[text] != "" {
			t.Errorf("%s and %q share %q", reason, seen[text], text)
		}
		seen[text] = reason
	}
}
