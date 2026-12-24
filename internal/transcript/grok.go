package transcript

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// Grok reads what Grok Build prints with --output-format stream-json, as poimo-agent writes it to the session's
// agent.log: one JSON event per line. Grok's own transcript (agent-transcripts/<id>/<id>.jsonl in its GROK_HOME) is
// not followed: it holds no tool results, no thinking and no timestamps. agent.log is opened for appending, so a
// session resumed after a restart of poimo-agent goes on in the same file.
//
//   - user is the prompt and assistant a text of the model;
//   - thinking comes one delta per token, then completed: the deltas of a block are joined into one thinking event,
//     at the time of its first delta. A block whose completed never came is sent with the next event that is not a
//     thinking one (the final result included);
//   - tool_call started is the call and completed its result, with the same call_id. Its tool_call holds one object
//     named after the kind of tool (readToolCall, shellToolCall, function...) with its args and, once completed, its
//     result: success, or failure or error;
//   - system (init) and result are the session's start and end, which the shipper's lifecycle events already tell;
//     usage is not read.
//
// Lines that are not JSON (what Grok prints on its own, as "Hooks loaded with 11 errors") and other events are
// skipped.
type Grok struct {
	thinking  strings.Builder
	thinkAt   time.Time
	thinkOpen bool
	last      time.Time // the time of the last event that had one: Grok leaves it out of some
}

// NewGrok is a Grok adapter for one agent.log.
func NewGrok() Adapter { return &Grok{} }

type grokLine struct {
	Type        string          `json:"type"`
	Subtype     string          `json:"subtype"`
	Text        string          `json:"text"`
	TimestampMs int64           `json:"timestamp_ms"`
	CallID      string          `json:"call_id"`
	Message     *grokMessage    `json:"message"`
	ToolCall    json.RawMessage `json:"tool_call"`
}

type grokMessage struct {
	Content json.RawMessage `json:"content"`
}

// Parse turns one line of agent.log into events.
func (g *Grok) Parse(line []byte) []Event {
	var l grokLine
	if len(line) == 0 || line[0] != '{' || json.Unmarshal(line, &l) != nil || l.Type == "" {
		return nil
	}
	ts := g.last
	if l.TimestampMs > 0 {
		ts = time.UnixMilli(l.TimestampMs)
		g.last = ts
	}
	if l.Type == "thinking" {
		if l.Subtype == "delta" {
			if !g.thinkOpen {
				g.thinkOpen, g.thinkAt = true, ts
			}
			g.thinking.WriteString(l.Text)
			return nil
		}
		return g.flush()
	}
	out := g.flush()
	switch l.Type {
	case "user":
		out = append(out, g.message(UserMessage, ts, l.Message)...)
	case "assistant":
		out = append(out, g.message(AssistantMessage, ts, l.Message)...)
	case "tool_call":
		if e := g.toolCall(ts, l); e != nil {
			out = append(out, e)
		}
	}
	return out
}

// flush is the thinking block that was open, as one event (none when it was empty).
func (g *Grok) flush() []Event {
	if !g.thinkOpen {
		return nil
	}
	text := strings.TrimSpace(g.thinking.String())
	at := g.thinkAt
	g.thinking.Reset()
	g.thinkOpen, g.thinkAt = false, time.Time{}
	if text == "" {
		return nil
	}
	return []Event{NewEvent(Thinking, at, map[string]any{"text": text})}
}

// message is a user or assistant message: its content is a string or a list of blocks.
func (g *Grok) message(typ string, ts time.Time, m *grokMessage) []Event {
	if m == nil {
		return nil
	}
	var text string
	if json.Unmarshal(m.Content, &text) == nil {
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return []Event{NewEvent(typ, ts, map[string]any{"text": text})}
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(m.Content, &blocks)
	var out []Event
	for _, b := range blocks {
		switch {
		case strings.TrimSpace(b.Text) != "":
			out = append(out, NewEvent(typ, ts, map[string]any{"text": b.Text}))
		case b.Type == "image":
			out = append(out, NewEvent(typ, ts, map[string]any{"text": "[image]"}))
		}
	}
	return out
}

// grokCall is the object a tool_call holds, named after the kind of tool.
type grokCall struct {
	Name      string          `json:"name"`
	Args      json.RawMessage `json:"args"`
	Arguments json.RawMessage `json:"arguments"`
	Result    json.RawMessage `json:"result"`
}

// toolCall is a tool call (started) or its result (completed).
func (g *Grok) toolCall(ts time.Time, l grokLine) Event {
	var calls map[string]json.RawMessage
	if json.Unmarshal(l.ToolCall, &calls) != nil {
		return nil
	}
	kind, call := grokCallOf(calls)
	if kind == "" {
		return nil
	}
	switch l.Subtype {
	case "started":
		name := call.Name
		if name == "" {
			name = strings.TrimSuffix(kind, "ToolCall")
		}
		return NewEvent(ToolCall, ts, map[string]any{"call_id": l.CallID, "name": name, "input": grokInput(call)})
	case "completed":
		output, isError := grokResult(call.Result)
		return NewEvent(ToolResult, ts, map[string]any{"call_id": l.CallID, "output": output, "is_error": isError})
	}
	return nil
}

// grokCallOf finds the call in a tool_call: the one object in it (startedAtMs and completedAtMs are beside it).
func grokCallOf(calls map[string]json.RawMessage) (string, grokCall) {
	keys := make([]string, 0, len(calls))
	for k := range calls {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		raw := calls[k]
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var c grokCall
		if json.Unmarshal(raw, &c) == nil {
			return k, c
		}
	}
	return "", grokCall{}
}

// grokInput is a call's input: its args, or its arguments (a JSON string, as a function call's) parsed.
func grokInput(c grokCall) any {
	raw := c.Args
	if len(raw) == 0 {
		raw = c.Arguments
	}
	if len(raw) == 0 {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	if s, ok := v.(string); ok {
		var parsed any
		if json.Unmarshal([]byte(s), &parsed) == nil {
			return parsed
		}
	}
	return v
}

// grokResult is a result as text, and whether it failed: {success: ...} worked (but for a command that exited with
// another code than 0), {failure: ...} or {error: ...} did not, and {spawnError: ...} is a command that did not run.
func grokResult(raw json.RawMessage) (string, bool) {
	var r map[string]json.RawMessage
	if json.Unmarshal(raw, &r) != nil || len(r) == 0 {
		if len(raw) == 0 {
			return "", false
		}
		return grokText(raw), false
	}
	if v, ok := r["success"]; ok {
		var code struct {
			ExitCode *int `json:"exitCode"`
		}
		_ = json.Unmarshal(v, &code)
		return grokText(v), code.ExitCode != nil && *code.ExitCode != 0
	}
	if v, ok := r["spawnError"]; ok { // refused, or it could not start
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(v, &e)
		return strings.TrimSuffix("The command did not run: "+e.Error, ": "), true
	}
	for _, k := range []string{"failure", "error"} {
		if v, ok := r[k]; ok {
			return grokText(v), true
		}
	}
	return grokText(raw), true
}

// grokText is what a result says, as text: its content, its command output, its output or its message when it has
// one as text, the whole of it as JSON otherwise.
func grokText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var r map[string]json.RawMessage
	if json.Unmarshal(raw, &r) != nil {
		return compactJSON(raw)
	}
	str := func(k string) (string, bool) {
		var v string
		return v, len(r[k]) > 0 && json.Unmarshal(r[k], &v) == nil
	}
	if v, ok := str("content"); ok {
		return v
	}
	out, okOut := str("stdout")
	errOut, okErr := str("stderr")
	if okOut || okErr {
		if out == "" || errOut == "" {
			return out + errOut
		}
		return out + "\n" + errOut
	}
	if o := r["output"]; len(o) > 0 {
		if v, ok := str("output"); ok {
			return v
		}
		// An MCP tool's output is one value under a name of Grok's ({"OkayOutput": ...}).
		var one map[string]json.RawMessage
		if json.Unmarshal(o, &one) == nil && len(one) == 1 {
			for _, v := range one {
				return grokText(v)
			}
		}
		return compactJSON(o)
	}
	if v, ok := str("message"); ok {
		return v
	}
	return compactJSON(raw)
}

func compactJSON(raw json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return string(raw)
	}
	return b.String()
}
