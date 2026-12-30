package session

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// stuckClaude replaces the fake claude with one stopped at a startup question nobody listed: it records the first byte
// typed, and ends well when it is told to stop, as a CLI may. With FAKE_STUCK_IDLE it touches the idle file, as its
// Notification hook does when a question waits.
func stuckClaude(t *testing.T, repo, out string) {
	t.Helper()
	script := "#!/bin/sh\nprev=''\nfor a in \"$@\"; do\n  if [ -n \"$FAKE_STUCK_IDLE\" ] && [ \"$prev\" = --settings ]; then touch \"$(dirname \"$a\")/idle\"; fi\n  prev=\"$a\"\ndone\nstty raw -echo\ntrap 'exit 0' TERM\n" +
		"printf '\\033[2GPick\\033[7Ga\\033[9Gcolor\\033[15Gscheme?\\r\\r\\n\\r\\r\\n \\342\\235\\257 Dark\\r\\r\\n   Light\\r\\r\\n\\r\\r\\n enter to confirm'\n" +
		"dd bs=1 count=1 of='" + filepath.Join(out, "typed") + "' 2>/dev/null &\nwait\nexit 1\n"
	// A background job of sh reads /dev/null unless told otherwise.
	script = strings.Replace(script, "2>/dev/null &", "2>/dev/null <&3 &", 1)
	script = strings.Replace(script, "stty raw", "exec 3<&0\nstty raw", 1)
	if err := os.WriteFile(filepath.Join(filepath.Dir(repo), "bin", "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// setDuration sets a duration of the manager by name, so these tests also build, and fail, on a poimo-agent without it.
func setDuration(m *Manager, field string, d time.Duration) {
	if f := reflect.ValueOf(m).Elem().FieldByName(field); f.IsValid() {
		f.SetInt(int64(d))
	}
}

// G526 C2 and C3: whatever ends a session stopped at a question poimo-agent does not know, nothing is typed into it and
// poimo hears what was asked.
func TestAnUnknownStartupQuestionGetsNoKey(t *testing.T) {
	for i, c := range []struct {
		name string
		set  func(m *Manager)
	}{
		{"the startup rule", func(m *Manager) {
			m.IdleTimeout = 5 * time.Second
			setDuration(m, "StuckAfter", 600*time.Millisecond)
			setDuration(m, "StuckQuiet", 300*time.Millisecond)
		}},
		{"the idle limit", func(m *Manager) { m.IdleTimeout = 600 * time.Millisecond }},
		{"marked done", func(m *Manager) { m.DoneQuiet = 600 * time.Millisecond }},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, api, repo, out := env(t)
			stuckClaude(t, repo, out)
			m.IdlePoll = 20 * time.Millisecond
			m.ExitGrace = 2 * time.Second
			c.set(m)
			id := int64(301 + i)
			done := make(chan struct{})
			begun := time.Now()
			if err := m.Start(t.Context(), session(id, "claude", repo, "auto"), func() { close(done) }); err != nil {
				t.Fatal(err)
			}
			if c.name == "marked done" {
				waitUntil(t, "the session to start", func() bool { s, _ := api.snapshot(); return len(s) > 0 })
				m.MarkDone(id)
			}
			if !finishesWithin(done, 15*time.Second) {
				t.Fatal("the session did not end")
			}
			if c.name == "the startup rule" && time.Since(begun) > 4*time.Second {
				t.Errorf("ended after %v: not by the startup rule", time.Since(begun))
			}
			if b, _ := os.ReadFile(filepath.Join(out, "typed")); len(b) > 0 {
				t.Errorf("typed %q into a question it does not know", b)
			}
			finished, reasons, _, _ := finishedEvents(api)
			if len(finished) != 1 || finished[0] == 0 {
				t.Fatalf("finished = %v, want one non-zero exit code", finished)
			}
			if want := "Claude Code stopped at a startup question: Pick a color scheme? | ❯ Dark | Light | enter to confirm"; reasons[0] != want {
				t.Errorf("reason = %q, want %q", reasons[0], want)
			}
			if api.failures[0] != nil {
				t.Errorf("failure = %+v, want none: it would stop the agent's work on the machine", api.failures[0])
			}
		})
	}
}

// A resumed session's transcript may end in the last run's API error. Nothing of this run stopped on it: telling the
// agent to go on would answer the question it is stopped at.
func TestAResumedSessionAtAQuestionIsNotToldToGoOn(t *testing.T) {
	m, api, repo, out, logs := apiErrorEnv(t, "9")
	m.APIErrorWaits = []time.Duration{time.Minute}
	suspend(t, m, session(311, "claude", repo, "auto"), func() bool { return strings.Contains(logs.String(), "stopped on an API error") })

	stuckClaude(t, repo, out)
	t.Setenv("FAKE_STUCK_IDLE", "1")
	next := &Manager{API: api, Dir: m.Dir, Log: m.Log, MaxConcurrency: 2, KillGrace: time.Second, RetryWait: time.Millisecond, ResumeURLWait: 5 * time.Second,
		IdlePoll: 20 * time.Millisecond, IdleTimeout: 10 * time.Second, APIErrorWaits: []time.Duration{50 * time.Millisecond}}
	allowFolders(next, filepath.Dir(repo))
	setDuration(next, "StuckAfter", 900*time.Millisecond)
	setDuration(next, "StuckQuiet", 300*time.Millisecond)
	next.Resume(context.Background(), &adopter{}, func(int64, string, string) {})
	next.Wait()

	if b, _ := os.ReadFile(filepath.Join(out, "typed")); len(b) > 0 {
		t.Errorf("typed %q into a question it does not know", b)
	}
	finished, reasons, _, _ := finishedEvents(api)
	if len(finished) != 1 || finished[0] == 0 || !strings.HasPrefix(reasons[0], "Claude Code stopped at a startup question: Pick a color scheme?") || api.failures[0] != nil {
		t.Errorf("finished = %v, reasons %q, failures %v; log:\n%s", finished, reasons, api.failures, logs.String())
	}
}
