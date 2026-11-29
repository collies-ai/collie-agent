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
