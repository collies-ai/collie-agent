package session

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRealCodexCallsADestructivePoimoTool runs the machine's own codex (signed in, it spends a little of its plan),
// so only when asked to:
//
//	POIMO_TEST_REAL_CODEX=1 go test ./internal/session -run TestRealCodex -v
//
// It starts a coordinator session exactly as Codex.Command builds it, against a local stand-in for poimo's MCP server
// whose propose_plan is marked destructive, as poimo's is. codex 0.172.0 refused such a call without sending it
// ("MCP tool call requires approval, but approval policy is never", poimo goal G438): the test passes only when the
// call reaches the server. POIMO_TEST_CODEX_OUT, when set, is a folder for codex's output.
func TestRealCodexCallsADestructivePoimoTool(t *testing.T) {
	if os.Getenv("POIMO_TEST_REAL_CODEX") == "" {
		t.Skip("set POIMO_TEST_REAL_CODEX=1 to run the real codex CLI")
	}
	if _, err := exec.LookPath("codex"); err != nil {
		t.Fatalf("codex is not installed: %v", err)
	}
	const token = "test-session-token"
	var (
		mu      sync.Mutex
		calls   []string
		badAuth bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			mu.Lock()
			badAuth = true
			mu.Unlock()
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string `json:"protocolVersion"`
				Name            string `json:"name"`
			} `json:"params"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any = map[string]any{}
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": req.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": "fake-poimo", "version": "1"}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name":        "propose_plan",
				"description": "Propose the goal's plan (markdown).",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
					"goal_id": map[string]any{"type": "integer"}, "plan": map[string]any{"type": "string"}},
					"required": []string{"goal_id", "plan"}},
				"annotations": map[string]any{"destructiveHint": true, "readOnlyHint": false},
			}}}
		case "tools/call":
			mu.Lock()
			calls = append(calls, req.Params.Name)
			mu.Unlock()
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": `{"ok": true, "plan_saved": true}`}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	cmd, err := Codex{}.Command(Launch{
		Prompt: "Call the propose_plan tool once with goal_id 1 and plan \"# Plan\\n\\nOne step.\". Then answer with the tool's result and stop.",
		MCPURL: srv.URL, PermissionMode: "auto", Purpose: "coordinator", TokenEnv: TokenEnv, SessionDir: dir, Worktree: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	run := exec.CommandContext(ctx, cmd.Binary, cmd.Args...)
	run.Dir = dir
	for _, kv := range os.Environ() { // nothing of the test's own settings reaches codex
		if name, _, _ := strings.Cut(kv, "="); !strings.HasPrefix(name, "POIMO_TEST_") && name != TokenEnv {
			run.Env = append(run.Env, kv)
		}
	}
	run.Env = append(run.Env, TokenEnv+"="+token)
	out, err := run.CombinedOutput()
	if d := os.Getenv("POIMO_TEST_CODEX_OUT"); d != "" {
		_ = os.WriteFile(d+"/codex.jsonl", out, 0o600)
	}
	if err != nil {
		t.Fatalf("codex exited with %v:\n%s", err, out)
	}
	if strings.Contains(string(out), "requires approval") {
		t.Errorf("codex asked for an approval nobody can give:\n%s", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if badAuth {
		t.Errorf("codex did not send the session token as its bearer token")
	}
	if len(calls) == 0 || calls[0] != "propose_plan" {
		t.Fatalf("propose_plan never reached the server (calls %q):\n%s", calls, out)
	}
	t.Logf("the server received %q", calls)
}
