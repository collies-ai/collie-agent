package transcript

import (
	"context"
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
	// urlPath, when set, makes it a dispatch's transcript URL instead: that path, with no Authorization header.
	urlPath string
}

func (f *fakeCollie) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := io.ReadAll(r.Body)
	f.posts++
	n := f.posts
	f.bodies = append(f.bodies, string(b))
	wantAuth, wantPath := "Bearer machine-token", "/machine/v1/sessions/7/transcript"
	if f.urlPath != "" {
		wantAuth, wantPath = "", f.urlPath
	}
	if r.Header.Get("Authorization") != wantAuth || r.URL.Path != wantPath {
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

	// The next post is stored but its answer is lost, and poimo-agent crashes right then: the batch saved on disk is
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
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the outbox of a finished session with everything acked is still there: %v", err)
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
	tf.add(1) // written while poimo-agent is down (the agent was stopped, but say it flushed late)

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
	b, _ := os.ReadFile(filepath.Join(dir, StateFile))
	if !strings.Contains(string(b), `"gone":true`) {
		t.Fatalf("state does not say gone: %s", b)
	}
	// A restart (the session resumed) does not try again.
	posts := fc.posts
	s = newShipper(t, srv, dir, tf.path)
	s.Start(Resumed)
	s.Close(Finished, time.Second)
	if fc.posts != posts {
		t.Fatalf("posted %d more times after a 410", fc.posts-posts)
	}
	// Once the session finishes there is nothing left to keep.
	s2 := newShipper(t, srv, dir, tf.path)
	s2.Drain(context.Background())
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("outbox left after a 410 and the end: %v", err)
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

// assistantBlock is a Claude Code assistant line: one content block of message id, with the message's usage so far.
func assistantBlock(id, text string, out int) string {
	b, _ := json.Marshal(map[string]any{"type": "assistant", "timestamp": "2026-12-01T17:00:00Z", "message": map[string]any{
		"id": id, "role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}},
		"usage": map[string]any{"input_tokens": 1, "output_tokens": out}}})
	return string(b) + "\n"
}

// A restart between two blocks of one message: the adapter is brought back to where it was, so the message's usage
// (unchanged) is not sent again.
func TestShipperRestartKeepsTheAdapterState(t *testing.T) {
	fc := &fakeCollie{}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "uuid.jsonl")
	if err := os.WriteFile(path, []byte(assistantBlock("msg_1", "one", 5)), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newShipper(t, srv, dir, path)
	s.Start(Started)
	s.Close(Suspended, 2*time.Second)
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	fmt.Fprint(f, assistantBlock("msg_1", "two", 5)+assistantBlock("msg_1", "three", 9))
	f.Close()
	s = newShipper(t, srv, dir, path)
	s.Start(Resumed)
	s.Close(Finished, 2*time.Second)

	var got []string
	for _, e := range fc.events() {
		switch e["type"] {
		case AssistantMessage:
			got = append(got, e["text"].(string))
		case Usage:
			got = append(got, fmt.Sprint("usage:", e["output_tokens"]))
		case Lifecycle:
			got = append(got, "lifecycle:"+e["state"].(string))
		}
	}
	want := []string{"lifecycle:started", "one", "usage:5", "lifecycle:suspended", "two", "three", "usage:9", "lifecycle:resumed", "lifecycle:finished"}
	if !equal(got, want) {
		t.Fatalf("collie holds\n %v\nwant\n %v", got, want)
	}
}

// collie loses batches holding lifecycle events (the first one, then the closing one): they are sent again as they
// were cut, lifecycle events included.
func TestShipperResendsLifecycleEventsAfterAGap(t *testing.T) {
	fc := &fakeCollie{fail: map[int]int{}, store: map[int]bool{}}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	tf := &testFile{t: t, path: filepath.Join(t.TempDir(), "uuid.jsonl")}
	tf.add(1)
	s := newShipper(t, srv, dir, tf.path)
	s.Start(Started)
	waitFor(t, "the first batch", func() bool { return len(fc.labels()) >= 2 })
	// The batch with lifecycle:started is lost.
	fc.mu.Lock()
	fc.forget = fc.posts + 1
	fc.mu.Unlock()
	tf.add(1)
	waitFor(t, "the resend", func() bool { return len(fc.labels()) >= 3 && fc.conflicts > 0 })
	// While closing, the last acked batch is lost too: the closing post gets a 409.
	fc.mu.Lock()
	fc.forget = fc.posts + 1
	fc.mu.Unlock()
	tf.add(1)
	s.Close(Finished, 3*time.Second)

	want := []string{"lifecycle:started", "msg 1", "msg 2", "msg 3", "lifecycle:finished"}
	if got := fc.labels(); !equal(got, want) || fc.conflicts < 2 {
		t.Fatalf("collie holds %v (%d conflicts), want %v", got, fc.conflicts, want)
	}
}

// The session finishes while collie cannot be reached: Close leaves the batches in the outbox (finished event
// included) and Drain, later, delivers them and removes it.
func TestAFinishedSessionsOutboxIsDrainedLater(t *testing.T) {
	fc := &fakeCollie{fail: map[int]int{}, store: map[int]bool{}}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "outbox")
	tf := &testFile{t: t, path: filepath.Join(t.TempDir(), "uuid.jsonl")}
	tf.add(3)
	for i := 1; i <= 1000; i++ {
		fc.fail[i] = 503
	}
	s := newShipper(t, srv, dir, tf.path)
	s.Start(Started)
	if !s.Close(Finished, 100*time.Millisecond) {
		t.Fatal("Close says everything was sent")
	}
	if len(fc.events()) != 0 {
		t.Fatal("collie got events while down")
	}
	tf.add(1) // written after the end: never read
	fc.mu.Lock()
	fc.fail = map[int]int{}
	fc.mu.Unlock()
	d := &Shipper{SessionID: 7, Dir: dir, API: s.API, Logf: t.Logf, RetryMin: time.Millisecond}
	d.Drain(context.Background())

	want := []string{"lifecycle:started", "msg 1", "msg 2", "msg 3", "lifecycle:finished"}
	if got := fc.labels(); !equal(got, want) {
		t.Fatalf("collie holds %v, want %v", got, want)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("outbox left: %v", err)
	}
}

// A crash right after a batch is written to the outbox, before the state is saved: the batch is not cut again.
func TestABatchWrittenBeforeACrashIsNotCutAgain(t *testing.T) {
	fc := &fakeCollie{fail: map[int]int{1: 503, 2: 503, 3: 503}, store: map[int]bool{}}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	tf := &testFile{t: t, path: filepath.Join(t.TempDir(), "uuid.jsonl")}
	tf.add(2)
	s := newShipper(t, srv, dir, tf.path)
	s.RetryMin, s.RetryMax = time.Hour, time.Hour
	s.Start(Started)
	waitFor(t, "a post", func() bool { fc.mu.Lock(); defer fc.mu.Unlock(); return fc.posts >= 1 })
	s.kill()
	// The state as it was before the batch with the messages was cut.
	if err := os.WriteFile(filepath.Join(dir, StateFile), []byte(`{"acked_seq":0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// And a half-written batch at the end of the log.
	f, _ := os.OpenFile(filepath.Join(dir, LogFile), os.O_APPEND|os.O_WRONLY, 0o600)
	fmt.Fprint(f, `{"seq":9,"end":{"offs`)
	f.Close()
	fc.mu.Lock()
	fc.fail = map[int]int{}
	fc.mu.Unlock()
	s = newShipper(t, srv, dir, tf.path)
	s.Start(Resumed)
	s.Close(Finished, 2*time.Second)
	want := []string{"lifecycle:started", "msg 1", "msg 2", "lifecycle:resumed", "lifecycle:finished"}
	if got := fc.labels(); !equal(got, want) {
		t.Fatalf("collie holds %v, want %v", got, want)
	}
}

// A shipper that starts From the size of a transcript earlier sessions shipped sends only what is added after it, and
// still redacts a credential those earlier lines carried.
func TestShipperStartsFromWhereAnEarlierSessionLeftTheTranscript(t *testing.T) {
	fc := &fakeCollie{}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	tf := &testFile{t: t, path: filepath.Join(t.TempDir(), "uuid.jsonl")}
	tf.add(3)
	fi, err := os.Stat(tf.path)
	if err != nil {
		t.Fatal(err)
	}
	s := newShipper(t, srv, t.TempDir(), tf.path)
	s.From = fi.Size()
	s.Start(Started)
	tf.add(2)
	s.Close(Finished, 2*time.Second)

	want := append([]string{"lifecycle:started"}, tf.labels(4, 5)...)
	want = append(want, "lifecycle:finished")
	if got := fc.labels(); !equal(got, want) {
		t.Fatalf("collie holds %v, want %v", got, want)
	}
}

// With Relocate, a shipper follows the transcript Locate names once it changes, from its start: the fresh session
// started after a resume that failed.
func TestShipperRelocatesToTheFreshSessionsTranscript(t *testing.T) {
	fc := &fakeCollie{}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	old := &testFile{t: t, path: filepath.Join(dir, "old.jsonl")}
	old.add(2)
	fi, _ := os.Stat(old.path)
	fresh := &testFile{t: t, path: filepath.Join(dir, "fresh.jsonl"), n: 10}

	var mu sync.Mutex
	current := old.path
	s := newShipper(t, srv, t.TempDir(), "")
	s.Locate = func() string {
		mu.Lock()
		defer mu.Unlock()
		if _, err := os.Stat(current); err != nil {
			return ""
		}
		return current
	}
	s.From, s.Relocate = fi.Size(), true
	s.Start(Started)
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	current = fresh.path
	mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	fresh.add(2)
	s.Close(Finished, 2*time.Second)

	want := append([]string{"lifecycle:started"}, fresh.labels(11, 12)...)
	want = append(want, "lifecycle:finished")
	if got := fc.labels(); !equal(got, want) {
		t.Fatalf("collie holds %v, want %v", got, want)
	}
}

// A shipper posting to a dispatch's transcript URL (machine.TranscriptURL) ships exactly once like one posting to the
// machine endpoint, and stops by itself (Done) once the URL is refused.
func TestShipperToATranscriptURL(t *testing.T) {
	fc := &fakeCollie{urlPath: "/transcripts/v1/cmt_x", forget: 3}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	tf := &testFile{t: t, path: filepath.Join(t.TempDir(), "uuid.jsonl")}
	tf.add(3)
	s := newShipper(t, srv, t.TempDir(), tf.path)
	s.SessionID = 0
	s.API = &machine.TranscriptURL{URL: srv.URL + "/transcripts/v1/cmt_x"}
	s.Start(Started)
	waitFor(t, "the first messages", func() bool { return len(fc.labels()) >= 4 })
	tf.add(2)
	waitFor(t, "the next messages", func() bool { return len(fc.labels()) >= 6 })
	if pending := s.Close(Finished, 2*time.Second); pending {
		t.Fatal("batches left unsent")
	}
	want := append(append([]string{"lifecycle:started"}, tf.labels(1, 5)...), "lifecycle:finished")
	if got := fc.labels(); !equal(got, want) {
		t.Errorf("stored %v\nwant %v", got, want)
	}

	// A refused URL (here: a wrong path answers 404) is gone: the shipper stops on its own.
	tf2 := &testFile{t: t, path: filepath.Join(t.TempDir(), "uuid.jsonl")}
	tf2.add(1)
	s2 := newShipper(t, srv, t.TempDir(), tf2.path)
	s2.API = &machine.TranscriptURL{URL: srv.URL + "/transcripts/v1/cmt_other"}
	s2.Start(Started)
	select {
	case <-s2.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the shipper did not stop on a refused URL")
	}
	s2.Close(Finished, time.Second)
}

// R1-2 of PR 81: a new transcript (Claude's clear, handed over by a second `ship`) while events of the old one still
// wait in the buffer, then an immediate close: both files are shipped, the old one first.
func TestShipperRelocatesWithEventsStillBuffered(t *testing.T) {
	fc := &fakeCollie{}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	old := &testFile{t: t, path: filepath.Join(dir, "old.jsonl")}
	old.add(1)
	fresh := &testFile{t: t, path: filepath.Join(dir, "new.jsonl"), n: 10}
	fresh.add(2)
	var mu sync.Mutex
	current := old.path
	s := newShipper(t, srv, t.TempDir(), "")
	s.Relocate = true
	s.FlushEvery = time.Hour // the old file's event stays buffered
	s.Locate = func() string { mu.Lock(); defer mu.Unlock(); return current }
	s.Start(Started)
	waitFor(t, "started", func() bool { return len(fc.labels()) >= 1 })
	time.Sleep(50 * time.Millisecond) // the old file is read into the buffer
	mu.Lock()
	current = fresh.path
	mu.Unlock()
	if pending := s.Close(Finished, 2*time.Second); pending {
		t.Fatal("batches left unsent")
	}
	want := append(append(append([]string{"lifecycle:started"}, old.labels(1, 1)...), fresh.labels(11, 12)...), "lifecycle:finished")
	if got := fc.labels(); !equal(got, want) {
		t.Errorf("stored %v\nwant %v", got, want)
	}
}

// R1-3 of PR 81: Close is bounded by its timeout even while a post hangs on a slow collie, and what was left is in the
// outbox, lifecycle event included, for a later run.
func TestShipperCloseIsBoundedByAStalledPost(t *testing.T) {
	release := make(chan struct{})
	var posts sync.WaitGroup
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		defer posts.Done()
		select {
		case <-r.Context().Done():
		case <-release:
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer func() { close(release); srv.Close() }()
	tf := &testFile{t: t, path: filepath.Join(t.TempDir(), "uuid.jsonl")}
	tf.add(3)
	s := newShipper(t, srv, t.TempDir(), tf.path)
	s.Start(Started)
	time.Sleep(100 * time.Millisecond) // the first post is in flight
	start := time.Now()
	if pending := s.Close(Finished, 300*time.Millisecond); !pending {
		t.Error("nothing was left unsent")
	}
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Errorf("Close took %s with a 300ms timeout", took)
	}
	log, err := os.ReadFile(filepath.Join(s.Dir, LogFile))
	if err != nil || !strings.Contains(string(log), `"state":"finished"`) || !strings.Contains(string(log), "msg 3") {
		t.Errorf("outbox: %s %v", log, err)
	}
}
