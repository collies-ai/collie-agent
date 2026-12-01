package transcript

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Codex reads a Codex rollout, <codex home>/sessions/YYYY/MM/DD/rollout-<time>-<thread>.jsonl: one JSON object per
// line, {timestamp, type, payload}. The rollout is the transcript to follow, not the `codex exec --json` stream:
// it is a file (so a restart of collie-agent picks it up where it left off), it holds the user's prompt (the stream
// does not), and `codex exec resume` appends to the same file, so a resumed session is one transcript.
//
// response_item lines are the conversation (messages, reasoning, function and custom tool calls and their outputs);
// event_msg lines repeat it for the UI and are skipped, except token_count, the usage of each turn. session_meta,
// turn_context and compacted lines are skipped. Rollouts of older Codex versions, where each line is a bare response
// item, are read too.
type Codex struct {
	total string // the last cumulative usage sent: Codex repeats token_count events
	// shell holds the ids of the shell calls seen: only their results are read as shell results (exit codes). The
	// shipper brings an adapter back to where it was after a restart, so a call before the restart is known too.
	shell map[string]bool
}

// NewCodex is a Codex adapter for one rollout.
func NewCodex() Adapter { return &Codex{} }

type codexLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexItem struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     json.RawMessage `json:"input"`
	Action    json.RawMessage `json:"action"`
	CallID    string          `json:"call_id"`
	ID        string          `json:"id"`
	Output    json.RawMessage `json:"output"`
	// event_msg token_count
	Info *struct {
		Total *codexTokens `json:"total_token_usage"`
		Last  *codexTokens `json:"last_token_usage"`
	} `json:"info"`
}

type codexTokens struct {
	InputTokens       int64 `json:"input_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
}

// codexContextPrefixes start the user messages Codex adds itself (environment, AGENTS.md, instructions): not what
// the person or collie asked.
var codexContextPrefixes = []string{"<environment_context>", "<user_instructions>", "# AGENTS.md instructions", "<INSTRUCTIONS>"}

// Parse turns one rollout line into events.
func (c *Codex) Parse(line []byte) []Event {
	var l codexLine
	if json.Unmarshal(line, &l) != nil {
		return nil
	}
	ts, _ := time.Parse(time.RFC3339Nano, l.Timestamp)
	switch {
	case l.Type == "response_item":
	case l.Type == "event_msg":
		return c.event(ts, l.Payload)
	case len(l.Payload) == 0:
		l.Payload = line // an older rollout: the line is the item itself
	default:
		return nil // session_meta, turn_context, compacted
	}
	var it codexItem
	if json.Unmarshal(l.Payload, &it) != nil {
		return nil
	}
	switch it.Type {
	case "message":
		return c.message(ts, it)
	case "reasoning":
		var parts []string
		for _, s := range it.Summary {
			parts = append(parts, s.Text)
		}
		for _, x := range it.Content {
			parts = append(parts, x.Text)
		}
		text := strings.TrimSpace(strings.Join(parts, "\n\n"))
		if text == "" {
			return nil // encrypted only
		}
		return []Event{NewEvent(Thinking, ts, map[string]any{"text": text})}
	case "function_call":
		c.noteCall(callID(it), codexShellTools[it.Name])
		var input any = it.Arguments
		var parsed any
		if json.Unmarshal([]byte(it.Arguments), &parsed) == nil {
			input = parsed
		}
		return []Event{NewEvent(ToolCall, ts, map[string]any{"call_id": callID(it), "name": it.Name, "input": input})}
	case "custom_tool_call":
		var input any
		if json.Unmarshal(it.Input, &input) != nil {
			input = string(it.Input)
		}
		return []Event{NewEvent(ToolCall, ts, map[string]any{"call_id": callID(it), "name": it.Name, "input": input})}
	case "local_shell_call":
		c.noteCall(callID(it), true)
		var action any
		_ = json.Unmarshal(it.Action, &action)
		return []Event{NewEvent(ToolCall, ts, map[string]any{"call_id": callID(it), "name": "local_shell", "input": action})}
	case "web_search_call":
		var action any
		_ = json.Unmarshal(it.Action, &action)
		return []Event{NewEvent(ToolCall, ts, map[string]any{"call_id": callID(it), "name": "web_search", "input": action})}
	case "function_call_output", "custom_tool_call_output":
		output, isError := codexOutput(it.Output, c.shell[it.CallID])
		return []Event{NewEvent(ToolResult, ts, map[string]any{"call_id": it.CallID, "output": output, "is_error": isError})}
	}
	return nil
}

// codexShellTools are the function tools that run commands: their results carry an exit code.
var codexShellTools = map[string]bool{"shell": true, "shell_command": true, "exec_command": true, "write_stdin": true,
	"container.exec": true, "local_shell": true}

func (c *Codex) noteCall(id string, shell bool) {
	if !shell || id == "" {
		return
	}
	if c.shell == nil {
		c.shell = map[string]bool{}
	}
	c.shell[id] = true
}

func callID(it codexItem) string {
	if it.CallID != "" {
		return it.CallID
	}
	return it.ID
}

func (c *Codex) message(ts time.Time, it codexItem) []Event {
	var typ string
	switch it.Role {
	case "user":
		typ = UserMessage
	case "assistant":
		typ = AssistantMessage
	default:
		return nil // developer and system messages are Codex's own instructions
	}
	var out []Event
	for _, x := range it.Content {
		text := x.Text
		if strings.TrimSpace(text) == "" {
			if x.Type == "input_image" {
				out = append(out, NewEvent(typ, ts, map[string]any{"text": "[image]"}))
			}
			continue
		}
		if typ == UserMessage && codexContext(text) {
			continue
		}
		out = append(out, NewEvent(typ, ts, map[string]any{"text": text}))
	}
	return out
}

func codexContext(text string) bool {
	t := strings.TrimSpace(text)
	for _, p := range codexContextPrefixes {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}

// event reads the event_msg lines that matter: token_count, sent once per change of the cumulative usage, as the turn's
// own usage (Codex counts cached input inside input_tokens; it is sent apart).
func (c *Codex) event(ts time.Time, payload json.RawMessage) []Event {
	var it codexItem
	if json.Unmarshal(payload, &it) != nil || it.Type != "token_count" || it.Info == nil || it.Info.Last == nil {
		return nil
	}
	key := ""
	if it.Info.Total != nil {
		b, _ := json.Marshal(it.Info.Total)
		key = string(b)
		if key == c.total {
			return nil
		}
		c.total = key
	}
	u := it.Info.Last
	return []Event{NewEvent(Usage, ts, map[string]any{
		"input_tokens":          u.InputTokens - u.CachedInputTokens,
		"output_tokens":         u.OutputTokens,
		"cache_read_tokens":     u.CachedInputTokens,
		"cache_creation_tokens": 0,
	})}
}

// codexOutput is a tool output as text, and whether it failed. Codex writes it as:
//   - a string;
//   - a list of content items ({type: input_text|output_text, text}, images), as current rollouts store shell (exec,
//     wait) results;
//   - an object {content, success}, where content is a string or such a list.
//
// Any result is a failure when it says success: false. The result of a shell call (shell) is also read as one: its text
// is often JSON itself, {output, exit_code} or {output, metadata: {exit_code}}, unwrapped to its output, or plain text
// starting with "Exit code: N", as newer Codex versions write it; a non-zero exit code is a failure. Other tools'
// text is kept whole, whatever it looks like.
func codexOutput(raw json.RawMessage, shell bool) (string, bool) {
	text, failed := "", false
	var s string
	var obj struct {
		Content json.RawMessage `json:"content"`
		Success *bool           `json:"success"`
	}
	switch {
	case json.Unmarshal(raw, &s) == nil:
		text = s
	case len(raw) > 0 && raw[0] == '[':
		text = codexContent(raw)
	case json.Unmarshal(raw, &obj) == nil && len(obj.Content) > 0:
		if json.Unmarshal(obj.Content, &text) != nil {
			text = codexContent(obj.Content)
		}
		failed = obj.Success != nil && !*obj.Success
	default:
		return string(raw), false
	}
	if !shell {
		return text, failed
	}
	out, code, ok := codexShellResult(text)
	if !ok {
		return text, failed
	}
	return out, failed || code != 0
}

// codexContent joins the text of a list of content items; other items are named ([input_image]).
func codexContent(raw json.RawMessage) string {
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return string(raw)
	}
	parts := make([]string, 0, len(items))
	for _, it := range items {
		if it.Text != "" || strings.HasSuffix(it.Type, "_text") {
			parts = append(parts, it.Text)
		} else {
			parts = append(parts, "["+it.Type+"]")
		}
	}
	return strings.Join(parts, "\n")
}

var codexExitLine = regexp.MustCompile(`^Exit code: (-?\d+)`)

// codexShellResult reads a shell result's text: JSON with output and exit_code (top level or under metadata), or plain
// text starting with "Exit code: N". It reports false for any other text.
func codexShellResult(text string) (string, int, bool) {
	t := strings.TrimSpace(text)
	if strings.HasPrefix(t, "{") {
		var r struct {
			Output   *string `json:"output"`
			ExitCode *int    `json:"exit_code"`
			Metadata struct {
				ExitCode *int `json:"exit_code"`
			} `json:"metadata"`
		}
		if json.Unmarshal([]byte(t), &r) == nil && r.Output != nil {
			code := 0
			switch {
			case r.ExitCode != nil:
				code = *r.ExitCode
			case r.Metadata.ExitCode != nil:
				code = *r.Metadata.ExitCode
			}
			return *r.Output, code, true
		}
	}
	if m := codexExitLine.FindStringSubmatch(t); m != nil {
		code, _ := strconv.Atoi(m[1])
		return text, code, true
	}
	return "", 0, false
}
