package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/transcript"
)

// transcriptURL is a dispatch's transcript URL as collie answers it: seq compare-and-set, 409 on a gap, no
// Authorization header expected.
type transcriptURL struct {
	t      *testing.T
	mu     sync.Mutex
	acked  int64
	events []map[string]any
	posts  int
}

func (f *transcriptURL) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts++
	if a := r.Header.Get("Authorization"); a != "" {
		f.t.Errorf("Authorization header sent: %q", a)
	}
	if r.Method != http.MethodPost || r.URL.Path != "/transcripts/v1/cmt_test" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var body struct {
		Seq    int64            `json:"seq"`
		Events []map[string]any `json:"events"`
	}
	b, _ := io.ReadAll(r.Body)
	if json.Unmarshal(b, &body) != nil || body.Seq < 1 || len(body.Events) == 0 {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	switch {
	case body.Seq == f.acked+1:
		f.acked = body.Seq
		f.events = append(f.events, body.Events...)
	case body.Seq > f.acked+1:
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "gap", "acked_seq": f.acked})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"acked_seq": f.acked})
}

func (f *transcriptURL) stored() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

// exitedPID is the PID of a process that already exited (and was reaped).
func exitedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// claudeFixture copies the Claude Code transcript fixture and returns its path and how many events it holds.
func claudeFixture(t *testing.T) (string, int) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "transcript", "testdata", "claude.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	ad, n := transcript.NewClaude(), 0
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 8<<20)
	for sc.Scan() {
		n += len(ad.Parse(sc.Bytes()))
	}
	if n == 0 {
		t.Fatal("the fixture has no events")
	}
	return path, n
}

func shortWatch(t *testing.T) {
	old := shipWatchEvery
	shipWatchEvery = 20 * time.Millisecond
	t.Cleanup(func() { shipWatchEvery = old })
}

func TestShipStreamsATranscriptWithNoPairing(t *testing.T) {
	shortWatch(t)
	h := newHarness(t, "linux")
	fu := &transcriptURL{t: t}
	srv := httptest.NewServer(fu)
	defer srv.Close()
	path, n := claudeFixture(t)
	url := srv.URL + "/transcripts/v1/cmt_test"

	if code := h.run("ship", "--url", url, "--file", path, "--pid", itoa(exitedPID(t))); code != 0 {
		t.Fatalf("ship = %d: %s", code, h.err)
	}
	got := fu.stored()
	if len(got) != n+2 {
		t.Fatalf("stored %d events, want %d (the transcript's %d plus started and finished)", len(got), n+2, n)
	}
	if got[0]["type"] != transcript.Lifecycle || got[0]["state"] != transcript.Started {
		t.Errorf("first event: %v", got[0])
	}
	if last := got[len(got)-1]; last["type"] != transcript.Lifecycle || last["state"] != transcript.Finished {
		t.Errorf("last event: %v", last)
	}
	// No pairing, settings or profile lock were touched; the outbox is gone once everything is shipped.
	for _, f := range []string{"credentials.json", "run.lock", "settings.json"} {
		if _, err := os.Stat(filepath.Join(h.base, "poimo-agent", f)); err == nil {
			t.Errorf("%s was created", f)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(h.base, "poimo-agent", "ship")); len(entries) != 0 {
		t.Errorf("ship dir left: %v", entries)
	}
	if strings.Contains(h.err.String(), "cmt_test") {
		t.Errorf("the URL was logged: %s", h.err)
	}
}

func TestASecondShipOfTheSameURLHandsOverAndExits(t *testing.T) {
	shortWatch(t)
	h := newHarness(t, "linux")
	fu := &transcriptURL{t: t}
	srv := httptest.NewServer(fu)
	defer srv.Close()
	path, _ := claudeFixture(t)
	url := srv.URL + "/transcripts/v1/cmt_test"

	// Another ship of this URL holds its lock.
	sum := shipDirFor(t, h, url)
	if err := os.MkdirAll(sum, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(sum, shipLockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	done := make(chan int, 1)
	go func() { done <- h.run("ship", "--url", url, "--file", path) }()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("second ship = %d: %s", code, h.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second ship did not exit")
	}
	if fu.posts != 0 {
		t.Errorf("the second ship posted %d batches", fu.posts)
	}
	// The holder is told which transcript to follow now (Claude's clear starts a new file).
	if b, _ := os.ReadFile(filepath.Join(sum, shipPathFile)); string(b) != path {
		t.Errorf("handed over %q, want %q", b, path)
	}
}

func shipDirFor(t *testing.T, h *harness, url string) string {
	t.Helper()
	return filepath.Join(h.base, "poimo-agent", "ship", shipKey(url))
}

func TestShipHook(t *testing.T) {
	type call struct{ argv []string }
	tree := map[int]Process{
		100: {PPID: 90, Name: "sh", Args: []string{"/bin/sh", "-c", "poimo-agent ship --hook"}},
		90:  {PPID: 80, Name: "claude", Args: []string{"claude", "-p", "hi"}},
		80:  {PPID: 1, Name: "zsh", Args: []string{"-zsh"}},
		// A node-run claude, and a tree with no claude at all.
		200: {PPID: 190, Name: "bash", Args: []string{"bash", "-c", "x"}},
		190: {PPID: 1, Name: "node", Args: []string{"/usr/bin/node", "--no-warnings", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"}},
		300: {PPID: 290, Name: "sh", Args: []string{"sh"}},
		290: {PPID: 1, Name: "node", Args: []string{"node", "server.js"}},
	}
	input := `{"session_id":"abc","transcript_path":"/home/ana/.claude/projects/x/abc.jsonl","source":"startup","hook_event_name":"SessionStart"}`
	for _, tc := range []struct {
		name, env, input string
		ppid             int
		want             []string // nil: nothing started
	}{
		{"no URL", "", input, 100, nil},
		{"under sh under claude", "https://poimo.test/transcripts/v1/cmt_x", input, 100,
			[]string{"ship", "--agent", "claude", "--file", "/home/ana/.claude/projects/x/abc.jsonl", "--pid", "90"}},
		{"node claude", "https://poimo.test/transcripts/v1/cmt_x", input, 200,
			[]string{"ship", "--agent", "claude", "--file", "/home/ana/.claude/projects/x/abc.jsonl", "--pid", "190"}},
		{"no claude ancestor", "https://poimo.test/transcripts/v1/cmt_x", input, 300,
			[]string{"ship", "--agent", "claude", "--file", "/home/ana/.claude/projects/x/abc.jsonl"}},
		{"resume", "https://poimo.test/transcripts/v1/cmt_x", strings.Replace(input, "startup", "resume", 1), 100,
			[]string{"ship", "--agent", "claude", "--file", "/home/ana/.claude/projects/x/abc.jsonl", "--pid", "90", "--from-end"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "linux")
			var calls []call
			h.app.Getenv = func(k string) string {
				if k == TranscriptURLEnv {
					return tc.env
				}
				return os.Getenv(k)
			}
			h.app.Stdin = strings.NewReader(tc.input)
			h.app.Getppid = func() int { return tc.ppid }
			h.app.ReadProcess = func(pid int) (Process, error) {
				p, ok := tree[pid]
				if !ok {
					return Process{}, os.ErrNotExist
				}
				return p, nil
			}
			h.app.StartDetached = func(argv []string) error { calls = append(calls, call{argv}); return nil }
			if code := h.run("ship", "--hook"); code != 0 {
				t.Fatalf("ship --hook = %d: %s", code, h.err)
			}
			if h.out.Len() != 0 {
				t.Errorf("printed %q", h.out)
			}
			switch {
			case tc.want == nil && len(calls) != 0:
				t.Errorf("started %v", calls)
			case tc.want != nil && (len(calls) != 1 || !slices.Equal(calls[0].argv, tc.want)):
				t.Errorf("started %v, want %v", calls, tc.want)
			}
			for _, c := range calls {
				if strings.Contains(strings.Join(c.argv, " "), "cmt_x") {
					t.Errorf("the URL is in argv: %v", c.argv)
				}
			}
		})
	}
}

func TestShipPrintHook(t *testing.T) {
	h := newHarness(t, "linux")
	if code := h.run("ship", "--print-hook"); code != 0 {
		t.Fatalf("= %d", code)
	}
	var v map[string]any
	if err := json.Unmarshal(h.out.Bytes(), &v); err != nil || !strings.Contains(h.out.String(), `"command":"poimo-agent ship --hook"`) {
		t.Errorf("%q: %v", h.out, err)
	}
}

func TestShipUsage(t *testing.T) {
	h := newHarness(t, "linux")
	t.Setenv(TranscriptURLEnv, "")
	for _, args := range [][]string{
		{"ship", "--file", "x"},
		{"ship", "--url", "https://poimo.test/t/cmt_x"},
		{"ship", "--url", "ftp://poimo.test/t/cmt_x", "--file", "x"},
		{"ship", "--url", "https://poimo.test/t/cmt_x", "--file", "x", "--agent", "grok"},
	} {
		if code := h.run(args...); code != exitUsage {
			t.Errorf("%v = %d", args, code)
		}
		if strings.Contains(h.err.String(), "cmt_x") {
			t.Errorf("%v echoed the URL: %s", args, h.err)
		}
	}
}

// The real process table: from the test process up, every ancestor reads, and none of them is taken for claude unless
// it is one.
func TestReadProcessWalksTheRealTree(t *testing.T) {
	pid := os.Getpid()
	for i := 0; i < maxAncestors && pid > 1; i++ {
		p, err := readProcess(pid)
		if err != nil {
			// A sandbox may forbid ps or /proc: the hook then starts ship without --pid (its idle timeout).
			t.Skipf("the process table cannot be read here (pid %d): %v", pid, err)
		}
		if i == 0 && !strings.Contains(p.Name, "test") && !strings.Contains(strings.Join(p.Args, " "), "test") {
			t.Errorf("own process read as %+v", p)
		}
		pid = p.PPID
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// R1-2 of PR 81: a running ship is handed a new transcript by a second invocation (Claude's clear) and is stopped
// right away: the new file's events are shipped too, before finished.
func TestShipFollowsAHandedOverTranscriptOnAQuickExit(t *testing.T) {
	shortWatch(t)
	h := newHarness(t, "linux")
	fu := &transcriptURL{t: t}
	srv := httptest.NewServer(fu)
	defer srv.Close()
	path, n := claudeFixture(t)
	url := srv.URL + "/transcripts/v1/cmt_test"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.app.Context = ctx
	done := make(chan int, 1)
	go func() { done <- h.app.Run([]string{"ship", "--url", url, "--file", path}) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(fu.stored()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the first ship posted nothing")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cleared := filepath.Join(t.TempDir(), "cleared.jsonl")
	line, _ := json.Marshal(map[string]any{"type": "user", "timestamp": "2026-12-21T15:00:00Z",
		"message": map[string]any{"role": "user", "content": "after clear"}})
	if err := os.WriteFile(cleared, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	h2 := newHarness(t, "linux")
	t.Setenv("COLLIE_AGENT_CONFIG_DIR", h.base) // the same machine as the running ship
	if code := h2.run("ship", "--url", url, "--file", cleared); code != 0 {
		t.Fatalf("second ship = %d: %s", code, h2.err)
	}
	cancel() // SIGTERM before the two-second flush
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("ship = %d", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("ship did not stop")
	}
	got := fu.stored()
	if len(got) != n+3 {
		t.Fatalf("stored %d events, want %d (started, the transcript's %d, the cleared one's message, finished)", len(got), n+3, n)
	}
	if got[n+1]["type"] != transcript.UserMessage || got[n+1]["text"] != "after clear" {
		t.Errorf("event %d: %v", n+1, got[n+1])
	}
	if last := got[n+2]; last["state"] != transcript.Finished {
		t.Errorf("last event: %v", last)
	}
}
