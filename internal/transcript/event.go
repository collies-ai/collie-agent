// Package transcript streams what a coding agent does to collie (collie goal #192): it tails the agent's own
// transcript file, turns each line into agent-agnostic events (schema v1), redacts secrets from them and ships them in
// ordered batches to POST /machine/v1/sessions/:id/transcript, exactly once across restarts. The coding agent needs no
// change and no flag: adding an agent is one more Adapter.
package transcript

import (
	"time"
)

// Version is the event schema version.
const Version = 1

// Event types of schema v1. collie stores unknown types as they come, so an adapter may add its own.
const (
	UserMessage      = "user_message"      // {text}
	AssistantMessage = "assistant_message" // {text}
	Thinking         = "thinking"          // {text}
	ToolCall         = "tool_call"         // {call_id, name, input}
	ToolResult       = "tool_result"       // {call_id, output, is_error, truncated, bytes}
	Usage            = "usage"             // {input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens}
	Lifecycle        = "lifecycle"         // {state: started|suspended|resumed|finished, detail?}
)

// Lifecycle states.
const (
	Started   = "started"
	Suspended = "suspended"
	Resumed   = "resumed"
	Finished  = "finished"
)

// Event is one schema v1 event: {"v": 1, "ts": ISO 8601, "type": ..., ...}.
type Event map[string]any

// NewEvent is an event of type typ at ts (now when zero) with the given fields.
func NewEvent(typ string, ts time.Time, fields map[string]any) Event {
	if ts.IsZero() {
		ts = time.Now()
	}
	e := Event{"v": Version, "ts": ts.UTC().Format(time.RFC3339Nano), "type": typ}
	for k, v := range fields {
		e[k] = v
	}
	return e
}

// Type is the event's type.
func (e Event) Type() string {
	t, _ := e["type"].(string)
	return t
}

// LifecycleEvent is a lifecycle event of the session, now.
func LifecycleEvent(state, detail string) Event {
	f := map[string]any{"state": state}
	if detail != "" {
		f["detail"] = detail
	}
	return NewEvent(Lifecycle, time.Time{}, f)
}

// Adapter turns the lines of one agent's transcript file into events. It may keep state between lines of the same
// file (a fresh one is made whenever the file is read again from an earlier point).
type Adapter interface {
	// Parse turns one complete line (without its newline) into zero or more events, in order.
	Parse(line []byte) []Event
}
