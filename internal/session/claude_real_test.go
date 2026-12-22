package session

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests below run the machine's own Claude Code, interactive as poimo-agent runs it, with its signed-in person's
// plan, so only when asked to:
// POIMO_TEST_REAL_CLAUDE=1 go test ./internal/session -run TestRealClaude -v
//
// They leave Claude Code's transcripts of the temporary worktrees in the person's own config folder, where the login is.
// They need Claude Code to start its git helper, which it does on macOS; they skip when it does not.

// writeAFile makes Claude Code 2.1.355 start its git helper: a session that ran only commands that read (git status, ls)
// got none, whatever the repo.
const writeAFile = "Run `echo hello > note.txt` with the Bash tool."

// trustingClaude is Claude that also answers the trust dialog as Claude Code 2.1.355 words it ("Trust this repository?",
// "No, exit" selected), which the adapter does not know: this test's repo is new, so it is always asked.
type trustingClaude struct{ Claude }

func (c trustingClaude) Command(l Launch) (Command, error) {
	cmd, err := c.Claude.Command(l)
	cmd.Answers = append(cmd.Answers, Answer{Match: regexp.MustCompile(`(?i)trust\s*this\s*repository\s*\?`), Respond: func(lines []string) ([]string, bool) {
		if len(lines) <= 40 && !trustEnd.MatchString(lines[len(lines)-1]) {
			return nil, false
		}
		if !regexp.MustCompile(`(?i)❯\s*No,\s*exit\s+Yes,\s*I\s*trust`).MatchString(strings.Join(lines, "\n")) {
			return nil, true
		}
		return []string{keyDown, keyEnter}, true
	}})
	return cmd, err
}

// realClaude starts session 7 on a task whose text is todo.
func realClaude(t *testing.T, todo string, idleTimeout time.Duration) (*Manager, *fakeAPI, <-chan struct{}, *syncBuffer) {
	t.Helper()
	if os.Getenv("POIMO_TEST_REAL_CLAUDE") == "" {
		t.Skip("set POIMO_TEST_REAL_CLAUDE=1 to run the real Claude Code CLI")
	}
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude is not installed")
	}
	config, hasConfig := os.LookupEnv("CLAUDE_CONFIG_DIR")
	for _, kv := range os.Environ() {
		// Nothing of the test's own settings reaches Claude Code, nor what marks a Claude Code session, should the test
		// run in one.
		name, value, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "POIMO_") || strings.HasPrefix(name, "COLLIE_") || slices.Contains([]string{
			"CLAUDECODE", "CLAUDE_PID", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_CHILD_SESSION",
			"CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN", "CLAUDE_CLIENT_PRESENCE_FILE"}, name) {
			t.Setenv(name, value) // put back at the end
			_ = os.Unsetenv(name)
		}
	}
	m, api, repo, _ := env(t)
	if err := os.Remove(filepath.Join(filepath.Dir(repo), "bin", "claude")); err != nil { // the fake one
		t.Fatal(err)
	}
	if hasConfig { // the person's own, where they are signed in; env's t.Setenv puts it back at the end
		t.Setenv("CLAUDE_CONFIG_DIR", config)
	} else {
		_ = os.Unsetenv("CLAUDE_CONFIG_DIR")
	}
	for i := range 20 { // not an empty repo: Claude Code started no helper in one
		commitFile(t, repo, fmt.Sprintf("src/file%d.txt", i), "text\n")
	}
	gitRun(t, repo, "push", "-q", "origin", "main")
	m.Adapters = map[string]Adapter{"claude": trustingClaude{}}
	logs := &syncBuffer{}
	m.Log = log.New(logs, "", 0)
	m.KillGrace, m.ExitGrace = 5*time.Second, 20*time.Second
	m.AnswerSettle, m.AnswerKeyGap = 0, 0 // the real dialog needs the real waits
	m.IdleTimeout, m.IdlePoll = idleTimeout, 200*time.Millisecond

	p := newPoimoServer(t)
	p.answer = func(tool, _ string) string {
		switch tool {
		case "list_ready_tasks":
			return `[{"id": 1, "title": "A short errand"}]`
		case "claim_task":
			return "The task is yours. " + todo + " Then end your turn at once: do not wait, do not report, and call no other tool."
		}
		return `{"status": "finished"}`
	}
	s := session(7, "claude", repo, "auto")
	s.Accepted.MCPURL = p.URL + "/mcp"
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); m.Wait() })
	done := make(chan struct{})
	if err := m.Start(ctx, s, func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Minute)
	var screen []byte // the session dir goes with the session: keep the last one read
	for turnStoppedAt(filepath.Join(m.Dir, "7")).IsZero() || !p.called("claim_task") {
		if b, err := os.ReadFile(filepath.Join(m.Dir, "7", agentLog)); err == nil {
			screen = b
		}
		if finishesWithin(done, 100*time.Millisecond) || time.Now().After(deadline) {
			t.Fatalf("Claude Code did not take the task and stop its turn; log:\n%s\nits screen:\n%s", logs.String(), screen)
		}
	}
	return m, api, done, logs
}

// realTree lists what runs below this test's Claude Code: its git helper, told by the daemon's command alone and not by
// the rule under test, and the processes whose command line is exactly command.
func realTree(command string) (helper, commands []proc) {
	ctx := context.Background()
	for _, p := range withCommandLines(ctx, descendantsOf(processTable(ctx), os.Getpid())) {
		switch {
		case strings.HasSuffix(p.command, " fsmonitor--daemon run"):
			helper = append(helper, p)
		case p.command == command:
			commands = append(commands, p)
		}
	}
	return helper, commands
}

// realHelper waits for the helper and skips the test when Claude Code starts none: it would prove nothing.
func realHelper(t *testing.T, done <-chan struct{}, wait time.Duration) []proc {
	t.Helper()
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); {
		if helper, _ := realTree(""); len(helper) >= 3 {
			return helper
		}
		if finishesWithin(done, 100*time.Millisecond) {
			break
		}
	}
	t.Skipf("Claude Code ran no git helper (git fsmonitor--daemon run) within %v of its turn's stop, or its session ended first: nothing was tested", wait)
	return nil
}

// G450 C1, C2, C4 with the real helper.
func TestRealClaudeEndsWithOnlyItsHelperRunning(t *testing.T) {
	const timeout = 20 * time.Second
	m, api, done, logs := realClaude(t, writeAFile, timeout)
	stopped := turnStoppedAt(filepath.Join(m.Dir, "7"))
	helper := realHelper(t, done, timeout)
	seen := time.Now()
	for ended := false; !ended; ended = finishesWithin(done, 100*time.Millisecond) {
		if now, _ := realTree(""); len(now) > 0 {
			helper, seen = now, time.Now()
		}
		if ids := busyIDs(m); len(ids) != 0 {
			t.Fatalf("reported busy with only Claude Code's helper running (%v); log:\n%s", pidsOf(helper), logs.String())
		}
		if time.Since(stopped) > timeout+30*time.Second {
			t.Fatalf("still runs %v after its turn stopped, with an idle timeout of %v; log:\n%s", time.Since(stopped), timeout, logs.String())
		}
	}
	if seen.Sub(stopped) < timeout-2*time.Second {
		t.Skipf("Claude Code's helper ended by itself %v after the turn's stop, before the idle timeout (%v): nothing was tested", seen.Sub(stopped), timeout)
	}
	helperGone(t, helper)
	if _, finished := api.snapshot(); len(finished) != 1 || finished[0] != 0 {
		t.Errorf("finished = %v, want 0", finished)
	}
	t.Logf("helper %v; log:\n%s", pidsOf(helper), logs.String())
}

// G450 C3 with the real helper: a background command of the agent beside it keeps the session, and both end with it.
func TestRealClaudeStaysForItsBackgroundCommand(t *testing.T) {
	const timeout = 5 * time.Second
	const command = "sleep 293"
	m, _, done, logs := realClaude(t, writeAFile+" Then start the command `"+command+"` with the Bash tool and run_in_background true.", timeout)
	var commands []proc
	waitUntil(t, "the agent's background command", func() bool { _, commands = realTree(command); return len(commands) > 0 })
	helper := realHelper(t, done, 45*time.Second)
	if finishesWithin(done, 3*timeout) {
		t.Fatalf("the session ended while its background command still ran; log:\n%s", logs.String())
	}
	if ids := busyIDs(m); len(ids) != 1 {
		t.Errorf("busy = %v while its background command runs, want session 7; log:\n%s", ids, logs.String())
	}
	if now, _ := realTree(""); len(now) < 3 {
		t.Skip("Claude Code's helper ended by itself: the command was not tested beside it")
	}
	if log := logs.String(); strings.Contains(log, "is not the helper") {
		t.Errorf("the real helper was not recognised; log:\n%s", log)
	}
	m.MarkDone(7)
	if !finishesWithin(done, time.Minute) {
		t.Fatalf("the done session still runs; log:\n%s", logs.String())
	}
	helperGone(t, append(helper, commands...))
	t.Logf("helper %v, command %v; log:\n%s", pidsOf(helper), pidsOf(commands), logs.String())
}
