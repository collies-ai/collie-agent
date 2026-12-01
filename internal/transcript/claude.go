package transcript

import (
	"encoding/json"
	"strings"
	"time"
)

// Claude reads a Claude Code transcript, <claude config dir>/projects/<project>/<session uuid>.jsonl: one JSON object
// per line. Only the conversation is turned into events: user lines (the prompt and tool results) and assistant lines
// (text, thinking, tool calls, with the message's usage). Claude Code's bookkeeping lines (file history, titles, API
// request shapes, attachments, meta messages) are skipped.
//
// Claude Code writes each content block of an assistant message as its own line, each with the message's usage so
// far: a usage event is sent whenever a message's usage changes, with its message_id, so the last one of each message
// id is the message's usage.
type Claude struct {
	usage map[string]string // message id → the usage last sent for it
}

// NewClaude is a Claude adapter for one transcript file.
func NewClaude() Adapter { return &Claude{} }

type claudeLine struct {
	Type      string         `json:"type"`
	Timestamp string         `json:"timestamp"`
	IsMeta    bool           `json:"isMeta"`
	Message   *claudeMessage `json:"message"`
}

type claudeMessage struct {
	ID      string          `json:"id"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	Usage   *struct {
		InputTokens              int64 `json:"input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
		CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// Parse turns one transcript line into events.
func (c *Claude) Parse(line []byte) []Event {
	var l claudeLine
	if json.Unmarshal(line, &l) != nil || l.Message == nil || l.IsMeta || (l.Type != "user" && l.Type != "assistant") {
		return nil
	}
	ts, _ := time.Parse(time.RFC3339Nano, l.Timestamp)
	m := l.Message
	var out []Event
	// A user message is a string (the prompt) or a list of blocks (text, images, tool results).
	var text string
	if json.Unmarshal(m.Content, &text) == nil {
		if strings.TrimSpace(text) != "" {
			typ := UserMessage
			if l.Type == "assistant" {
				typ = AssistantMessage
			}
			out = append(out, NewEvent(typ, ts, map[string]any{"text": text}))
		}
	} else {
		var blocks []claudeBlock
		_ = json.Unmarshal(m.Content, &blocks)
		for _, b := range blocks {
			if e := c.block(l.Type, ts, b); e != nil {
				out = append(out, e)
			}
		}
	}
	if l.Type == "assistant" && m.Usage != nil && m.ID != "" {
		u := map[string]any{
			"message_id":            m.ID,
			"input_tokens":          m.Usage.InputTokens,
			"output_tokens":         m.Usage.OutputTokens,
			"cache_read_tokens":     m.Usage.CacheReadInputTokens,
			"cache_creation_tokens": m.Usage.CacheCreationInputTokens,
		}
		key, _ := json.Marshal(u)
		if c.usage == nil {
			c.usage = map[string]string{}
		}
		if c.usage[m.ID] != string(key) {
			c.usage[m.ID] = string(key)
			out = append(out, NewEvent(Usage, ts, u))
		}
	}
	return out
}

func (c *Claude) block(lineType string, ts time.Time, b claudeBlock) Event {
	switch b.Type {
	case "text":
		if strings.TrimSpace(b.Text) == "" {
			return nil
		}
		if lineType == "assistant" {
			return NewEvent(AssistantMessage, ts, map[string]any{"text": b.Text})
		}
		return NewEvent(UserMessage, ts, map[string]any{"text": b.Text})
	case "thinking":
		if strings.TrimSpace(b.Thinking) == "" {
			return nil // the thinking is redacted: only its signature is kept
		}
		return NewEvent(Thinking, ts, map[string]any{"text": b.Thinking})
	case "tool_use", "server_tool_use":
		var input any = map[string]any{}
		if len(b.Input) > 0 {
			_ = json.Unmarshal(b.Input, &input)
		}
		return NewEvent(ToolCall, ts, map[string]any{"call_id": b.ID, "name": b.Name, "input": input})
	case "tool_result":
		return NewEvent(ToolResult, ts, map[string]any{"call_id": b.ToolUseID, "output": toolOutput(b.Content), "is_error": b.IsError})
	case "image":
		if lineType == "user" {
			return NewEvent(UserMessage, ts, map[string]any{"text": "[image]"})
		}
	}
	return nil
}

// toolOutput is a tool result's content as text: a string, or its text blocks joined (other blocks named).
func toolOutput(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ToolName string `json:"tool_name"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return string(raw)
	}
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "tool_reference":
			parts = append(parts, "["+b.ToolName+"]")
		default:
			parts = append(parts, "["+b.Type+"]")
		}
	}
	return strings.Join(parts, "\n")
}
