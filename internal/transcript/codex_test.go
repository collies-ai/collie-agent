package transcript

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestCodexAdapterFixture(t *testing.T) {
	got := parseFile(t, "testdata/codex.jsonl", NewCodex())
	want := []map[string]any{
		{"v": 1.0, "ts": "2026-12-01T17:00:00.3Z", "type": "user_message", "text": "Fix the login bug"},
		{"v": 1.0, "ts": "2026-12-01T17:00:01Z", "type": "thinking", "text": "**Looking at auth**"},
		{"v": 1.0, "ts": "2026-12-01T17:00:02Z", "type": "tool_call", "call_id": "call_1", "name": "shell",
			"input": map[string]any{"command": []any{"bash", "-lc", "go test ./..."}, "workdir": "/repo"}},
		{"v": 1.0, "ts": "2026-12-01T17:00:03Z", "type": "tool_result", "call_id": "call_1", "output": "FAIL auth\n", "is_error": true},
		{"v": 1.0, "ts": "2026-12-01T17:00:03.5Z", "type": "tool_call", "call_id": "call_2", "name": "apply_patch",
			"input": "*** Begin Patch\n*** Update File: auth.go\n*** End Patch"},
		{"v": 1.0, "ts": "2026-12-01T17:00:03.6Z", "type": "tool_result", "call_id": "call_2", "output": "Success. Updated the following files:\nM auth.go\n", "is_error": false},
		{"v": 1.0, "ts": "2026-12-01T17:00:03.7Z", "type": "tool_result", "call_id": "call_3", "output": "denied", "is_error": true},
		{"v": 1.0, "ts": "2026-12-01T17:00:03.8Z", "type": "tool_call", "call_id": "call_4", "name": "exec_command", "input": map[string]any{"cmd": "make test"}},
		// Current rollouts: a list of content items whose text is {output, exit_code}.
		{"v": 1.0, "ts": "2026-12-01T17:00:03.9Z", "type": "tool_result", "call_id": "call_4", "output": "boom\n", "is_error": true},
		{"v": 1.0, "ts": "2026-12-01T17:00:03.905Z", "type": "tool_call", "call_id": "call_5", "name": "write_stdin", "input": map[string]any{"session_id": 1.0}},
		{"v": 1.0, "ts": "2026-12-01T17:00:03.91Z", "type": "tool_result", "call_id": "call_5", "output": "ok\n", "is_error": false},
		{"v": 1.0, "ts": "2026-12-01T17:00:03.92Z", "type": "tool_result", "call_id": "call_4", "output": "Exit code: 1\nWall time: 0.2 seconds\nOutput:\nnope\n", "is_error": true},
		// Not a shell call: its text is kept whole, and only its own success says whether it failed.
		{"v": 1.0, "ts": "2026-12-01T17:00:03.93Z", "type": "tool_call", "call_id": "call_7", "name": "mcp__collie_agent__get_goal", "input": map[string]any{}},
		{"v": 1.0, "ts": "2026-12-01T17:00:03.94Z", "type": "tool_result", "call_id": "call_7", "output": "{\"output\":\"ready\",\"record_id\":42}", "is_error": false},
		{"v": 1.0, "ts": "2026-12-01T17:00:03.95Z", "type": "tool_result", "call_id": "call_7", "output": "Exit code: 3 is what the tool documents", "is_error": false},
		// The repeated token_count is sent once; cached input apart.
		{"v": 1.0, "ts": "2026-12-01T17:00:04Z", "type": "usage", "input_tokens": 1000.0, "output_tokens": 300.0, "cache_read_tokens": 200.0, "cache_creation_tokens": 0.0},
		{"v": 1.0, "ts": "2026-12-01T17:00:05Z", "type": "assistant_message", "text": "Fixed the login bug."},
	}
	if len(got) != len(want) {
		for _, g := range got {
			t.Logf("%v", g)
		}
		t.Fatalf("got %d events, want %d", len(got), len(want))
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("event %d:\n got %v\nwant %v", i, got[i], want[i])
		}
	}
}

func TestCodexAdapterReadsOldRollouts(t *testing.T) {
	a := NewCodex()
	if ev := a.Parse([]byte(`{"id":"t1","timestamp":"2025-08-01T10:00:00Z","instructions":null}`)); len(ev) != 0 {
		t.Errorf("session line: %v", ev)
	}
	ev := a.Parse([]byte(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}`))
	if len(ev) != 1 || ev[0]["text"] != "done" || ev[0].Type() != AssistantMessage {
		t.Errorf("bare item: %v", ev)
	}
}

// codexRollout appends rollout lines as Codex writes them: `codex exec resume` appends to the same file.
func codexRollout(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		fmt.Fprintln(f, l)
	}
}

func codexMessage(role, text string) string {
	kind := "input_text"
	if role == "assistant" {
		kind = "output_text"
	}
	return fmt.Sprintf(`{"timestamp":"2026-12-01T17:00:00Z","type":"response_item","payload":{"type":"message","role":%q,"content":[{"type":%q,"text":%q}]}}`, role, kind, text)
}

func TestCodexResumeMidTranscriptShipsEveryEventOnce(t *testing.T) {
	fc := &fakeCollie{fail: map[int]int{}, store: map[int]bool{}}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "rollout-2026-12-01T17-00-00-t1.jsonl")
	codexRollout(t, path, `{"timestamp":"2026-12-01T17:00:00Z","type":"session_meta","payload":{"id":"t1"}}`,
		codexMessage("user", "msg 1"), codexMessage("assistant", "msg 2"))

	s := newShipper(t, srv, dir, path)
	s.NewAdapter = NewCodex
	s.Start(Started)
	waitFor(t, "the first messages", func() bool { return len(fc.events()) >= 3 })
	codexRollout(t, path, codexMessage("assistant", "msg 3"))
	// A graceful shutdown suspends it; the last thing Codex wrote is half a line.
	s.Close(Suspended, 2*time.Second)
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	half := codexMessage("user", "msg 4")
	fmt.Fprint(f, half[:20])
	f.Close()

	// codex exec resume appends to the same rollout.
	s = newShipper(t, srv, dir, path)
	s.NewAdapter = NewCodex
	s.Start(Resumed)
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	fmt.Fprintln(f, half[20:])
	f.Close()
	codexRollout(t, path, codexMessage("user", "continue"), codexMessage("assistant", "msg 5"))
	s.Close(Finished, 2*time.Second)

	labels := fc.labels()
	for i, e := range fc.events() {
		if e["type"] == AssistantMessage {
			labels[i] = e["text"].(string)
		}
	}
	want := []string{"lifecycle:started", "msg 1", "msg 2", "msg 3", "lifecycle:suspended", "lifecycle:resumed", "msg 4", "continue", "msg 5", "lifecycle:finished"}
	if !equal(labels, want) {
		t.Fatalf("collie holds\n %v\nwant\n %v", labels, want)
	}
}

// A restart between a token_count and its repeat: the adapter is brought back to where it was, so the repeat is not
// sent as a second usage.
func TestCodexUsageIsNotSentAgainAfterARestart(t *testing.T) {
	fc := &fakeCollie{}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "rollout-2026-12-01T17-00-00-t1.jsonl")
	tokens := `{"timestamp":"2026-12-01T17:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1200,"cached_input_tokens":200,"output_tokens":300},"last_token_usage":{"input_tokens":1200,"cached_input_tokens":200,"output_tokens":300}}}}`
	codexRollout(t, path, codexMessage("user", "msg 1"), tokens)

	s := newShipper(t, srv, dir, path)
	s.NewAdapter = NewCodex
	s.Start(Started)
	s.Close(Suspended, 2*time.Second)
	codexRollout(t, path, tokens, codexMessage("assistant", "msg 2"))
	s = newShipper(t, srv, dir, path)
	s.NewAdapter = NewCodex
	s.Start(Resumed)
	s.Close(Finished, 2*time.Second)

	usage := 0
	for _, e := range fc.events() {
		if e["type"] == Usage {
			usage++
		}
	}
	if usage != 1 {
		t.Fatalf("collie got %d usage events, want 1: %v", usage, fc.labels())
	}
}
