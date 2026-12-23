package transcript

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// parseLines runs a fresh Grok adapter over lines and returns the events as collie receives them.
func parseLines(t *testing.T, lines ...string) []map[string]any {
	t.Helper()
	a := NewGrok()
	var out []map[string]any
	for _, l := range lines {
		for _, e := range a.Parse([]byte(l)) {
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

func TestGrokAdapterSkipsGarbage(t *testing.T) {
	got := parseLines(t, "", "Hooks loaded with 11 errors. See /hooks or grok inspect.", "Error: Not signed in", "{not json",
		`{"type":"system","subtype":"init","session_id":"s"}`, `{"type":"something_new"}`, `{"no":"type"}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"inputTokens":3}}`,
		`{"type":"thinking","subtype":"completed"}`)
	if len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

// A thinking block is one event at the time of its first token, also when Grok never says it completed: the next event
// that is not a thinking one sends it, the final result included. A line that is not JSON does not.
func TestGrokAdapterJoinsThinking(t *testing.T) {
	got := parseLines(t,
		`{"type":"thinking","subtype":"delta","text":"The","timestamp_ms":1797611706055}`,
		`{"type":"thinking","subtype":"delta","text":" plan","timestamp_ms":1797611706065}`,
		"Error: a line Grok printed",
		`{"type":"thinking","subtype":"delta","text":" works.","timestamp_ms":1797611706070}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"done"}`,
	)
	want := []map[string]any{{"v": 1.0, "ts": "2026-12-18T16:35:06.055Z", "type": "thinking", "text": "The plan works."}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := parseLines(t, `{"type":"thinking","subtype":"delta","text":"  "}`, `{"type":"thinking","subtype":"completed"}`); len(got) != 0 {
		t.Fatalf("an empty block: %v", got)
	}
}

func TestGrokAdapterReadsResults(t *testing.T) {
	call := func(id, kind, result string) string {
		return `{"type":"tool_call","subtype":"completed","call_id":"` + id + `","tool_call":{"` + kind + `":{"args":{},"result":` + result + `},"startedAtMs":"1"},"timestamp_ms":1797611706055}`
	}
	for _, c := range []struct {
		name, line, output string
		isError            bool
	}{
		{"a read", call("1", "readToolCall", `{"success":{"content":"hello\n","totalLines":1}}`), "hello\n", false},
		{"a command that worked", call("2", "shellToolCall", `{"success":{"command":"ls","exitCode":0,"stdout":"a\n","stderr":""}}`), "a\n", false},
		{"a refused command", call("9", "shellToolCall", `{"spawnError":{"command":"git push","error":"No one can approve this action."}}`), "The command did not run: No one can approve this action.", true},
		{"a command that failed", call("3", "shellToolCall", `{"failure":{"command":"cat x","exitCode":1,"stdout":"cat: x: No such file\n"}}`), "cat: x: No such file\n", true},
		{"a success with another exit code", call("4", "shellToolCall", `{"success":{"exitCode":2,"stdout":"","stderr":"boom"}}`), "boom", true},
		{"an MCP tool", call("5", "function", `{"success":{"type":"MCP","tool_name":"get_task","server_name":"poimo_agent","output":{"OkayOutput":"x"}}}`), "x", false},
		{"an MCP tool not found", call("6", "function", `{"error":{"error":"tool_execution_failed","message":"Tool not found: poimo_agent__get_task"}}`), "Tool not found: poimo_agent__get_task", true},
		{"a grep", call("7", "grepToolCall", `{"success":{"type":"GrepSearch","stdout":[],"exit_code":0}}`), `{"type":"GrepSearch","stdout":[],"exit_code":0}`, false},
	} {
		got := parseLines(t, c.line)
		if len(got) != 1 || got[0]["type"] != ToolResult || got[0]["output"] != c.output || got[0]["is_error"] != c.isError {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

func TestGrokAdapterReadsCalls(t *testing.T) {
	got := parseLines(t,
		`{"type":"tool_call","subtype":"started","call_id":"a","tool_call":{"shellToolCall":{"args":{"command":"ls"}},"startedAtMs":"1"}}`,
		`{"type":"tool_call","subtype":"started","call_id":"b","tool_call":{"function":{"name":"use_tool","arguments":"{\"tool_name\":\"poimo_agent__claim_task\",\"tool_input\":{\"task_id\":\"1\"}}"},"startedAtMs":"1"}}`,
		`{"type":"tool_call","subtype":"started","call_id":"c","tool_call":{"function":{"name":"odd","arguments":"not json"}}}`,
	)
	var calls []string
	for _, e := range got {
		b, _ := json.Marshal(e["input"])
		calls = append(calls, e["call_id"].(string)+" "+e["name"].(string)+" "+string(b))
	}
	want := `a shell {"command":"ls"}|b use_tool {"tool_input":{"task_id":"1"},"tool_name":"poimo_agent__claim_task"}|c odd "not json"`
	if strings.Join(calls, "|") != want {
		t.Fatalf("got %s", strings.Join(calls, "|"))
	}
}

// testdata/grok.jsonl is what Grok Build 2.0.21 printed in two real sessions (paths changed): a read, a command that
// failed and a call to poimo's MCP server, a line that is not JSON, and two thinking blocks of several tokens. The second
// one's completed was taken out: it is sent with the next event.
func TestGrokAdapterFixture(t *testing.T) {
	got := parseFile(t, "testdata/grok.jsonl", NewGrok())
	const (
		read  = "call-cf5950d6-3e35-449e-8b17-91c5689cbcb3-0\nfc_2bda7f67-b919-9ef1-9c4b-b8a1d3a026ce_0"
		shell = "call-cf5950d6-3e35-449e-8b17-91c5689cbcb3-1\nfc_2bda7f67-b919-9ef1-9c4b-b8a1d3a026ce_1"
		mcp   = "call-b4924d0c-e556-4252-92f1-b1c924653af6-1\nfc_ad00036e-0717-9644-8c17-55577c6f269f_0"
	)
	want := []map[string]any{
		// The prompt has no time of its own, nor anything before it: it is when it was read.
		{"v": 1.0, "type": "user_message", "text": "Think briefly, then: 1) read notes.txt, 2) run the shell command 'cat missing-file.txt', 3) reply with one sentence summarizing both results."},
		{"v": 1.0, "ts": "2026-12-18T16:35:06.055Z", "type": "thinking", "text": "The user wants me to:\n1. Think briefly\n\nI will read notes.txt and run the shell command."},
		{"v": 1.0, "ts": "2026-12-18T16:35:06.453Z", "type": "assistant_message", "text": "I'll read `notes.txt` and run `cat missing-file.txt`, then summarize both results in one sentence."},
		{"v": 1.0, "ts": "2026-12-18T16:35:06.453Z", "type": "tool_call", "call_id": read, "name": "read", "input": map[string]any{"path": "/repo/notes.txt"}},
		{"v": 1.0, "ts": "2026-12-18T16:35:06.6Z", "type": "tool_call", "call_id": shell, "name": "shell", "input": map[string]any{"command": "cat missing-file.txt", "description": "Read missing-file.txt via cat"}},
		{"v": 1.0, "ts": "2026-12-18T16:35:06.711Z", "type": "tool_result", "call_id": read, "output": "hello from notes\n", "is_error": false},
		{"v": 1.0, "ts": "2026-12-18T16:35:10.03Z", "type": "tool_result", "call_id": shell, "output": "cat: missing-file.txt: No such file or directory\n", "is_error": true},
		{"v": 1.0, "ts": "2026-12-18T16:41:09.458Z", "type": "tool_call", "call_id": mcp, "name": "use_tool", "input": map[string]any{"tool_name": "poimo_agent__list_ready_tasks", "tool_input": map[string]any{}}},
		{"v": 1.0, "ts": "2026-12-18T16:41:09.497Z", "type": "tool_result", "call_id": mcp, "output": `[{"id": 1, "title": "Add hello.txt"}]`, "is_error": false},
		{"v": 1.0, "ts": "2026-12-18T16:35:10.5Z", "type": "thinking", "text": "The user asked me to reply with one sentence summarizing both results."},
		// Grok gives the last message no time: it gets the last one seen.
		{"v": 1.0, "ts": "2026-12-18T16:35:10.722Z", "type": "assistant_message", "text": "`notes.txt` contains \"hello from notes\", and `cat missing-file.txt` failed because that file does not exist."},
	}
	if len(got) != len(want) {
		for _, g := range got {
			t.Logf("%v", g)
		}
		t.Fatalf("got %d events, want %d", len(got), len(want))
	}
	if ts, _ := got[0]["ts"].(string); ts == "" {
		t.Errorf("the prompt has no time: %v", got[0])
	}
	delete(got[0], "ts")
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("event %d:\n got %v\nwant %v", i, got[i], want[i])
		}
	}
}
