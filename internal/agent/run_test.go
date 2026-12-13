package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

func testProfile(t *testing.T, name string) config.Profile {
	t.Helper()
	t.Setenv("COLLIE_AGENT_CONFIG_DIR", t.TempDir())
	p, err := config.Resolve(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeSleep records the waits and cancels the loop after max of them.
func fakeSleep(waits *[]time.Duration, max int, cancel func()) func(context.Context, time.Duration) error {
	return func(ctx context.Context, d time.Duration) error {
		*waits = append(*waits, d)
		if len(*waits) >= max {
			cancel()
			return context.Canceled
		}
		return nil
	}
}

func TestLoopSendsHeartbeatsAndStopsOn401(t *testing.T) {
	p := testProfile(t, "")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.URL.Path != "/machine/v1/heartbeat" || r.Method != http.MethodPost {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization = %q", got)
		}
		var hb map[string]any
		_ = json.NewDecoder(r.Body).Decode(&hb)
		for _, k := range []string{"version", "os", "max_concurrency", "agents", "running"} {
			if _, ok := hb[k]; !ok {
				t.Errorf("heartbeat lacks %q: %v", k, hb)
			}
		}
		switch n {
		case 1:
			_, _ = w.Write([]byte(`{"bindings_version": 3}`))
		case 2:
			w.WriteHeader(503)
		default:
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
		}
	}))
	defer srv.Close()

	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Runner{Profile: p, MachineID: "42", API: machine.NewClient(srv.URL, "tok", "test"), Sleep: fakeSleep(&waits, 100, cancel)}
	err := r.Loop(ctx)
	if !errors.Is(err, machine.ErrRevoked) {
		t.Fatalf("Loop = %v, want ErrRevoked", err)
	}
	if calls.Load() != 3 {
		t.Errorf("heartbeats = %d, want 3 (no retry after 401)", calls.Load())
	}
	if len(waits) != 2 || waits[0] != HeartbeatInterval || waits[1] != 5*time.Second {
		t.Errorf("waits = %v, want [30s 5s]", waits)
	}
	st, _ := p.LoadState()
	if !st.Revoked || st.MachineID != "42" || st.BindingsVersion != "3" || st.LastHeartbeatAt.IsZero() {
		t.Errorf("state = %+v", st)
	}
}

type scripted struct {
	errs []error
	n    int
	done []int64 // done_session_ids of every answer
	stop []machine.SessionStop
}

func (s *scripted) Heartbeat(context.Context, machine.Heartbeat) (*machine.HeartbeatResponse, error) {
	i := s.n
	s.n++
	if i < len(s.errs) && s.errs[i] != nil {
		return nil, s.errs[i]
	}
	return &machine.HeartbeatResponse{BindingsVersion: "1", DoneSessionIDs: s.done, StopSessions: s.stop}, nil
}

// doneSessions is a dispatch.Sessions that records the sessions collie marked done.
type doneSessions struct {
	dispatch.Unsupported
	mu   sync.Mutex
	done []int64
}

// stopSessions is a dispatch.Sessions that records the sessions collie asked to stop.
type stopSessions struct {
	dispatch.Unsupported
	mu      sync.Mutex
	stopped []string
}

func (s *stopSessions) Stop(id int64, reason string) {
	s.mu.Lock()
	s.stopped = append(s.stopped, fmt.Sprintf("%d %s", id, reason))
	s.mu.Unlock()
}

func TestTheHeartbeatPassesStopSessionsOn(t *testing.T) {
	p := testProfile(t, "")
	sessions := &stopSessions{}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	api := &scripted{stop: []machine.SessionStop{{SessionID: 2321, TaskID: 2390, Reason: "CI failed on 14c9e34"}}}
	r := &Runner{Profile: p, MachineID: "1", API: api, Sessions: sessions, Sleep: fakeSleep(&waits, 1, cancel)}
	if err := r.Loop(ctx); err != nil {
		t.Fatalf("Loop = %v", err)
	}
	sessions.mu.Lock()
	defer sessions.mu.Unlock()
	if len(sessions.stopped) < 1 || sessions.stopped[0] != "2321 CI failed on 14c9e34" {
		t.Errorf("stopped = %q, want session 2321 with its reason", sessions.stopped)
	}
}

func (d *doneSessions) MarkDone(id int64) {
	d.mu.Lock()
	d.done = append(d.done, id)
	d.mu.Unlock()
}

func TestTheHeartbeatPassesDoneSessionsOn(t *testing.T) {
	p := testProfile(t, "")
	sessions := &doneSessions{}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Runner{Profile: p, MachineID: "1", API: &scripted{done: []int64{7, 9}}, Sessions: sessions, Sleep: fakeSleep(&waits, 1, cancel)}
	if err := r.Loop(ctx); err != nil {
		t.Fatalf("Loop = %v", err)
	}
	sessions.mu.Lock()
	defer sessions.mu.Unlock()
	if len(sessions.done) < 2 || sessions.done[0] != 7 || sessions.done[1] != 9 {
		t.Errorf("marked done = %v, want [7 9]", sessions.done)
	}
}

func TestLoopBacksOffAndRecovers(t *testing.T) {
	p := testProfile(t, "")
	boom := errors.New("connection refused")
	api := &scripted{errs: []error{boom, boom, boom, nil}}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Runner{Profile: p, MachineID: "1", API: api, Sleep: fakeSleep(&waits, 5, cancel)}
	if err := r.Loop(ctx); err != nil {
		t.Fatalf("Loop = %v", err)
	}
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, HeartbeatInterval, HeartbeatInterval}
	if len(waits) != len(want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
	for i := range want {
		if waits[i] != want[i] {
			t.Errorf("waits = %v, want %v", waits, want)
			break
		}
	}
	st, _ := p.LoadState()
	if st.LastError != "" || st.Revoked {
		t.Errorf("state after recovery = %+v", st)
	}
}

func TestBackoffIsCapped(t *testing.T) {
	d := time.Duration(0)
	for range 20 {
		d = nextBackoff(d)
	}
	if d != MaxBackoff {
		t.Errorf("backoff = %s", d)
	}
}

func TestOneInstancePerProfile(t *testing.T) {
	p := testProfile(t, "")
	unlock, err := Lock(p)
	if err != nil {
		t.Fatal(err)
	}
	if !IsLocked(p) {
		t.Error("IsLocked = false while locked")
	}
	if _, err := Lock(p); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("second Lock = %v, want ErrAlreadyRunning", err)
	}
	// Another profile is another instance.
	other, _ := config.Resolve("work")
	unlockOther, err := Lock(other)
	if err != nil {
		t.Fatalf("Lock(work) = %v", err)
	}
	unlockOther()
	unlock()
	if IsLocked(p) {
		t.Error("IsLocked = true after unlock")
	}
	again, err := Lock(p)
	if err != nil {
		t.Fatalf("Lock after unlock = %v", err)
	}
	again()
}

// busySessions is a dispatch.Sessions whose Busy answers, heartbeat after heartbeat, from a script.
type busySessions struct {
	dispatch.Unsupported
	mu    sync.Mutex
	busy  [][]machine.BusySession
	calls int
}

func (b *busySessions) Busy() []machine.BusySession {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := min(b.calls, len(b.busy)-1)
	b.calls++
	return b.busy[i]
}

type recordingHeartbeats struct {
	mu   sync.Mutex
	sent []machine.Heartbeat
}

func (r *recordingHeartbeats) Heartbeat(_ context.Context, hb machine.Heartbeat) (*machine.HeartbeatResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, hb)
	return &machine.HeartbeatResponse{BindingsVersion: "1"}, nil
}

// The heartbeat carries the sessions kept alive by a background command, and drops one once its command ended.
func TestTheHeartbeatCarriesBusySessions(t *testing.T) {
	p := testProfile(t, "")
	since := time.Now().Add(-time.Minute)
	sessions := &busySessions{busy: [][]machine.BusySession{{{SessionID: 7, Since: since}}, {}}}
	api := &recordingHeartbeats{}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Runner{Profile: p, MachineID: "1", API: api, Sessions: sessions, Sleep: fakeSleep(&waits, 2, cancel)}
	if err := r.Loop(ctx); err != nil {
		t.Fatalf("Loop = %v", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.sent) != 2 {
		t.Fatalf("heartbeats = %d, want 2", len(api.sent))
	}
	if b := api.sent[0].BusySessions; len(b) != 1 || b[0].SessionID != 7 || !b[0].Since.Equal(since) {
		t.Errorf("first heartbeat busy_sessions = %+v, want session 7", b)
	}
	if b := api.sent[1].BusySessions; len(b) != 0 {
		t.Errorf("second heartbeat busy_sessions = %+v, want none once the command ended", b)
	}
	if !api.sent[0].Capabilities.DispatchAgent {
		t.Errorf("heartbeat capabilities = %+v, want dispatch_agent", api.sent[0].Capabilities)
	}
}
