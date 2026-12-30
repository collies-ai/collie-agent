package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// collie goal #182: a coordinator session may Read only the tool results Claude Code saved for its own session.
func TestClaudeToolResultsRuleIsPinnedToTheSession(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "/home/ana/.claude")
	if got, want := claudeToolResultsRule("f0c15113-e42f-4e40-bd4f-396fa5f3124e"),
		"Read(//home/ana/.claude/projects/*/f0c15113-e42f-4e40-bd4f-396fa5f3124e/tool-results/**)"; got != want {
		t.Errorf("rule %q, want %q", got, want)
	}
	for _, id := range []string{"", "*", "../x", "a,Bash", "a)"} {
		if got := claudeToolResultsRule(id); got != "" {
			t.Errorf("session id %q gave rule %q, want none", id, got)
		}
	}
}

func TestACoordinatorWithoutSessionIDGetsNoReadTool(t *testing.T) {
	cmd := claudeCoordinator(Launch{Prompt: "p"}, "/s/mcp.json", "/s/settings.json", nil)
	if got := argAfter(cmd.Args, "--tools"); got != "" {
		t.Errorf("--tools %q, want none", got)
	}
	if got := argAfter(cmd.Args, "--allowedTools"); got != "mcp__poimo_agent" {
		t.Errorf("--allowedTools %q, want mcp__poimo_agent", got)
	}
}

// A loop launches exactly like the coordinator: headless, isolated, no Remote Control, every hook off.
func TestALoopLaunchesHeadlessWithoutRemoteControl(t *testing.T) {
	dir := t.TempDir()
	c, err := Claude{}.Command(Launch{Prompt: "p", MCPURL: "https://x/mcp", PermissionMode: "full", Purpose: "loop", TokenEnv: TokenEnv,
		SessionDir: dir, Name: "collie loop", AgentSession: "f0c15113-e42f-4e40-bd4f-396fa5f3124e"})
	if err != nil {
		t.Fatal(err)
	}
	if c.TTY || c.IdleFiles || argAfter(c.Args, "--permission-mode") == "bypassPermissions" {
		t.Errorf("loop launch is interactive: tty %v, idle files %v, args %q", c.TTY, c.IdleFiles, c.Args)
	}
	for _, a := range c.Args {
		if a == "--remote-control" {
			t.Errorf("loop launch has --remote-control: %q", c.Args)
		}
	}
	if argAfter(c.Args, "-p") == "" || argAfter(c.Args, "--strict-mcp-config") == "" || argAfter(c.Args, "--tools") != "Read" {
		t.Errorf("loop launch is not headless and isolated: %q", c.Args)
	}
	if !isolated(Launch{Purpose: "loop"}) || !isolated(Launch{Purpose: "loop", LoopWorkspace: "repoless"}) || !isolated(Launch{Purpose: "coordinator"}) ||
		isolated(Launch{Purpose: "loop", LoopWorkspace: "codebase"}) || isolated(Launch{Purpose: "code"}) || isolated(Launch{Purpose: "reviewer"}) {
		t.Error("isolated sessions are not exactly the coordinator and repoless loops")
	}
	if !codebaseLoop(Launch{Purpose: "loop", LoopWorkspace: "codebase"}) || codebaseLoop(Launch{Purpose: "code", LoopWorkspace: "codebase"}) {
		t.Error("codebaseLoop is not exactly a loop with loop_workspace codebase")
	}
}

// Claude Code runs without Remote Control unless the machine's remote_control setting is on, for new and resumed
// sessions alike; it stays interactive either way.
func TestClaudeRemoteControlFollowsTheSetting(t *testing.T) {
	for _, resume := range []bool{false, true} {
		for _, rc := range []bool{false, true} {
			l := Launch{Name: "collie collies #7", Prompt: "p", MCPURL: "https://x/mcp", PermissionMode: "auto", TokenEnv: TokenEnv,
				SessionDir: t.TempDir(), AgentSession: "98f38d69-9750-4e07-92f1-001921f548e3", Resume: resume, RemoteControl: rc}
			c, err := Claude{}.Command(l)
			if err != nil {
				t.Fatal(err)
			}
			has := false
			for _, a := range c.Args {
				has = has || a == "--remote-control"
			}
			if has != rc || (rc && argAfter(c.Args, "--remote-control") != l.Name) {
				t.Errorf("resume %v, remote_control %v: args %q", resume, rc, c.Args)
			}
			if c.ShowsLink != rc || !c.TTY || c.ExitInput != "/exit\r" || !c.IdleFiles || len(c.Answers) == 0 {
				t.Errorf("resume %v, remote_control %v: command %+v", resume, rc, c)
			}
		}
	}
}

// collie goal #189: Claude Code skips an MCP server whose name its needs-auth cache marks, a cache keyed only by name
// and shared with the person's own sessions, where "collie" is the name collie's setup snippet gives their server. So
// poimo-agent's server has its own name, and the same one everywhere: the MCP config, the allowed tools of every
// headless session, Codex's -c settings. A QA session has two servers more (qa_test.go). The prompts (copied word for word from collie) never name it.
func TestMCPServerNameInSync(t *testing.T) {
	if MCPServerName == "poimo" || MCPServerName == "collie" || MCPServerName != "poimo_agent" {
		t.Fatalf("MCPServerName = %q, want poimo_agent (never poimo or collie, the names of the person's own server)", MCPServerName)
	}
	sid := "f0c15113-e42f-4e40-bd4f-396fa5f3124e"
	for _, purpose := range []string{"code", "research", "reviewer", "coordinator", "loop"} {
		for _, workspace := range []string{"", "codebase"} {
			dir := t.TempDir()
			c, err := Claude{}.Command(Launch{Prompt: "p", MCPURL: "https://x/mcp", PermissionMode: "auto", Purpose: purpose,
				TokenEnv: TokenEnv, SessionDir: dir, Name: "n", AgentSession: sid, LoopWorkspace: workspace})
			if err != nil {
				t.Fatal(err)
			}
			var cfg struct {
				MCPServers map[string]json.RawMessage `json:"mcpServers"`
			}
			b, err := os.ReadFile(filepath.Join(dir, "mcp.json"))
			if err != nil || json.Unmarshal(b, &cfg) != nil {
				t.Fatalf("%s: reading mcp.json: %v", purpose, err)
			}
			if len(cfg.MCPServers) != 1 || cfg.MCPServers[MCPServerName] == nil {
				t.Errorf("%s: mcp.json servers %s, want only %s", purpose, b, MCPServerName)
			}
			if !slices.Contains(c.Args, "--strict-mcp-config") {
				t.Errorf("%s: no --strict-mcp-config: %q", purpose, c.Args)
			}
			if allowed := argAfter(c.Args, "--allowedTools"); allowed != "" {
				rules := strings.Split(allowed, ",")
				if rules[0] != "mcp__"+MCPServerName {
					t.Errorf("%s: --allowedTools %q, want mcp__%s first", purpose, allowed, MCPServerName)
				}
				for _, r := range rules {
					if strings.HasPrefix(r, "mcp__") && r != "mcp__"+MCPServerName {
						t.Errorf("%s: --allowedTools names another server: %q", purpose, r)
					}
				}
			} else if purpose == "coordinator" || purpose == "loop" {
				t.Errorf("%s: a headless session without --allowedTools: %q", purpose, c.Args)
			}
			for _, denied := range strings.Split(argAfter(c.Args, "--disallowedTools"), ",") {
				if strings.HasPrefix(denied, "mcp__") {
					t.Errorf("%s: --disallowedTools names a server: %q", purpose, denied)
				}
			}
		}
		x, err := Codex{}.Command(Launch{Prompt: "p", MCPURL: "https://x/mcp", PermissionMode: "auto", Purpose: purpose,
			TokenEnv: TokenEnv, SessionDir: t.TempDir(), Worktree: "/w"})
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range x.Args {
			if strings.HasPrefix(a, "mcp_servers.") && !strings.HasPrefix(a, "mcp_servers."+MCPServerName+".") {
				t.Errorf("%s: codex sets another server: %q", purpose, a)
			}
		}
		if !slices.Contains(x.Args, `mcp_servers.`+MCPServerName+`.url="https://x/mcp"`) {
			t.Errorf("%s: codex args lack collie's server: %q", purpose, x.Args)
		}
	}
	prompts := map[string]string{"worker": workerPrompt, "qa": qaPrompt, "reviewer": reviewerPrompt, "coordinator": coordinatorPrompt,
		"loop_repoless": loopRepolessPrompt, "loop_codebase": loopCodebasePrompt, "resume": resumePrompt}
	for name, p := range prompts {
		for _, leak := range []string{"mcp__", "mcpServers", "mcp_servers", MCPServerName} {
			if strings.Contains(p, leak) {
				t.Errorf("prompt %s names %q: prompts stay free of the server name (collie's copies are shared with routines)", name, leak)
			}
		}
	}
}

// poimo goal G438: codex 0.172.0 asks before calling an MCP tool marked destructive (propose_plan, cancel_task...),
// and with approval_policy never nobody can answer, so it refused the call and the coordinator's plan was never
// saved. Every codex session (any purpose, new or resumed, a PR checkout too) pre-approves poimo's server as a whole,
// while approval_policy stays never for everything else.
func TestCodexPreApprovesPoimoToolsAndNeverAsks(t *testing.T) {
	preApproval := "mcp_servers." + MCPServerName + `.default_tools_approval_mode="approve"`
	hasConfig := func(args []string, value string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-c" && args[i+1] == value {
				return true
			}
		}
		return false
	}
	for _, purpose := range []string{"code", "research", "qa-browser", "reviewer", "coordinator", "loop"} {
		for _, mode := range []string{"auto", "full", "plan"} {
			for _, variant := range []string{"new", "resume", "pr-checkout"} {
				l := Launch{Prompt: "p", MCPURL: "https://x/mcp", PermissionMode: mode, Purpose: purpose,
					TokenEnv: TokenEnv, SessionDir: t.TempDir(), Worktree: "/w", Repo: "/r"}
				switch variant {
				case "resume":
					l.Resume, l.AgentSession = true, "019a0000-0000-7000-8000-000000000000"
				case "pr-checkout":
					l.PRCheckout = true
				}
				c, err := Codex{}.Command(l)
				if err != nil {
					t.Fatal(err)
				}
				if !hasConfig(c.Args, preApproval) {
					t.Errorf("%s/%s/%s: poimo's MCP server is not pre-approved (-c %s): %q", purpose, mode, variant, preApproval, c.Args)
				}
				if !hasConfig(c.Args, `approval_policy="never"`) {
					t.Errorf("%s/%s/%s: approval_policy is no longer never: %q", purpose, mode, variant, c.Args)
				}
				for _, a := range c.Args {
					if strings.HasPrefix(a, "mcp_servers."+MCPServerName+".tools.") {
						t.Errorf("%s/%s/%s: a per-tool approval instead of the server-wide one: %q", purpose, mode, variant, a)
					}
				}
			}
		}
	}
}

// Claude Code's init event says how each MCP server came up. Only collie's server counts, and only a status that
// says it will not come up (needs-auth, failed) makes the session unusable.
func TestClaudeObserveMCPNeedsAuth(t *testing.T) {
	line := func(name, status string) string {
		return `{"type":"system","subtype":"init","session_id":"s","tools":[],"mcp_servers":[{"name":"` + name + `","status":"` + status + `","source":"dynamic"}]}`
	}
	for _, tc := range []struct{ line, want string }{
		{line("poimo_agent", "needs-auth"), "collie MCP unavailable in the session: needs auth"},
		{line("poimo_agent", "failed"), "collie MCP unavailable in the session: failed"},
		{line("poimo_agent", "connected"), ""},
		{line("poimo_agent", "pending"), ""},
		{line("collie", "needs-auth"), ""}, // the person's own server, not this session's
		{`{"type":"system","subtype":"init","session_id":"s"}`, ""},
		{`{"type":"assistant","message":{"content":[{"type":"text","text":"\"subtype\":\"init\" poimo_agent needs-auth"}]}}`, ""},
	} {
		var o Observed
		Claude{}.Observe(tc.line, &o)
		if o.MCPUnavailable != tc.want {
			t.Errorf("Observe(%s) = %q, want %q", tc.line, o.MCPUnavailable, tc.want)
		}
	}
	// The first verdict stays.
	o := Observed{MCPUnavailable: "collie MCP unavailable in the session: needs auth"}
	Claude{}.Observe(line("poimo_agent", "failed"), &o)
	if o.MCPUnavailable != "collie MCP unavailable in the session: needs auth" {
		t.Errorf("a later init event replaced the reason: %q", o.MCPUnavailable)
	}
}

// collie goal 232: a code session merges the PR collie hands it, which Claude Code's auto mode refuses unless a rule
// allows it. No other session gets the rule: a reviewer, a research or a QA session never merges.
func TestOnlyACodeSessionMayMergeAPullRequest(t *testing.T) {
	for _, purpose := range []string{"code", "research", "qa-browser", "reviewer", "coordinator", "loop"} {
		dir := t.TempDir()
		_, err := Claude{}.Command(Launch{Prompt: "p", MCPURL: "https://x/mcp", PermissionMode: "auto", Purpose: purpose,
			TokenEnv: TokenEnv, SessionDir: dir, Name: "n", AgentSession: "f0c15113-e42f-4e40-bd4f-396fa5f3124e", QA: qaLaunchFor(purpose)})
		if err != nil {
			t.Fatal(err)
		}
		var settings struct {
			Hooks       map[string]any `json:"hooks"`
			Permissions struct {
				Allow []string `json:"allow"`
			} `json:"permissions"`
		}
		b, err := os.ReadFile(filepath.Join(dir, "settings.json"))
		if err != nil || json.Unmarshal(b, &settings) != nil {
			t.Fatalf("%s: settings.json %q: %v", purpose, b, err)
		}
		merges := slices.Contains(settings.Permissions.Allow, "Bash(gh pr merge *)") && slices.Contains(settings.Permissions.Allow, "Bash(gh stack merge *)")
		if merges != (purpose == "code") || (purpose != "code" && len(settings.Permissions.Allow) > 0) {
			t.Errorf("%s: allow %q", purpose, settings.Permissions.Allow)
		}
		if purpose == "code" && len(settings.Hooks) == 0 {
			t.Errorf("code: the idle hooks are gone: %s", b)
		}
	}
}

// qaLaunchFor is what a QA session's launch needs, nil for any other purpose.
func qaLaunchFor(purpose string) *QALaunch {
	if purpose != "qa-browser" {
		return nil
	}
	return &QALaunch{Program: "poimo-agent", Node: "node", MCPServer: "cli.js", Executable: "chrome", Shots: "/work"}
}
