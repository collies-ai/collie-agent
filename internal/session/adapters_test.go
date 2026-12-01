package session

import "testing"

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
	if got := argAfter(cmd.Args, "--allowedTools"); got != "mcp__collie" {
		t.Errorf("--allowedTools %q, want mcp__collie", got)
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
