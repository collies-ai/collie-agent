package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// endsAt runs the startup rule on a clock of its own, checked every 15 seconds as in production, for the 15 minutes the
// idle limit gives, and says how long after the start it ends the session (0: it does not).
func endsAt(text string, lastWrite, began func(at time.Duration) time.Duration) time.Duration {
	m := &Manager{}
	start := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	for at := time.Duration(0); at <= 15*time.Minute; at += 15 * time.Second {
		s := &screen{raw: []byte(text), last: start.Add(lastWrite(at))}
		b := began(at)
		if m.stuck(start.Add(at), start, b > 0 && at >= b, s) {
			return at
		}
	}
	return 0
}

func TestTheStartupRuleTellsAQuestionFromASlowStart(t *testing.T) {
	never := func(time.Duration) time.Duration { return 0 }
	after := func(d time.Duration) func(time.Duration) time.Duration {
		return func(time.Duration) time.Duration { return d }
	}
	until := func(d time.Duration) func(time.Duration) time.Duration { // redraws every moment until then
		return func(at time.Duration) time.Duration { return min(at, d) }
	}
	const question = "\x1b[2GPick a color scheme?\r\n"
	for name, c := range map[string]struct {
		text             string
		lastWrite, began func(time.Duration) time.Duration
		ends             time.Duration
	}{
		"a question shown at once":              {question, after(time.Second), never, 2 * time.Minute},
		"a question after a slow start":         {question, until(100 * time.Second), never, 135 * time.Second},
		"a start that keeps redrawing":          {question, until(time.Hour), never, 0},
		"a blank screen":                        {"\x1b[2J\x1b[?25l\r\n", after(time.Second), never, 0},
		"a screen with nothing to read":         {"\x1b7\x1b[r\x1b8 ───── 78 │\r\n", after(time.Second), never, 0},
		"it began to work":                      {question, after(time.Second), after(time.Second), 0},
		"a person answered before the time ran": {question, after(110 * time.Second), after(110 * time.Second), 0},
	} {
		if got := endsAt(c.text, c.lastWrite, c.began); got != c.ends {
			t.Errorf("%s: ended at %v, want %v", name, got, c.ends)
		}
	}
	// With the stop's own grace, a question shown at once is over within 3 minutes even on a check just missed.
	if worst := 2*time.Minute + 15*time.Second + (&Manager{}).killGrace(); worst > 3*time.Minute {
		t.Errorf("a stuck session may take %v to end", worst)
	}
}

func TestWhatCountsAsASignOfWork(t *testing.T) {
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	const id = "f0c15113-e42f-4e40-bd4f-396fa5f3124e"
	path := filepath.Join(config, "projects", "p", id+".jsonl")
	write := func(path, text string) {
		t.Helper()
		_ = os.MkdirAll(filepath.Dir(path), 0o700)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		_, _ = f.WriteString(text)
	}
	dir := t.TempDir()
	fresh := watchStart(Claude{}, dir, id)
	if fresh.began() {
		t.Error("a session that did nothing began to work")
	}
	write(path, "{}\n")
	if !fresh.began() {
		t.Error("a new transcript is no sign of work")
	}
	resumed := watchStart(Claude{}, dir, id)
	write(filepath.Join(dir, IdleFile), "")
	if resumed.began() {
		t.Error("a resumed session's old transcript, or the idle file, is taken for work")
	}
	write(path, "{}\n")
	if !resumed.began() {
		t.Error("a transcript that grew is no sign of work")
	}
	dir = t.TempDir()
	hooked := watchStart(Claude{}, dir, id)
	write(filepath.Join(dir, ActivityFile), "")
	if !hooked.began() {
		t.Error("the activity file is no sign of work")
	}
}

func TestTheStartupReasonIsReadableAndHidesWhatIsPrivate(t *testing.T) {
	home := filepath.Join(t.TempDir(), "ana")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	real, _ := filepath.EvalSymlinks(home)
	s := session(1, "claude", "/repo", "auto")
	reason := func(text string) string {
		scr := newScreen(time.Now())
		_, _ = scr.Write([]byte(text))
		return (&Manager{Secrets: []string{"machine-secret-1"}}).stuckReason(s, scr)
	}
	got := reason("\x1b7\x1b[r\x1b8\r\n╭─────╮\r\n│ \x1b[1mUse\x1b[8Gthis key?\x1b[0m │\r\n│     │\r\n" +
		" ANTHROPIC_API_KEY: sk-ant-...AbCdEfGhIjKlMnOpQrSt\r\n key …AbCdEfGhIjKlMnOpQrSt\r\n " + home + "/repo and " + real + "\r\n " + home + "-other\r\n machine-secret-1 cms_secret\r\n" +
		"❯ No\r\n❯ No\r\n╰─────╯\r\n Yes") // the last line never ended
	want := "Claude Code stopped at a startup question: Use this key? | ANTHROPIC_API_KEY: [REDACTED] | key [REDACTED] | ~/repo and ~ | " +
		home + "-other | [REDACTED] [REDACTED] | ❯ No | Yes"
	if got != want {
		t.Errorf("reason =\n%q, want\n%q", got, want)
	}
	if got := reason(" 78 \r\n────\r\n"); got != "" {
		t.Errorf("a screen with nothing to read gave %q", got)
	}
	for pad := range 4 {
		got := reason(strings.Repeat("x", pad) + strings.Repeat("語", 600))
		if len(got) > machine.FinishedReasonMax || len(got) < machine.FinishedReasonMax-3 || !utf8.ValidString(got) {
			t.Errorf("a long reason has %d bytes, valid %v", len(got), utf8.ValidString(got))
		}
	}
}

// Text the agent erased is not on the screen.
func TestAClearedScreenHasNoText(t *testing.T) {
	start := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	for name, clear := range map[string]string{
		"clear, home":             "\x1b[2J\x1b[H",
		"clear, scrollback, home": "\x1b[2J\x1b[3J\x1b[H",
		"home, clear to the end":  "\x1b[H\x1b[J",
		"home 1;1, reset colors":  "\x1b[1;1H\x1b[0m\x1b[0J",
		"reset":                   "\x1bc",
		"another screen":          "\x1b[?1049h",
	} {
		scr := newScreen(start)
		_, _ = scr.Write([]byte("Starting...\r\n" + clear))
		scr.last = start.Add(time.Second)
		if (&Manager{}).stuck(start.Add(135*time.Second), start, false, scr) {
			t.Errorf("%s: a blank screen is taken for a question: %q", name, scr.lines())
		}
		_, _ = scr.Write([]byte("Pick a color scheme?\r\n"))
		scr.last = start.Add(2 * time.Second)
		if got := strings.Join(scr.lines(), "|"); got != "Pick a color scheme?" || !(&Manager{}).stuck(start.Add(135*time.Second), start, false, scr) {
			t.Errorf("%s: a question drawn after it reads %q", name, got)
		}
	}
	// Clearing the rest of the screen below the text, or a line, leaves the text.
	scr := newScreen(start)
	_, _ = scr.Write([]byte("Pick a color scheme?\r\n\x1b[J\x1b[2K\x1b[3J"))
	if got := strings.Join(scr.lines(), "|"); got != "Pick a color scheme?" {
		t.Errorf("lines = %q", got)
	}
}

// What was on the screen before the last answer is not what the session is stopped at.
func TestTheScreenForgetsAnAnsweredDialog(t *testing.T) {
	scr := newScreen(time.Now())
	_, _ = scr.Write([]byte("Trust this repository?\r\n"))
	scr.answered()
	_, _ = scr.Write([]byte("Pick a color scheme?\r\n"))
	if got := strings.Join(scr.lines(), "|"); got != "Pick a color scheme?" {
		t.Errorf("lines = %q", got)
	}
	_, _ = scr.Write([]byte(strings.Repeat("line of text\r\n", maxScreen/10)))
	if len(scr.raw) > maxScreen {
		t.Errorf("%d bytes kept", len(scr.raw))
	}
}
