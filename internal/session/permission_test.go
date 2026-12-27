package session

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// fullFlags is what each agent gets in full, which only the machine's config.json can turn on.
var fullFlags = map[string]string{
	"claude": "--permission-mode bypassPermissions",
	"codex":  "--sandbox danger-full-access",
	"grok":   "--always-approve",
	"agy":    "--dangerously-skip-permissions",
}

// The command of each agent, from what collie sent to its flags: full only when the local config says so.
func TestOnlyTheLocalConfigGivesAnAgentItsFullFlags(t *testing.T) {
	restricted := agyUsernsRestricted
	agyUsernsRestricted = func() string { return "" }
	t.Cleanup(func() { agyUsernsRestricted = restricted })
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	args := func(agent, sent string, s config.Settings) string {
		t.Helper()
		b := bindings.Resolve([]machine.Binding{{RunnerID: 1, Folder: root, Purpose: "code", PermissionMode: sent}}, &s, bindings.Allowed{Roots: []string{root}})[0]
		cmd, err := Adapters[agent].Command(Launch{Name: "s", Worktree: root, Prompt: "p", MCPURL: "https://x/mcp", Purpose: "code",
			PermissionMode: b.PermissionMode, TokenEnv: TokenEnv, SessionDir: t.TempDir()})
		if err != nil {
			t.Fatalf("%s, %q: %v", agent, sent, err)
		}
		return strings.Join(cmd.Args, " ")
	}
	for agent, full := range fullFlags {
		for _, sent := range []string{"full", "Full", "bypassPermissions", "danger-full-access", "", "auto"} {
			for name, s := range map[string]config.Settings{
				"no local mode":      {},
				"a pin with no mode": {Bindings: []config.PinnedBinding{{RunnerID: 1, MaxConcurrency: 2}}},
				"another use's pin":  {Bindings: []config.PinnedBinding{{RunnerID: 2, PermissionMode: "full"}}},
			} {
				if got := args(agent, sent, s); strings.Contains(got, full) {
					t.Errorf("%s got its full flags from collie's %q with %s: %s", agent, sent, name, got)
				}
			}
		}
		for name, s := range map[string]config.Settings{
			"machine": {PermissionMode: "full"},
			"pin":     {Bindings: []config.PinnedBinding{{RunnerID: 1, PermissionMode: "full"}}},
		} {
			if got := args(agent, "auto", s); !strings.Contains(got, full) {
				t.Errorf("%s with full from the %s: %s, want %s", agent, name, got, full)
			}
		}
	}
}

// A session resumed after a restart skips bindings.Resolve: its record's full counts only when this machine's config
// set it. A record of an older version has no origin.
func TestAResumedSessionKeepsFullOnlyFromTheLocalConfig(t *testing.T) {
	for _, c := range []struct {
		from string
		full bool
	}{{bindings.FromMachine, true}, {bindings.FromPin, true}, {bindings.FromCollie, false}, {"", false}} {
		t.Run("from "+c.from, func(t *testing.T) {
			m, api, repo, out := env(t)
			s := session(52, "codex", repo, "full")
			s.Binding.PermissionFrom = c.from
			suspend(t, m, s, func() bool {
				rec, _ := readMeta(filepath.Join(m.Dir, "52"))
				return rec.AgentSession != ""
			})
			if rec, err := readMeta(filepath.Join(m.Dir, "52")); err != nil || rec.PermissionMode != "full" || rec.PermissionFrom != c.from {
				t.Fatalf("record = %+v (%v)", rec, err)
			}
			logs := &keptLog{}
			m.Log = logs.logger()
			restart(t, m, api)
			args := read(t, filepath.Join(out, "codex", "args"))
			if !slices.Contains(strings.Split(args, "\n"), "resume") {
				t.Fatalf("not a resume: %q", args)
			}
			if got := strings.Contains(args, "danger-full-access"); got != c.full {
				t.Errorf("full = %v, want %v: %q", got, c.full, args)
			}
			if got := strings.Contains(logs.text(), "resuming it in auto"); got == c.full {
				t.Errorf("log of the downgrade = %v: %s", got, logs.text())
			}
		})
	}
}
