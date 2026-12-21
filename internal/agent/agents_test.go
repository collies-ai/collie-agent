package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// Grok installed while the service runs shows in the next heartbeats with its login, with no restart.
func TestAnAgentInstalledWhileRunningIsReported(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	api := &recordingRemote{}
	r := &Runner{
		Profile: testProfile(t, ""), MachineID: "1", API: api, Remote: api, Sleep: shortSleeps,
		CheckLogin: func(context.Context, string) discovery.LoginCheck {
			return discovery.LoginCheck{Status: discovery.LoginFailed, Message: "grok is not signed in (grok whoami)"}
		},
		AuthRecheckOK: time.Hour, AuthRecheckFailed: time.Hour,
		Discover: func(_, _ []string) ([]discovery.Repo, []discovery.Skipped) { return nil, nil },
		CheckGit: func(context.Context) discovery.GitCheck { return discovery.GitCheck{} },
		CheckGh:  func(context.Context) discovery.GhCheck { return discovery.GhCheck{} },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Loop(ctx) }()
	last := func() machine.Heartbeat {
		api.mu.Lock()
		defer api.mu.Unlock()
		if len(api.sent) == 0 {
			return machine.Heartbeat{}
		}
		return api.sent[len(api.sent)-1]
	}
	until(t, "a heartbeat", func() bool { return last().Version != "" })
	if hb := last(); len(hb.Agents) != 0 || !slices.Equal(hb.SupportedAgents, []string{"claude", "codex", "grok", "agy"}) {
		t.Errorf("agents %+v, supported %v", hb.Agents, hb.SupportedAgents)
	}
	if b, _ := json.Marshal(last()); !strings.Contains(string(b), `"agent_purposes":{"agy":["code","research","reviewer"],"grok":["code","research","reviewer"]}`) {
		t.Errorf("agent_purposes is not in the heartbeat: %s", b)
	}
	if err := os.WriteFile(filepath.Join(bin, "grok"), []byte("#!/bin/sh\necho 'grok 2.0.21 (x)'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	until(t, "a heartbeat with grok, not signed in", func() bool {
		hb := last()
		return len(hb.Agents) == 1 && hb.Agents[0].Name == "grok" && len(hb.AgentAuth) == 1 && hb.AgentAuth[0].Status == "failed"
	})
	until(t, "the state for status", func() bool {
		st, _ := r.Profile.LoadState()
		return st != nil && len(st.Agents) == 4 && st.Agents[2].Name == "grok" && st.Agents[2].Installed && st.Agents[2].Login == "failed" && !st.Agents[0].Installed
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// recordingRemote is recordingHeartbeats with an empty machine API.
type recordingRemote struct{ recordingHeartbeats }

func (*recordingRemote) Codebases(context.Context) ([]machine.Codebase, error)       { return nil, nil }
func (*recordingRemote) PutInventory(context.Context, []machine.InventoryRepo) error { return nil }
func (*recordingRemote) Bindings(context.Context) ([]machine.Binding, error)         { return nil, nil }
func (*recordingRemote) PollDispatches(ctx context.Context, _ time.Duration) ([]machine.Dispatch, error) {
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Millisecond):
	}
	return nil, nil
}
func (*recordingRemote) Ack(context.Context, int64, bool, string, string) (*machine.Accepted, error) {
	return &machine.Accepted{}, nil
}
