package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests below run the machine's own Claude Code, interactive as poimo-agent runs it, with its signed-in person's
// plan, so only when asked to:
// POIMO_TEST_REAL_CLAUDE=1 go test ./internal/session -run TestRealClaude -v
//
// TestRealClaudeStartsInARepoItNeverOpened needs no sign-in and touches nothing of the person's: its config folder, home,
// API and MCP server are its own. The others leave Claude Code's transcripts of the temporary worktrees in the person's own config folder, where the login is.
// The others need Claude Code to start its git helper, which it does on macOS; they skip when it does not.

// writeAFile makes Claude Code 2.1.355 start its git helper: a session that ran only commands that read (git status, ls)
// got none, whatever the repo.
const writeAFile = "Run `echo hello > note.txt` with the Bash tool."

// cleanClaudeEnv keeps the test's own settings, and what marks a Claude Code session should the test run in one, from
// reaching Claude Code. They are put back at the end.
func cleanClaudeEnv(t *testing.T, more ...string) {
	t.Helper()
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "POIMO_") || strings.HasPrefix(name, "COLLIE_") || slices.ContainsFunc(more, func(p string) bool { return strings.HasPrefix(name, p) }) ||
			slices.Contains([]string{
				"CLAUDECODE", "CLAUDE_PID", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_CHILD_SESSION",
				"CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN", "CLAUDE_CLIENT_PRESENCE_FILE"}, name) {
			t.Setenv(name, value)
			_ = os.Unsetenv(name)
		}
	}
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
	cleanClaudeEnv(t)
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
	m.Adapters = map[string]Adapter{"claude": Claude{}}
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

// fakeAnthropic stands in for the API: the model looks for poimo's claim_task (Claude Code
// defers the MCP tools), calls it, and gives a word for every other answer.
func fakeAnthropic(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/messages") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}")
			return
		}
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.Unmarshal(body, &req)
		const claim = "mcp__" + MCPServerName + "__claim_task"
		tool, input := "", map[string]any{}
		switch b := string(body); {
		case !strings.Contains(b, `"name":"Bash"`), strings.Contains(b, `"tool_use_id":"use_`+claim+`"`): // not the session's turn, or done
		case strings.Contains(b, `"name":"ToolSearch"`) && !strings.Contains(b, `"tool_use_id":"use_ToolSearch"`):
			tool, input = "ToolSearch", map[string]any{"query": "select:" + claim, "max_results": 1}
		default:
			tool, input = claim, map[string]any{"task_id": "1"}
		}
		block, start, delta, stop := map[string]any{"type": "text", "text": "ok"}, map[string]any{"type": "text", "text": ""}, map[string]any{"type": "text_delta", "text": "ok"}, "end_turn"
		if tool != "" {
			args, _ := json.Marshal(input)
			block = map[string]any{"type": "tool_use", "id": "use_" + tool, "name": tool, "input": input}
			start = map[string]any{"type": "tool_use", "id": "use_" + tool, "name": tool, "input": map[string]any{}}
			delta, stop = map[string]any{"type": "input_json_delta", "partial_json": string(args)}, "tool_use"
		}
		message := map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": req.Model, "content": []any{block},
			"stop_reason": stop, "stop_sequence": nil, "usage": map[string]int{"input_tokens": 1, "output_tokens": 1}}
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(message)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		message["content"], message["stop_reason"] = []any{}, nil
		for _, e := range []map[string]any{
			{"type": "message_start", "message": message},
			{"type": "content_block_start", "index": 0, "content_block": start},
			{"type": "content_block_delta", "index": 0, "delta": delta},
			{"type": "content_block_stop", "index": 0},
			{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 1}},
			{"type": "message_stop"},
		} {
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], b)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// offlineClaude is a manager that runs the machine's own Claude Code with no sign-in: its config folder, home and API are
// the test's. approved says that Claude Code already knows the made-up API key and does not ask about it.
func offlineClaude(t *testing.T, approved bool) (m *Manager, api *fakeAPI, repo, config, version string) {
	t.Helper()
	if os.Getenv("POIMO_TEST_REAL_CLAUDE") == "" {
		t.Skip("set POIMO_TEST_REAL_CLAUDE=1 to run the real Claude Code CLI")
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not installed")
	}
	if claude, err = filepath.EvalSymlinks(claude); err != nil { // its launcher may look for it in the home folder
		t.Fatal(err)
	}
	cleanClaudeEnv(t, "CLAUDE", "ANTHROPIC_")
	m, api, repo, _ = env(t)
	m.LookPath = func(string) (string, error) { return claude, nil }
	base := filepath.Dir(repo)
	config = filepath.Join(base, "claude-config")
	home := filepath.Join(base, "home")
	for _, d := range []string{config, home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const key = "not-a-key-0123456789" // 20 characters: Claude Code remembers a key by its last 20
	keys := map[string][]string{"approved": {}, "rejected": {}}
	if approved {
		keys["approved"] = []string{key}
	}
	b, _ := json.Marshal(map[string]any{"hasCompletedOnboarding": true, "theme": "dark", "customApiKeyResponses": keys})
	if err := os.WriteFile(filepath.Join(config, ".claude.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	// Auto mode has the API check a call that no rule allows, which the stand-in cannot: poimo's own tools are allowed here.
	allow, _ := json.Marshal(map[string]any{"permissions": map[string]any{"allow": []string{"mcp__" + MCPServerName}}})
	if err := os.WriteFile(filepath.Join(config, "settings.json"), allow, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("ANTHROPIC_API_KEY", key)
	t.Setenv("ANTHROPIC_BASE_URL", fakeAnthropic(t).URL)
	t.Setenv("DISABLE_AUTOUPDATER", "1")
	v, _ := exec.Command(claude, "--version").Output()
	m.KillGrace = 5 * time.Second
	m.AnswerSettle, m.AnswerKeyGap = 0, 0 // the real dialog needs the real waits
	return m, api, repo, config, strings.TrimSpace(string(v))
}

// G526 C1: in a repo Claude Code never opened, the session answers the trust question by itself and claims its task.
func TestRealClaudeStartsInARepoItNeverOpened(t *testing.T) {
	m, _, repo, config, version := offlineClaude(t, true)
	logs := &syncBuffer{}
	m.Log = log.New(logs, "", 0)
	p := newPoimoServer(t)
	s := session(7, "claude", repo, "auto")
	s.Accepted.MCPURL = p.URL + "/mcp"
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); m.Wait() })
	done := make(chan struct{})
	begun := time.Now()
	if err := m.Start(ctx, s, func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	var screen []byte
	for !p.called("claim_task") {
		if b, err := os.ReadFile(filepath.Join(m.Dir, "7", agentLog)); err == nil {
			screen = b
		}
		if finishesWithin(done, 50*time.Millisecond) || time.Since(begun) > 45*time.Second {
			t.Fatalf("Claude Code %s claimed no task; log:\n%s\nits screen:\n%s", version, logs.String(), screen)
		}
	}
	took := time.Since(begun)
	if !strings.Contains(string(screen), "Trust this repository?") {
		t.Errorf("Claude Code %s did not ask about trust as this test expects; its screen:\n%s", version, screen)
	}
	var saved struct {
		Projects map[string]struct {
			Trusted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	b, _ := os.ReadFile(filepath.Join(config, ".claude.json"))
	if err := json.Unmarshal(b, &saved); err != nil || !saved.Projects[repo].Trusted {
		t.Errorf("the main checkout is not the one trusted (%v): %+v", err, saved.Projects)
	}
	t.Logf("Claude Code %s claimed the task %v after the start; log:\n%s\nits screen:\n%s", version, took.Round(time.Millisecond), logs.String(), screen)
}

// G526 C2 and C3: stopped at a question poimo-agent does not answer (Claude Code's about an API key it finds in the
// environment), the session ends within 3 minutes, with the real waits, and nothing is typed.
func TestRealClaudeStoppedAtAQuestionEnds(t *testing.T) {
	m, api, repo, config, version := offlineClaude(t, false)
	logs := &syncBuffer{}
	m.Log = log.New(logs, "", 0)
	done := make(chan struct{})
	begun := time.Now()
	if err := m.Start(t.Context(), session(8, "claude", repo, "auto"), func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	if !finishesWithin(done, 3*time.Minute) {
		t.Fatalf("Claude Code %s still runs after 3 minutes; log:\n%s", version, logs.String())
	}
	took := time.Since(begun)
	finished, reasons, _, _ := finishedEvents(api)
	if len(finished) != 1 || finished[0] == 0 || api.failures[0] != nil {
		t.Errorf("finished = %v with failure %+v, want a non-zero exit code and none", finished, api.failures)
	}
	if !strings.HasPrefix(reasons[0], "Claude Code stopped at a startup question: ") || !strings.Contains(reasons[0], "API key") || strings.Contains(reasons[0], "0123456789") {
		t.Errorf("reason = %q", reasons[0])
	}
	var saved struct {
		Keys struct {
			Approved, Rejected []string
		} `json:"customApiKeyResponses"`
	}
	b, _ := os.ReadFile(filepath.Join(config, ".claude.json"))
	if err := json.Unmarshal(b, &saved); err != nil || len(saved.Keys.Approved)+len(saved.Keys.Rejected) != 0 {
		t.Errorf("the question was answered (%v): %+v", err, saved.Keys)
	}
	t.Logf("Claude Code %s ended %v after the start, exit code %d, reason %q; log:\n%s", version, took.Round(time.Millisecond), finished[0], reasons[0], logs.String())
}
