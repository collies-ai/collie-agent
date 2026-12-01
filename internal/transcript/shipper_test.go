package transcript

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// fakeCollie implements POST /machine/v1/sessions/:id/transcript as collie does (goal #192's contract), with hooks to
// fail requests.
type fakeCollie struct {
	mu     sync.Mutex
	acked  int64
	chunks [][]map[string]any // by seq - 1
	bodies []string           // every raw body received
	posts  int
	// fail answers the nth post (1-based) with a status instead of handling it; store stores it first (a lost ack).
	fail  map[int]int
	store map[int]bool
	// forget drops the last stored chunk before it handles the nth post: collie is then missing it (a 409).
	forget    int
	gone      bool
	conflicts int
}

func (f *fakeCollie) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := io.ReadAll(r.Body)
	f.posts++
	n := f.posts
	f.bodies = append(f.bodies, string(b))
	if r.Header.Get("Authorization") != "Bearer machine-token" || r.URL.Path != "/machine/v1/sessions/7/transcript" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if f.gone {
		w.WriteHeader(http.StatusGone)
		return
	}
	if len(b) > 256*1024 {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	var body struct {
		Seq    int64            `json:"seq"`
		Events []map[string]any `json:"events"`
	}
	if json.Unmarshal(b, &body) != nil || body.Seq < 1 || len(body.Events) == 0 || len(body.Events) > 500 {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	if f.forget == n {
		f.chunks = f.chunks[:len(f.chunks)-1]
		f.acked--
	}
	status, failing := f.fail[n]
	if failing && !f.store[n] {
		w.WriteHeader(status)
		return
	}
	switch {
	case body.Seq == f.acked+1:
		f.acked = body.Seq
		f.chunks = append(f.chunks, body.Events)
	case body.Seq > f.acked+1:
		f.conflicts++
		w.WriteHeader(http.StatusConflict)
		fmt.Fprintf(w, `{"error":"gap","acked_seq":%d}`, f.acked)
		return
	}
	if failing {
		w.WriteHeader(status) // stored, but the answer is lost
		return
	}
	fmt.Fprintf(w, `{"acked_seq":%d}`, f.acked)
}

// events is every stored event, in order.
func (f *fakeCollie) events() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, c := range f.chunks {
		out = append(out, c...)
	}
	return out
}

// labels names each stored event: the text of a message, or lifecycle:<state>.
func (f *fakeCollie) labels() []string {
	var out []string
	for _, e := range f.events() {
		switch e["type"] {
		case Lifecycle:
			out = append(out, "lifecycle:"+e["state"].(string))
		case UserMessage:
			out = append(out, e["text"].(string))
		default:
			out = append(out, e["type"].(string))
		}
	}
	return out
}

// testFile is a Claude Code transcript the test appends to.
type testFile struct {
	t    *testing.T
	path string
	n    int
}

func (tf *testFile) add(count int) {
	f, err := os.OpenFile(tf.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		tf.t.Fatal(err)
	}
	defer f.Close()
	for i := 0; i < count; i++ {
		tf.n++
		line, _ := json.Marshal(map[string]any{"type": "user", "timestamp": "2026-12-01T17:00:00Z",
			"message": map[string]any{"role": "user", "content": fmt.Sprintf("msg %d", tf.n)}})
		fmt.Fprintf(f, "%s\n", line)
	}
}

func (tf *testFile) labels(from, to int) []string {
	var out []string
	for i := from; i <= to; i++ {
		out = append(out, fmt.Sprintf("msg %d", i))
	}
	return out
}

func newShipper(t *testing.T, srv *httptest.Server, dir, path string, secrets ...string) *Shipper {
	return &Shipper{
		SessionID: 7, Dir: dir, NewAdapter: NewClaude,
		API:      machine.NewClient(srv.URL, "machine-token", "test"),
		Redactor: NewRedactor(secrets...),
		Locate: func() string {
			if _, err := os.Stat(path); err != nil {
				return ""
			}
			return path
		},
		Logf: t.Logf, Poll: 5 * time.Millisecond, FlushEvery: 20 * time.Millisecond,
		RetryMin: 5 * time.Millisecond, RetryMax: 20 * time.Millisecond,
	}
}

// kill stops a shipper the way a crash would: no lifecycle event, no flush.
func (s *Shipper) kill() {
	s.cancel()
	<-s.done
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func equal(a, b []string) bool { return strings.Join(a, "|") == strings.Join(b, "|") }

func TestShipperExactlyOnceAcrossRetriesGapAndRestart(t *testing.T) {
	fc := &fakeCollie{
		fail:  map[int]int{1: http.StatusServiceUnavailable, 2: http.StatusInternalServerError},
		store: map[int]bool{},
	}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	tf := &testFile{t: t, path: filepath.Join(t.TempDir(), "uuid.jsonl")}

	// The file does not exist yet when the session starts.
	s := newShipper(t, srv, dir, tf.path)
	s.Start(Started)
	time.Sleep(30 * time.Millisecond)
	tf.add(3)
	waitFor(t, "the first messages", func() bool { return len(fc.labels()) >= 4 })

	// collie loses the last batch it acked: the next one gets a 409 and both are sent again.
	tf.add(2)
	waitFor(t, "msg 5", func() bool { return len(fc.labels()) >= 6 })
	fc.mu.Lock()
	fc.forget = fc.posts + 1
	fc.mu.Unlock()
	tf.add(2)
	waitFor(t, "msg 7", func() bool { return len(fc.labels()) >= 8 })

	// The next post is stored but its answer is lost, and collie-agent crashes right then: the batch saved on disk is
	// sent again after the restart, and collie does not store it twice.
	fc.mu.Lock()
	next := fc.posts + 1
	fc.fail[next], fc.store[next] = http.StatusBadGateway, true
	fc.mu.Unlock()
	tf.add(2)
	waitFor(t, "the lost answer", func() bool {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return fc.posts >= next
	})
	s.kill()
	// A partial line written meanwhile is only read once it is complete.
	f, _ := os.OpenFile(tf.path, os.O_APPEND|os.O_WRONLY, 0o600)
	fmt.Fprint(f, `{"type":"user","timestamp":"2026-12-01T17:00:00Z","message":{"role":"user","content":"msg 10"`)
	f.Close()
	tf.n = 10

	s = newShipper(t, srv, dir, tf.path)
	s.Start(Resumed)
	time.Sleep(50 * time.Millisecond)
	f, _ = os.OpenFile(tf.path, os.O_APPEND|os.O_WRONLY, 0o600)
	fmt.Fprint(f, "}}\n")
	f.Close()
	tf.add(1)
	s.Close(Finished, 2*time.Second)

	want := append([]string{"lifecycle:started"}, tf.labels(1, 9)...)
	want = append(want, "lifecycle:resumed")
	want = append(want, tf.labels(10, 11)...)
	want = append(want, "lifecycle:finished")
	if got := fc.labels(); !equal(got, want) {
		t.Fatalf("collie holds\n %v\nwant\n %v", got, want)
	}
	if fc.conflicts == 0 {
		t.Error("collie never answered 409: the resend was not exercised")
	}
	if _, err := os.Stat(filepath.Join(dir, StateFile)); err != nil {
		t.Fatalf("no state saved: %v", err)
	}
}

func TestShipperSuspendKeepsStateForTheResume(t *testing.T) {
	fc := &fakeCollie{fail: map[int]int{}, store: map[int]bool{}}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	tf := &testFile{t: t, path: filepath.Join(t.TempDir(), "uuid.jsonl")}
	tf.add(2)

	s := newShipper(t, srv, dir, tf.path)
	s.Start(Started)
	tf.add(1)
	s.Close(Suspended, 2*time.Second)
	tf.add(1) // written while collie-agent is down (the agent was stopped, but say it flushed late)

	s = newShipper(t, srv, dir, tf.path)
	s.Start(Resumed)
	tf.add(1)
	s.Close(Finished, 2*time.Second)

	want := []string{"lifecycle:started", "msg 1", "msg 2", "msg 3", "lifecycle:suspended", "msg 4", "lifecycle:resumed", "msg 5", "lifecycle:finished"}
	if got := fc.labels(); !equal(got, want) {
		t.Fatalf("collie holds\n %v\nwant\n %v", got, want)
	}
}

func TestShipperStopsOnGone(t *testing.T) {
	fc := &fakeCollie{gone: true}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	tf := &testFile{t: t, path: filepath.Join(t.TempDir(), "uuid.jsonl")}
	tf.add(1)
	s := newShipper(t, srv, dir, tf.path)
	s.Start(Started)
	waitFor(t, "the shipper to stop", func() bool {
		select {
		case <-s.done:
			return true
		default:
			return false
		}
	})
	s.Close(Finished, time.Second)
	b, _ := os.ReadFile(filepath.Join(dir, StateFile))
	if !strings.Contains(string(b), `"gone":true`) {
		t.Fatalf("state does not say gone: %s", b)
	}
	// A restart does not try again.
	posts := fc.posts
	s = newShipper(t, srv, dir, tf.path)
	s.Start(Resumed)
	s.Close(Finished, time.Second)
	if fc.posts != posts {
		t.Fatalf("posted %d more times after a 410", fc.posts-posts)
	}
}

func TestShipperBatchLimits(t *testing.T) {
	fc := &fakeCollie{}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	tf := &testFile{t: t, path: filepath.Join(t.TempDir(), "uuid.jsonl")}
	tf.add(1200)
	// Big tool inputs: 30 events of ~60 KB do not fit in one 256 KB request.
	f, _ := os.OpenFile(tf.path, os.O_APPEND|os.O_WRONLY, 0o600)
	for i := 0; i < 30; i++ {
		line, _ := json.Marshal(map[string]any{"type": "assistant", "timestamp": "2026-12-01T17:00:00Z", "message": map[string]any{
			"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": fmt.Sprint(i), "name": "Write",
				"input": map[string]any{"content": strings.Repeat("x", 60*1024)}}}}})
		fmt.Fprintf(f, "%s\n", line)
	}
	f.Close()
	s := newShipper(t, srv, dir, tf.path)
	s.Start(Started)
	s.Close(Finished, 5*time.Second)
	if got := len(fc.events()); got != 1200+30+2 {
		t.Fatalf("collie holds %d events, want %d", got, 1232)
	}
	for i, c := range fc.chunks {
		if len(c) > MaxEvents {
			t.Errorf("batch %d has %d events", i+1, len(c))
		}
	}
	for i, b := range fc.bodies {
		if len(b) > 256*1024 {
			t.Errorf("request %d is %d bytes", i+1, len(b))
		}
	}
}
