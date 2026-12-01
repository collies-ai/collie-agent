package session

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

// shippingAPI is a fakeAPI that also takes transcripts (transcript.Poster).
type shippingAPI struct {
	*fakeAPI
	mu     sync.Mutex
	seqs   []int64
	events []map[string]any
	raw    []string
}

func (a *shippingAPI) PostTranscript(_ context.Context, id, seq int64, events any) (int64, error) {
	b, _ := json.Marshal(events)
	var evs []map[string]any
	_ = json.Unmarshal(b, &evs)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seqs = append(a.seqs, seq)
	a.events = append(a.events, evs...)
	a.raw = append(a.raw, string(b))
	return seq, nil
}

func TestClaudeSessionShipsItsTranscriptRedacted(t *testing.T) {
	m, api, repo, _ := env(t)
	sapi := &shippingAPI{fakeAPI: api}
	m.API = sapi
	m.Secrets = []string{"cm_machine-token"}
	t.Setenv("FAKE_TRANSCRIPT", `{"type":"user","timestamp":"2026-12-01T17:00:00Z","message":{"role":"user","content":"token TOKEN and cm_machine-token"}}`)
	run(t, m, session(44, "claude", repo, "auto"))

	sapi.mu.Lock()
	defer sapi.mu.Unlock()
	var got []string
	for _, e := range sapi.events {
		switch e["type"] {
		case "lifecycle":
			got = append(got, "lifecycle:"+e["state"].(string))
		case "user_message":
			got = append(got, e["text"].(string))
		}
	}
	want := "lifecycle:started|token [REDACTED] and [REDACTED]|lifecycle:finished"
	if strings.Join(got, "|") != want {
		t.Fatalf("shipped %v, want %s", got, want)
	}
	for _, r := range sapi.raw {
		if strings.Contains(r, "cms_secret") || strings.Contains(r, "cm_machine-token") {
			t.Fatalf("a token was shipped: %s", r)
		}
	}
	for i, seq := range sapi.seqs {
		if seq != int64(i+1) {
			t.Fatalf("seqs %v", sapi.seqs)
		}
	}
}

func TestACodexSessionShipsItsRolloutAcrossAResume(t *testing.T) {
	m, api, repo, _ := env(t)
	sapi := &shippingAPI{fakeAPI: api}
	m.API = sapi
	t.Setenv("FAKE_ROLLOUT", "1")
	suspend(t, m, session(55, "codex", repo, "auto"), func() bool {
		sapi.mu.Lock()
		defer sapi.mu.Unlock()
		for _, e := range sapi.events {
			if e["text"] == "first run" {
				return true
			}
		}
		return false
	})
	restart(t, m, api)

	sapi.mu.Lock()
	defer sapi.mu.Unlock()
	var got []string
	for _, e := range sapi.events {
		switch e["type"] {
		case "lifecycle":
			got = append(got, "lifecycle:"+e["state"].(string))
		case "assistant_message":
			got = append(got, e["text"].(string))
		}
	}
	want := "lifecycle:started|first run|lifecycle:suspended|lifecycle:resumed|resumed run|lifecycle:finished"
	if strings.Join(got, "|") != want {
		t.Fatalf("shipped %v, want %s", got, want)
	}
	for i, seq := range sapi.seqs {
		if seq != int64(i+1) {
			t.Fatalf("seqs %v", sapi.seqs)
		}
	}
}
