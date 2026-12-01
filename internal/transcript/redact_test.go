package transcript

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Tokens shaped like collie's (cms_/cm_ + 43 url-safe characters).
const (
	sessionToken  = "cms_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	reissuedToken = "cms_BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	machineToken  = "cm_CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
	// A secret of no known shape: only redacted because the shipper is told it.
	opaqueToken = "opaque-secret-value-123"
)

func jsonlLine(t *testing.T, typ string, content any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"type": typ, "timestamp": "2026-12-01T17:00:00Z", "message": map[string]any{"role": typ, "content": content}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func TestShippedTranscriptHasNoTokensAndCapsToolOutput(t *testing.T) {
	fc := &fakeCollie{}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "uuid.jsonl")
	printed := fmt.Sprintf("COLLIE_SESSION_TOKEN=%s\nreissued: %s\nmachine: %s\nopaque: %s\n", sessionToken, reissuedToken, machineToken, opaqueToken)
	big := strings.Repeat("y", 10240)
	lines := jsonlLine(t, "assistant", []any{map[string]any{"type": "tool_use", "id": "t1", "name": "Bash",
		"input": map[string]any{"command": "env | grep " + sessionToken + " " + opaqueToken}}}) +
		jsonlLine(t, "user", []any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": printed}}) +
		jsonlLine(t, "user", []any{map[string]any{"type": "tool_result", "tool_use_id": "t2", "content": big}}) +
		jsonlLine(t, "assistant", []any{map[string]any{"type": "text", "text": "the machine token is " + machineToken}})
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	// The session's first token is not known after a resume: only the reissued one and the machine token are given.
	// The first one is still redacted by its shape.
	s := newShipper(t, srv, t.TempDir(), path, reissuedToken, machineToken, opaqueToken)
	s.Start(Resumed)
	s.Close(Suspended, 2*time.Second) // the outbox stays: check it too

	payload := strings.Join(fc.bodies, "\n")
	for _, secret := range []string{sessionToken, reissuedToken, machineToken, opaqueToken} {
		if strings.Contains(payload, secret) {
			t.Errorf("%s was shipped", secret)
		}
	}
	files, _ := os.ReadDir(s.Dir)
	if len(files) == 0 {
		t.Fatal("no outbox")
	}
	for _, f := range files {
		b, _ := os.ReadFile(filepath.Join(s.Dir, f.Name()))
		for _, secret := range []string{sessionToken, reissuedToken, machineToken, opaqueToken} {
			if strings.Contains(string(b), secret) {
				t.Errorf("%s was saved in %s", secret, f.Name())
			}
		}
	}
	var results []map[string]any
	for _, e := range fc.events() {
		if e["type"] == ToolResult {
			results = append(results, e)
		}
	}
	if len(results) != 2 {
		t.Fatalf("got %d tool results", len(results))
	}
	if out := results[0]["output"].(string); !strings.Contains(out, "COLLIE_SESSION_TOKEN=[REDACTED]") || results[0]["truncated"] != false {
		t.Errorf("first result: %v", results[0])
	}
	r := results[1]
	if out := r["output"].(string); len(out) != MaxToolOutput || r["truncated"] != true || r["bytes"] != 10240.0 {
		t.Errorf("10 KB result shipped as %d bytes, truncated %v, bytes %v", len(r["output"].(string)), r["truncated"], r["bytes"])
	}
}

func TestRedactorPatterns(t *testing.T) {
	r := NewRedactor()
	cases := map[string]string{
		"token ghp_" + strings.Repeat("a", 36):                                    "token [REDACTED]",
		"x github_pat_" + strings.Repeat("b", 30) + " y":                          "x [REDACTED] y",
		"id AKIAABCDEFGHIJKLMNOP end":                                             "id [REDACTED] end",
		"aws_secret_access_key = " + strings.Repeat("Z", 40):                      "aws_secret_access_key = [REDACTED]",
		"Authorization: Bearer abc.def-ghi_123":                                   "Authorization: Bearer [REDACTED]",
		"key sk-ant-" + strings.Repeat("k", 30):                                   "key [REDACTED]",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY----- ok": "[REDACTED] ok",
		"-----BEGIN OPENSSH PRIVATE KEY-----\ncut short":                          "[REDACTED]",
		"plain text with no secrets":                                              "plain text with no secrets",
	}
	for in, want := range cases {
		if got := r.String(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestPrepareCutsHugeEventsAndKeepsCharacters(t *testing.T) {
	r := NewRedactor()
	e := r.Prepare(NewEvent(ToolCall, time.Time{}, map[string]any{"call_id": "1", "name": "Write", "input": map[string]any{"content": strings.Repeat("é", 100*1024)}}))
	b, _ := json.Marshal(e)
	if len(b) > MaxEventBytes || e["truncated"] != true {
		t.Fatalf("event is %d bytes, truncated %v", len(b), e["truncated"])
	}
	content := e["input"].(map[string]any)["content"].(string)
	if !strings.HasPrefix(content, "é") || strings.ContainsRune(content, '�') || len(content)%2 != 0 {
		t.Fatalf("content cut inside a character: %d bytes", len(content))
	}
	out := r.Prepare(NewEvent(ToolResult, time.Time{}, map[string]any{"call_id": "1", "output": strings.Repeat("é", 3000)}))
	if s := out["output"].(string); len(s) != MaxToolOutput || out["bytes"] != 6000 {
		t.Fatalf("output %d bytes, bytes %v", len(s), out["bytes"])
	}
}

// After a resume only the reissued token is known: an earlier one is found by its shape, even glued to other
// characters, in text, tool input and keys.
func TestEarlierSessionTokensAreRedactedByShapeAnywhere(t *testing.T) {
	r := NewRedactor(reissuedToken, machineToken)
	for _, in := range []string{
		"x" + sessionToken + "y",
		"TOKEN=abc" + sessionToken,
		"https://h/?t=" + sessionToken + "&z=1",
		sessionToken + sessionToken,
		"_" + strings.Replace(machineToken, "C", "D", -1) + "_more",
	} {
		if got := r.String(in); strings.Contains(got, "AAAAAAAAAAAAAAAAAAAAAAAA") || strings.Contains(got, "DDDDDDDDDDDDDDDDDDDDDDDD") {
			t.Errorf("%q: got %q", in, got)
		}
	}
	e := r.Prepare(NewEvent(ToolCall, time.Time{}, map[string]any{"call_id": "1", "name": "Bash",
		"input": map[string]any{"cmd" + sessionToken: []any{"echo x" + sessionToken}}}))
	b, _ := json.Marshal(e)
	if strings.Contains(string(b), sessionToken) {
		t.Errorf("tool input kept the token: %s", b)
	}
}

// A structured tool input of many small strings, far over the request limit, is bounded while keeping what the event
// is: it ships instead of being refused (413) and dropped.
func TestPrepareBoundsStructuredInputs(t *testing.T) {
	items := make([]any, 40000)
	for i := range items {
		items[i] = fmt.Sprintf("item-%d", i)
	}
	e := NewRedactor().Prepare(NewEvent(ToolCall, time.Time{}, map[string]any{"call_id": "c9", "name": "Write",
		"input": map[string]any{"items": items, "more": map[string]any{"a": items[:5000]}}}))
	b, _ := json.Marshal(e)
	if len(b) > MaxEventBytes || e["call_id"] != "c9" || e["name"] != "Write" || e.Type() != ToolCall || e["truncated"] != true {
		t.Fatalf("event is %d bytes: %.300s", len(b), b)
	}
	// Many fields, each big: still bounded.
	f := map[string]any{"call_id": "c1"}
	for i := 0; i < 50; i++ {
		f[fmt.Sprint("k", i)] = items[:3000]
	}
	e = NewRedactor().Prepare(NewEvent(ToolCall, time.Time{}, f))
	if b, _ := json.Marshal(e); len(b) > MaxEventBytes || e["call_id"] != "c1" {
		t.Fatalf("event is %d bytes", len(b))
	}
}
