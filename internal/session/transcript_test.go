package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/transcript"
)

// shippingAPI is a fakeAPI that also takes transcripts (transcript.Poster).
type shippingAPI struct {
	*fakeAPI
	down   atomic.Bool // collie cannot be reached
	mu     sync.Mutex
	seqs   []int64
	events []map[string]any
	raw    []string
}

func (a *shippingAPI) PostTranscript(_ context.Context, id, seq int64, events any) (int64, error) {
	if a.down.Load() {
		return 0, errors.New("connection refused")
	}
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

// A session that finishes while collie cannot be reached keeps its transcript in its outbox, apart from the session
// dir (which is cleaned up); the next run of poimo-agent sends it.
func TestATranscriptLeftByAnOutageIsSentByTheNextRun(t *testing.T) {
	m, api, repo, _ := env(t)
	sapi := &shippingAPI{fakeAPI: api}
	sapi.down.Store(true)
	m.API, m.TranscriptFlush = sapi, 100*time.Millisecond
	t.Setenv("FAKE_TRANSCRIPT", `{"type":"user","timestamp":"2026-12-01T17:00:00Z","message":{"role":"user","content":"hello"}}`)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	if err := m.Start(ctx, session(46, "claude", repo, "auto"), func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	<-done
	cancel() // poimo-agent stops while collie is still down
	m.Wait()
	if _, err := os.Stat(filepath.Join(m.Dir, "46")); !os.IsNotExist(err) {
		t.Fatal("the session was not cleaned up")
	}
	outbox := filepath.Join(filepath.Dir(m.Dir), "transcripts", "46")
	if _, err := os.Stat(outbox); err != nil {
		t.Fatalf("no outbox: %v", err)
	}

	sapi.down.Store(false)
	restart(t, m, api)
	sapi.mu.Lock()
	var got []string
	for _, e := range sapi.events {
		switch e["type"] {
		case "lifecycle":
			got = append(got, "lifecycle:"+e["state"].(string))
		case "user_message":
			got = append(got, e["text"].(string))
		}
	}
	sapi.mu.Unlock()
	if strings.Join(got, "|") != "lifecycle:started|hello|lifecycle:finished" {
		t.Fatalf("shipped %v", got)
	}
	if _, err := os.Stat(outbox); !os.IsNotExist(err) {
		t.Fatalf("the outbox is still there: %v", err)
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

// shipped is what the API received, one string per event of interest.
func (a *shippingAPI) shipped() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var got []string
	for _, e := range a.events {
		switch e["type"] {
		case "lifecycle":
			got = append(got, "lifecycle:"+e["state"].(string))
		case "thinking":
			got = append(got, "thinking:"+e["text"].(string))
		case "assistant_message":
			got = append(got, e["text"].(string))
		case "tool_result":
			got = append(got, fmt.Sprintf("result:%v", e["output"]))
		}
	}
	return got
}

// A Grok session ships what Grok prints (agent.log). A resume after a restart of poimo-agent goes on from the position
// the last run saved, in the same agent.log: what was written after that position and was not shipped yet goes once,
// and nothing before it goes again. A thinking block left open there is sent whole, when the resumed run's first event
// closes it.
func TestAGrokSessionShipsItsAgentLogAcrossAResume(t *testing.T) {
	m, api, repo, out := grokEnv(t)
	sapi := &shippingAPI{fakeAPI: api}
	m.API = sapi
	suspend(t, m, session(7, "grok", repo, "auto"), func() bool {
		return slices.Contains(sapi.shipped(), "turn 1")
	})
	if len(api.suspended) != 1 {
		t.Fatalf("suspended %v, reasons %v", api.suspended, api.reasons)
	}
	noHosts(t, out)
	before := strings.Join(sapi.shipped(), "|")
	if want := "lifecycle:started|thinking:The|result:x|turn 1|lifecycle:suspended"; before != want {
		t.Fatalf("first run shipped %s, want %s", before, want)
	}

	// Lines Grok wrote after the last position the shipper saved: the shipper of the first run never read them.
	log := filepath.Join(m.Dir, "7", "agent.log")
	f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"Error: a line that is not JSON",
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"tail before the restart"}]}}`,
		`{"type":"thinking","subtype":"delta","text":"Half","timestamp_ms":1797611706055}`,
		`{"type":"thinking","subtype":"delta","text":" way","timestamp_ms":1797611706065}`,
	} {
		if _, err := f.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	var st struct {
		Path string `json:"path"`
		Pos  struct {
			Offset int64 `json:"offset"`
		} `json:"pos"`
	}
	if err := json.Unmarshal([]byte(read(t, filepath.Join(filepath.Dir(m.Dir), "transcripts", "7", transcript.StateFile))), &st); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(log)
	if st.Path != log || st.Pos.Offset == 0 || st.Pos.Offset >= fi.Size() {
		t.Fatalf("saved %s at %d, agent.log has %d bytes", st.Path, st.Pos.Offset, fi.Size())
	}

	restart(t, m, api)
	if len(api.resumed) != 1 || len(api.finished) != 1 || api.finished[0] != 0 {
		t.Fatalf("resumed %v, finished %v %v", api.resumed, api.finished, api.reasons)
	}
	got := strings.Join(sapi.shipped(), "|")
	want := before + "|tail before the restart|lifecycle:resumed|thinking:Half way|thinking:The|result:x|turn 2|lifecycle:finished"
	if got != want {
		t.Fatalf("shipped\n%s\nwant\n%s", got, want)
	}
	for i, seq := range sapi.seqs {
		if seq != int64(i+1) {
			t.Fatalf("seqs %v", sapi.seqs)
		}
	}
}

// TestRealGrokShipsItsTranscript runs the machine's own Grok Build (POIMO_TEST_REAL_GROK=1) and checks that its task
// would show the prompt, the assistant's messages, its thinking and its tool calls with their input and result.
// POIMO_TEST_GROK_OUT is a folder for its agent.log and the events shipped.
func TestRealGrokShipsItsTranscript(t *testing.T) {
	m, api, _, p, s := realGrok(t)
	outDir := os.Getenv("POIMO_TEST_GROK_OUT")
	for _, kv := range os.Environ() { // what this test is about is not for Grok to read
		if name, value, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "POIMO_TEST_") {
			t.Setenv(name, value) // put back at the end
			_ = os.Unsetenv(name)
		}
	}
	t.Setenv("ZDOTDIR", t.TempDir()) // Grok's shell loads no profile of the person's
	sapi := &shippingAPI{fakeAPI: api}
	m.API = sapi
	done := make(chan struct{})
	if err := m.Start(context.Background(), s, func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	if outDir != "" { // agent.log goes with the session dir: keep the last copy of it
		go func() {
			for {
				if b, err := os.ReadFile(filepath.Join(m.Dir, "7", agentLog)); err == nil {
					_ = os.WriteFile(filepath.Join(outDir, agentLog), b, 0o600)
				}
				select {
				case <-done:
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		}()
	}
	finishReal(t, done, m)
	if !p.called("claim_task") {
		t.Errorf("calls %v", p.calls)
	}
	sapi.mu.Lock()
	defer sapi.mu.Unlock()
	if outDir != "" {
		b, _ := json.MarshalIndent(sapi.events, "", "  ")
		_ = os.WriteFile(filepath.Join(outDir, "events.json"), b, 0o600)
	}
	kinds := map[string]int{}
	calls := map[string]map[string]any{}
	for _, e := range sapi.events {
		typ := e["type"].(string)
		kinds[typ]++
		switch typ {
		case "tool_call":
			calls[e["call_id"].(string)] = e
			if e["input"] == nil || e["name"] == "" {
				t.Errorf("a call without its name or input: %v", e)
			}
		case "tool_result":
			if calls[e["call_id"].(string)] == nil {
				t.Errorf("a result of no call: %v", e)
			}
		}
	}
	t.Logf("shipped %v", kinds)
	for _, k := range []string{"user_message", "assistant_message", "thinking", "tool_call", "tool_result"} {
		if kinds[k] == 0 {
			t.Errorf("no %s was shipped", k)
		}
	}
	if kinds["thinking"] > 20 {
		t.Errorf("%d thinking events: one per token?", kinds["thinking"])
	}
	for _, r := range sapi.raw {
		if strings.Contains(r, "cms_secret") {
			t.Fatalf("the token was shipped: %s", r)
		}
	}
}
