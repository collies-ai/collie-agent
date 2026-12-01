package transcript

import (
	"bufio"
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// parseFile runs an adapter over every line of a file and returns the events as their JSON form decoded again (what
// collie receives).
func parseFile(t *testing.T, path string, a Adapter) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		for _, e := range a.Parse(sc.Bytes()) {
			b, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			out = append(out, m)
		}
	}
	return out
}

func TestClaudeAdapterFixture(t *testing.T) {
	got := parseFile(t, "testdata/claude.jsonl", NewClaude())
	want := []map[string]any{
		{"v": 1.0, "ts": "2026-12-01T17:00:01Z", "type": "user_message", "text": "Fix the login bug"},
		{"v": 1.0, "ts": "2026-12-01T17:00:02Z", "type": "thinking", "text": "The bug is in auth.go"},
		{"v": 1.0, "ts": "2026-12-01T17:00:02Z", "type": "usage", "message_id": "msg_1", "input_tokens": 10.0, "output_tokens": 5.0, "cache_read_tokens": 1000.0, "cache_creation_tokens": 100.0},
		{"v": 1.0, "ts": "2026-12-01T17:00:02.1Z", "type": "assistant_message", "text": "Let me look at auth.go."},
		{"v": 1.0, "ts": "2026-12-01T17:00:02.2Z", "type": "tool_call", "call_id": "toolu_1", "name": "Read", "input": map[string]any{"file_path": "/repo/auth.go"}},
		// The same message's usage grew: sent again, the last one of a message_id is its usage.
		{"v": 1.0, "ts": "2026-12-01T17:00:02.2Z", "type": "usage", "message_id": "msg_1", "input_tokens": 10.0, "output_tokens": 42.0, "cache_read_tokens": 1000.0, "cache_creation_tokens": 100.0},
		{"v": 1.0, "ts": "2026-12-01T17:00:03Z", "type": "tool_result", "call_id": "toolu_1", "output": "package auth\n", "is_error": false},
		// Redacted thinking (only a signature) is skipped.
		{"v": 1.0, "ts": "2026-12-01T17:00:04Z", "type": "tool_call", "call_id": "toolu_2", "name": "Bash", "input": map[string]any{"command": "go test ./..."}},
		{"v": 1.0, "ts": "2026-12-01T17:00:04Z", "type": "usage", "message_id": "msg_2", "input_tokens": 3.0, "output_tokens": 20.0, "cache_read_tokens": 1100.0, "cache_creation_tokens": 0.0},
		{"v": 1.0, "ts": "2026-12-01T17:00:05Z", "type": "tool_result", "call_id": "toolu_2", "output": "FAIL auth\nexit status 1", "is_error": true},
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

func TestClaudeAdapterSkipsGarbage(t *testing.T) {
	a := NewClaude()
	for _, line := range []string{"", "not json", `{"type":"summary","summary":"x"}`, `{"type":"assistant"}`} {
		if ev := a.Parse([]byte(line)); len(ev) != 0 {
			t.Errorf("%q: got %v", line, ev)
		}
	}
}
