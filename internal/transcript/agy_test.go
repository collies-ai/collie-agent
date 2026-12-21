package transcript

import (
	"encoding/json"
	"testing"
)

// Lines agy 1.6.1 printed with --output-format stream-json in a real session (TestRealAgyWorksATaskLimitedToPoimosServer).
var agyLog = []string{
	`warning: --mode auto is not available; continuing in the default mode`,
	`{"event":"init","conversation_id":"dab3","init":{"cwd":"/w","tools":["call_mcp_tool","run_command"],"permission_mode":"request-review"}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":0,"state":"DONE","step_type":"user_input"}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"I'll list "}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"the tasks."}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":1,"state":"DONE","step_type":"agent_response","duration_seconds":9.88,"usage":{"input_tokens":13718,"output_tokens":963}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"read_file","tool_info":{"name":"read_file","parameters":{"Path":"/h/.gemini/antigravity-cli/mcp/poimo_agent/instructions.md"}}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"read_file","duration_seconds":2.87,"tool_info":{"name":"read_file","parameters":{"Path":"/h/.gemini/antigravity-cli/mcp/poimo_agent/instructions.md"},"error":{"type":"TOOL_ERROR","message":"file does not exist"}}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":9,"state":"ACTIVE","step_type":"tool","tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":{"Arguments":{},"ServerName":"poimo_agent","ToolName":"list_ready_tasks"}}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":9,"state":"DONE","step_type":"tool","tool_name":"call_mcp_tool","duration_seconds":0.6,"tool_info":{"name":"call_mcp_tool","parameters":{"Arguments":{},"ServerName":"poimo_agent","ToolName":"list_ready_tasks"},"output":"[{\"id\": 1, \"title\": \"Add hello.txt\"}]"}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":7,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"git status"}}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":7,"state":"DONE","step_type":"tool","tool_name":"run_command","duration_seconds":1.98,"tool_info":{"name":"run_command","parameters":{"CommandLine":"git status"},"output":"Command exited with code 128.\n\nCommand output:\nfatal: unable to access '/h/.gitconfig': Operation not permitted\r\n"}}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":16,"state":"DONE","step_type":"tool","tool_name":"write_file","duration_seconds":0.08,"tool_info":{"name":"write_file","parameters":{"Path":"/w/hello.txt"}}}}`,
	`{"event":"result","result":{"conversation_id":"dab3","status":"SUCCESS","response":"Done.","duration_seconds":80.1,"num_turns":12,"usage":{"input_tokens":1,"output_tokens":2}}}`,
	// A resume: its steps are numbered again from 0.
	`{"event":"init","conversation_id":"dab3","init":{"cwd":"/w","tools":[],"permission_mode":"request-review"}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"Going on."}}`,
	`{"event":"step_update","step_update":{"conversation_id":"dab3","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"repeated"}}`,
}

func TestAgyTranscript(t *testing.T) {
	a := NewAgy()
	var got []Event
	for _, l := range agyLog {
		got = append(got, a.Parse([]byte(l))...)
	}
	want := []map[string]any{
		{"type": AssistantMessage, "text": "I'll list the tasks."},
		{"type": ToolCall, "call_id": "1.2", "name": "read_file", "input": map[string]any{"Path": "/h/.gemini/antigravity-cli/mcp/poimo_agent/instructions.md"}},
		{"type": ToolResult, "call_id": "1.2", "output": "file does not exist", "is_error": true},
		{"type": ToolCall, "call_id": "1.9", "name": "mcp__poimo_agent__list_ready_tasks", "input": map[string]any{"Arguments": map[string]any{}, "ServerName": "poimo_agent", "ToolName": "list_ready_tasks"}},
		{"type": ToolResult, "call_id": "1.9", "output": `[{"id": 1, "title": "Add hello.txt"}]`, "is_error": false},
		{"type": ToolCall, "call_id": "1.7", "name": "run_command", "input": map[string]any{"CommandLine": "git status"}},
		{"type": ToolResult, "call_id": "1.7", "output": "Command exited with code 128.\n\nCommand output:\nfatal: unable to access '/h/.gitconfig': Operation not permitted\r\n", "is_error": true},
		{"type": ToolCall, "call_id": "1.16", "name": "write_file", "input": map[string]any{"Path": "/w/hello.txt"}},
		{"type": ToolResult, "call_id": "1.16", "output": "", "is_error": false},
		{"type": AssistantMessage, "text": "Going on."},
	}
	if len(got) != len(want) {
		b, _ := json.MarshalIndent(got, "", " ")
		t.Fatalf("%d events, want %d:\n%s", len(got), len(want), b)
	}
	for i, w := range want {
		g, _ := json.Marshal(got[i])
		var m map[string]any
		_ = json.Unmarshal(g, &m)
		if m["v"] != float64(Version) || m["ts"] == "" {
			t.Errorf("event %d: %s", i, g)
		}
		ws, _ := json.Marshal(w)
		var wm map[string]any
		_ = json.Unmarshal(ws, &wm)
		for k, v := range wm {
			a, _ := json.Marshal(m[k])
			b, _ := json.Marshal(v)
			if string(a) != string(b) {
				t.Errorf("event %d %s: %s, want %s", i, k, a, b)
			}
		}
	}
}
