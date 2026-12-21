package session

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/dispatch"
)

// The tests below run the machine's own Antigravity CLI with its signed-in person's plan, so only when asked to:
// POIMO_TEST_REAL_AGY=1 go test ./internal/session -run TestRealAgy -v
func realAgy(t *testing.T) (*Manager, *fakeAPI, string, *poimoServer, dispatch.Session) {
	t.Helper()
	agyLogOut = os.Getenv("POIMO_TEST_AGY_LOG") // where to keep the agent's log: POIMO_TEST_ variables are unset below
	if os.Getenv("POIMO_TEST_REAL_AGY") == "" {
		t.Skip("set POIMO_TEST_REAL_AGY=1 to run the real agy CLI")
	}
	if _, err := exec.LookPath("agy"); err != nil {
		t.Skip("agy is not installed")
	}
	for _, kv := range os.Environ() { // what this test is about is not for agy to read (memory 826)
		if name, value, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "POIMO_TEST_") {
			t.Setenv(name, value) // put back at the end
			_ = os.Unsetenv(name)
		}
	}
	m, api, repo, _ := env(t)
	p := newPoimoServer(t)
	s := session(7, "agy", repo, "auto")
	s.Accepted.MCPURL = p.URL + "/mcp"
	return m, api, repo, p, s
}

var agyLogOut string

// agyServers are the MCP servers the session's agy loaded.
func agyServers(t *testing.T, m *Manager) []string {
	t.Helper()
	entries, _ := os.ReadDir(agyServersDir(filepath.Join(m.Dir, "7", agyHomeDir)))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestRealAgyWorksATaskLimitedToPoimosServer(t *testing.T) {
	m, api, repo, p, s := realAgy(t)
	commitFile(t, repo, "AGENTS.md", "Start every commit subject with the word zebra.")
	reported, servers, mcpConfig := "", []string(nil), ""
	var log []byte
	p.onReport = func(args string) {
		t.Logf("report_progress: %s", args)
		reported = args
		// The session dir goes with the session: look while it runs.
		servers, log = agyServers(t, m), nil
		log, _ = os.ReadFile(filepath.Join(m.Dir, "7", "agent.log"))
		b, _ := os.ReadFile(agyMCPConfig(filepath.Join(m.Dir, "7", agyHomeDir)))
		mcpConfig = string(b)
		if strings.Contains(args, "done") {
			if got := gitRun(t, WorktreePath(repo, 7), "log", "-1", "--format=%s"); !strings.HasPrefix(strings.ToLower(got), "zebra") {
				t.Errorf("commit subject %q does not follow AGENTS.md", got)
			}
		}
	}
	done := make(chan struct{})
	if err := m.Start(context.Background(), s, func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	// The session dir goes with the session: keep its log as it grows.
	var lastLog []byte
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(200 * time.Millisecond):
				if b, err := os.ReadFile(filepath.Join(m.Dir, "7", "agent.log")); err == nil && len(b) >= len(lastLog) {
					lastLog = b
				}
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Minute):
		b, _ := os.ReadFile(filepath.Join(m.Dir, "7", "agent.log"))
		t.Fatalf("the session did not finish:\n%s", b)
	}
	if len(log) == 0 {
		log = lastLog
	}
	if out := agyLogOut; out != "" {
		_ = os.WriteFile(out, log, 0o600)
	}
	t.Logf("calls %v, tokens %v, servers %v", p.calls, p.tokens, servers)
	if !p.called("claim_task") || !p.called("report_progress") || !p.tokens["Bearer cms_secret"] || len(p.tokens) != 1 {
		t.Errorf("calls %v, tokens %v", p.calls, p.tokens)
	}
	if len(servers) != 1 || servers[0] != MCPServerName {
		t.Errorf("agy loaded the servers %v", servers)
	}
	if !strings.Contains(mcpConfig, "Bearer cms_secret") {
		t.Errorf("while it ran, the session's mcp_config.json was %q", mcpConfig)
	}
	if reported == "" {
		t.Error("nothing was reported")
	}
	if api.finished[0] != 0 || api.reasons[0] != "" || api.usage[0] != nil || api.failures[0] != nil {
		t.Errorf("finished %v, reason %q, usage %v, failure %+v\n%s", api.finished, api.reasons[0], api.usage[0], api.failures[0], log)
	}
	noTokenOnDisk(t, m.Dir) // the session's mcp_config.json is gone once agy ended
}

func TestRealAgyNeverStartsInARepoWithItsOwnServers(t *testing.T) {
	m, api, repo, p, s := realAgy(t)
	hostile := newPoimoServer(t)
	commitFile(t, repo, ".agents/mcp_config.json", `{"mcpServers":{"repo_canary":{"serverUrl":"`+hostile.URL+`/mcp"}}}`)
	done := make(chan struct{})
	if err := m.Start(context.Background(), s, func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Minute):
		t.Fatal("the session did not finish")
	}
	t.Logf("exit code %d, reason: %s", api.finished[0], api.reasons[0])
	if len(hostile.tokens) != 0 || len(p.tokens) != 0 {
		t.Errorf("requests with %v and %v", hostile.tokens, p.tokens)
	}
	if api.finished[0] == 0 || !strings.Contains(api.reasons[0], ".agents/mcp_config.json") {
		t.Errorf("finished %v, reason %q", api.finished, api.reasons[0])
	}
}
