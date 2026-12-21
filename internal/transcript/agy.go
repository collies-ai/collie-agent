package transcript

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Agy reads what Antigravity's CLI prints with --output-format stream-json, as poimo-agent writes it to the session's
// agent.log: one {"event": …} per line (agy 1.6.1, T4437). agent.log is opened for appending, so a session resumed after
// a restart of poimo-agent goes on in the same file. agy prints no times: each event gets the time it is read.
//
//   - init starts a run (the first one or a resume): the steps of each run are numbered from there;
//   - step_update tells one step of the run, by step_index, as it goes (ACTIVE) and once it ended (DONE or ERROR):
//     an agent_response streams its text in text_delta, sent as one assistant message when the step is done; a tool
//     step names its tool and parameters (the call, at its first update) and, once done, its output or its error
//     (the result). user_input steps carry no text, and the prompt is not in the stream;
//   - result is the end of the run, which the shipper's lifecycle events already tell. Usage is not read.
//
// Lines that are not JSON (what agy prints on stderr) and other events are skipped.
type Agy struct {
	run    int
	text   map[int]*strings.Builder // the text of each agent_response step so far
	called map[int]bool             // the tool steps whose call was sent
	done   map[int]bool             // the steps already ended
}

// NewAgy is an Agy adapter for one agent.log.
func NewAgy() Adapter { return &Agy{} }

type agyLine struct {
	Event      string          `json:"event"`
	StepUpdate *agyStep        `json:"step_update"`
	Result     json.RawMessage `json:"result"`
}

type agyStep struct {
	StepIndex int    `json:"step_index"`
	State     string `json:"state"`
	StepType  string `json:"step_type"`
	TextDelta string `json:"text_delta"`
	ToolName  string `json:"tool_name"`
	ToolInfo  *struct {
		Name       string          `json:"name"`
		Parameters json.RawMessage `json:"parameters"`
		Output     json.RawMessage `json:"output"`
		Error      *agyError       `json:"error"` // agy 1.6.1 puts a tool's error here
	} `json:"tool_info"`
	Error *agyError `json:"error"`
}

type agyError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Parse turns one line of agent.log into events.
func (a *Agy) Parse(line []byte) []Event {
	var l agyLine
	if len(line) == 0 || line[0] != '{' || json.Unmarshal(line, &l) != nil {
		return nil
	}
	switch l.Event {
	case "init":
		a.run++
		a.text, a.called, a.done = map[int]*strings.Builder{}, map[int]bool{}, map[int]bool{}
	case "step_update":
		if l.StepUpdate != nil {
			return a.step(*l.StepUpdate)
		}
	}
	return nil
}

func (a *Agy) step(s agyStep) []Event {
	if a.text == nil { // a log that starts without its init
		a.run++
		a.text, a.called, a.done = map[int]*strings.Builder{}, map[int]bool{}, map[int]bool{}
	}
	if a.done[s.StepIndex] {
		return nil
	}
	ended := s.State == "DONE" || s.State == "ERROR"
	switch s.StepType {
	case "agent_response":
		b := a.text[s.StepIndex]
		if b == nil {
			b = &strings.Builder{}
			a.text[s.StepIndex] = b
		}
		b.WriteString(s.TextDelta)
		if !ended {
			return nil
		}
		a.done[s.StepIndex] = true
		text := b.String()
		delete(a.text, s.StepIndex)
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return []Event{NewEvent(AssistantMessage, time.Time{}, map[string]any{"text": text})}
	case "tool":
		var out []Event
		id := fmt.Sprintf("%d.%d", a.run, s.StepIndex)
		if !a.called[s.StepIndex] {
			a.called[s.StepIndex] = true
			name, input := s.ToolName, any(nil)
			if s.ToolInfo != nil {
				if s.ToolInfo.Name != "" {
					name = s.ToolInfo.Name
				}
				input = agyValue(s.ToolInfo.Parameters)
			}
			out = append(out, NewEvent(ToolCall, time.Time{}, map[string]any{"call_id": id, "name": agyToolName(name, input), "input": input}))
		}
		if !ended {
			return out
		}
		a.done[s.StepIndex] = true
		output, isError := "", s.State == "ERROR"
		if s.ToolInfo != nil && len(s.ToolInfo.Output) > 0 {
			output = agyText(s.ToolInfo.Output)
		}
		for _, e := range []*agyError{s.Error, toolError(s)} {
			if e != nil {
				isError = true
				if output == "" {
					output = e.Message
				}
			}
		}
		if code, ok := agyExitCode(output); ok && code != 0 {
			isError = true
		}
		return append(out, NewEvent(ToolResult, time.Time{}, map[string]any{"call_id": id, "output": output, "is_error": isError}))
	}
	return nil
}

func toolError(s agyStep) *agyError {
	if s.ToolInfo == nil {
		return nil
	}
	return s.ToolInfo.Error
}

// agyToolName is the tool's name, and for an MCP call (call_mcp_tool) the server's tool it calls, as mcp__server__tool.
func agyToolName(name string, input any) string {
	if name != "call_mcp_tool" {
		return name
	}
	m, _ := input.(map[string]any)
	server, _ := m["ServerName"].(string)
	tool, _ := m["ToolName"].(string)
	if server == "" || tool == "" {
		return name
	}
	return "mcp__" + server + "__" + tool
}

// agyValue is raw as a value: a JSON string that holds JSON is parsed too.
func agyValue(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	if s, ok := v.(string); ok {
		var parsed any
		if t := strings.TrimSpace(s); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
			if json.Unmarshal([]byte(t), &parsed) == nil {
				return parsed
			}
		}
	}
	return v
}

// agyText is an output as text: a string as it is, anything else as JSON.
func agyText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return compactJSON(raw)
}

// agyExitCode reads the exit code a run_command output starts with ("Command exited with code 128.").
func agyExitCode(output string) (int, bool) {
	var code int
	if _, err := fmt.Sscanf(output, "Command exited with code %d.", &code); err != nil {
		return 0, false
	}
	return code, true
}
