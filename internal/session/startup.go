package session

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/transcript"
)

// screen keeps what an interactive agent wrote to its terminal since it started, or since poimo-agent last answered a
// dialog: the text of the question it stopped at, if it stops at one. It gets the raw output, so the last line counts
// before it ends.
type screen struct {
	mu   sync.Mutex
	raw  []byte
	last time.Time // when it last wrote anything
}

// maxScreen is how much of the output is kept: a few whole screens.
const maxScreen = 64 << 10

func newScreen(now time.Time) *screen { return &screen{last: now} }

func (s *screen) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = time.Now()
	s.raw = append(s.raw, b...)
	if cut := len(s.raw) - maxScreen; cut > 0 {
		if i := bytes.IndexByte(s.raw[cut:], '\n'); i >= 0 {
			cut += i + 1 // from a whole line on
		}
		s.raw = slices.Clone(s.raw[cut:])
	}
	return len(b), nil
}

// answered forgets the dialog that is being answered.
func (s *screen) answered() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.raw = nil
}

// lastWrite is when the agent last wrote anything.
func (s *screen) lastWrite() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// screenLines is how many lines of the screen are told: more than any startup question takes.
const screenLines = 40

// screenCleared are the control sequences that leave the whole screen blank: clear it, clear from its top corner to the
// end, reset the terminal, and change to or from its other screen.
var screenCleared = regexp.MustCompile(`\x1b\[2J|\x1b\[(?:1?(?:;1?)?)H(?:\x1b\[[0-9;]*m)*\x1b\[0?J|\x1bc|\x1b\[\?1049[hl]`)

// lines are the lines with something to read, without frames. One drawn again counts once, where it was drawn last.
func (s *screen) lines() []string {
	s.mu.Lock()
	raw := string(s.raw)
	s.mu.Unlock()
	if clears := screenCleared.FindAllStringIndex(raw, -1); len(clears) > 0 {
		raw = raw[clears[len(clears)-1][1]:] // what was erased is not on the screen
	}
	var out []string
	for _, line := range strings.FieldsFunc(raw, func(r rune) bool { return r == '\r' || r == '\n' }) {
		line = strings.ToValidUTF8(stripEscapes(line), "")
		line = strings.TrimFunc(line, func(r rune) bool {
			return r == '|' || r >= 0x2500 && r <= 0x259f || unicode.IsSpace(r) || unicode.IsControl(r) // box drawing and blocks
		})
		line = strings.Join(strings.Fields(line), " ")
		if !strings.ContainsFunc(line, unicode.IsLetter) {
			continue
		}
		if i := slices.Index(out, line); i >= 0 {
			out = slices.Delete(out, i, i+1)
		}
		out = append(out, line)
	}
	return out[max(0, len(out)-screenLines):]
}

// The startup rule: an interactive agent that showed no sign of work stuckAfter after it started is taken for stopped
// at a startup question once its terminal has been silent for stuckQuiet, with text on it.
const (
	stuckAfter = 2 * time.Minute
	stuckQuiet = 30 * time.Second
)

func (m *Manager) stuckAfter() time.Duration {
	if m.StuckAfter > 0 {
		return m.StuckAfter
	}
	return stuckAfter
}

func (m *Manager) stuckQuiet() time.Duration {
	if m.StuckQuiet > 0 {
		return m.StuckQuiet
	}
	return stuckQuiet
}

// stuck reports whether an agent that started then, and began to work or not, is stopped at a startup question. It
// recognises no question: the point is to catch the ones nobody has seen. A slow start is told by its redraws, at least
// one a second (measured with Claude Code 2.1.358), and a blank screen is no question.
func (m *Manager) stuck(now, started time.Time, began bool, s *screen) bool {
	if began || now.Sub(started) < m.stuckAfter() {
		return false
	}
	if now.Sub(s.lastWrite()) < m.stuckQuiet() { // a slow start that still redraws is never ended (D965)
		return false
	}
	return len(s.lines()) > 0
}

// startWatch tells whether an interactive agent began to work since it started: its hooks marked activity, or, with
// hooks turned off, its transcript grew. The idle file is no sign of work, and a resumed session's transcript is there
// from the start.
type startWatch struct {
	dir        string
	transcript func() string // its path, "" while there is none
	size       int64         // before the start
}

func watchStart(a Adapter, dir, agentSession string) startWatch {
	w := startWatch{dir: dir, transcript: func() string { return "" }}
	if src, ok := a.(TranscriptSource); ok && agentSession != "" {
		w.transcript = func() string { return src.TranscriptPath(agentSession) }
	}
	w.size = fileSize(w.transcript())
	return w
}

func (w startWatch) began() bool {
	return !mtime(filepath.Join(w.dir, ActivityFile)).IsZero() || fileSize(w.transcript()) > w.size
}

func fileSize(path string) int64 {
	if path == "" {
		return 0
	}
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// shortenedKey is an API key as Claude Code shows it, cut in the middle or at its start: what is left of it is still
// part of a secret, and no pattern of the redactor knows it.
var shortenedKey = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]*(?:\.{2,}|…)[A-Za-z0-9_-]*|(?:\.{3}|…)[A-Za-z0-9_-]{8,}`)

// stuckReason is why a session that stopped at a startup question ended, for poimo and the log: the text on its
// screen, without the person's home folder nor secrets, cut to what poimo takes. "" when there is no text.
func (m *Manager) stuckReason(s dispatch.Session, scr *screen) string {
	lines := scr.lines()
	if len(lines) == 0 {
		return ""
	}
	text := shortenedKey.ReplaceAllString(strings.Join(lines, " | "), transcript.Redacted)
	text = m.redactor(s).String(text)
	if home, err := os.UserHomeDir(); err == nil && len(home) > 1 {
		homes := []string{home}
		if real, err := filepath.EvalSymlinks(home); err == nil && real != home {
			homes = append(homes, real)
		}
		slices.SortFunc(homes, func(a, b string) int { return len(b) - len(a) }) // one may hold the other: /private/var, /var
		for _, h := range homes {
			text = regexp.MustCompile(regexp.QuoteMeta(filepath.Clean(h))+`(/|[^\w.-]|$)`).ReplaceAllString(text, "~$1")
		}
	}
	return machine.CutReason(agentTitle(s.Agent) + " stopped at a startup question: " + text)
}

// agentTitle is how people call an agent.
func agentTitle(agent string) string {
	if agent == "claude" {
		return "Claude Code"
	}
	return agent
}
