package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/transcript"
)

// maxRefusalResumes is how many times one session goes on after a run that ended on a refused step.
const maxRefusalResumes = 2

// notRun is a step the agent's CLI did not run: refused, since nobody can approve it in a headless session, or (Grok)
// a command that could not start.
type notRun struct {
	command string // the shell command; "" for another tool
	refused bool   // the CLI says it refused it
	err     string // what the CLI said, which may quote the command: only for the machine's log, redacted
	// programs are the names in command that may be told to poimo (commandPrograms), set once the run ended.
	programs []string
}

// name is the command as poimo may hear of it: its programs, without a single argument.
func (n notRun) name() string {
	if len(n.programs) == 0 {
		return "a shell command (left out here)"
	}
	return strings.Join(n.programs, ", ") + " (its arguments are left out)"
}

// refusalEnder is an agent whose headless run ends, as if all went well, when it refuses a step nobody can approve.
// EndedRefused says that is how a run ended: nothing the agent did follows the refusal.
type refusalEnder interface {
	EndedRefused(o Observed, exitCode int) bool
}

// goesOnAfterRefusal reports whether a run that ended by itself ended on a refusal, and the session can go on in the
// same conversation. Any other way to end wins, and poimo must still have work for the session.
func (m *Manager) goesOnAfterRefusal(s dispatch.Session, a Adapter, dir string, obs Observed, exitCode int) bool {
	re, ok := a.(refusalEnder)
	if !ok || !re.EndedRefused(obs, exitCode) || m.revokedNow() {
		return false
	}
	if authFailureOf(a, dir, obs, exitCode) != "" || usageLimitOf(a, dir, obs, exitCode) != nil {
		return false
	}
	if m.isDone(s.ID) {
		m.logf("session %d: %s refused a step; not resumed, collie says the session has nothing left to do", s.ID, a.Binary())
		return false
	}
	r, err := readMeta(dir)
	return err == nil && r.resumable() && a.HasTranscript(r.AgentSession) && r.RefusalResumes < maxRefusalResumes
}

// goOnAfterRefusal runs the agent again in the conversation of a run that ended on a refused step (end.again), in the
// same session: same worktree, token, slot, permission mode and transcript shipper, and no event for poimo. It returns
// what execute does, for the whole session so far. A stop, a shutdown or poimo having nothing left for the session,
// when they come between the two runs, end it there.
func (m *Manager) goOnAfterRefusal(ctx context.Context, s dispatch.Session, a Adapter, binary, dir, worktree string, emit func(string, func(context.Context) error), code int, last Observed, end ending) (int, Observed, ending, error) {
	ship := end.ship
	over := func(code int, obs Observed, end ending, err error) (int, Observed, ending, error) {
		m.closeTranscript(ctx, s.ID, ship, end.suspend)
		return code, obs, end, err
	}
	// interrupted is how the session ends when it was stopped or poimo-agent is shutting down.
	interrupted := func() (ending, bool) {
		if stopped := m.stopRequested(s.ID); stopped != "" {
			return ending{stopped: stopped, dropReview: true}, true
		}
		return ending{suspend: !m.revokedNow()}, ctx.Err() != nil
	}
	var rec worktreeMeta
	// Counted before the run, so that no restart of poimo-agent gives one back.
	if err := updateMeta(dir, func(r *worktreeMeta) {
		r.RefusalResumes++
		r.RefusalPending = true
		rec = *r
	}); err != nil {
		m.logf("session %d: not resumed after a refusal: writing the session record: %v", s.ID, err)
		return over(code, last, ending{}, nil)
	}
	m.logf("session %d: %s ended on a step it refused; resuming its conversation (%d of %d)", s.ID, a.Binary(), rec.RefusalResumes, maxRefusalResumes)
	if n := stopProcessesIn(ctx, worktree); n > 0 {
		m.logf("session %d: stopped %d process(es) the refused run left in its worktree", s.ID, n)
	}
	if m.isDone(s.ID) {
		return over(code, last, ending{}, nil)
	}
	if err := dropReview(dir); err != nil {
		return over(code, last, ending{reason: err.Error(), dropReview: true}, nil)
	}
	if e, ok := interrupted(); ok {
		return over(-1, last, e, nil)
	}
	code, obs, end, err := m.execute(ctx, s, a, binary, dir, worktree, &rec, emit, nil, &refusalResume{ship: ship})
	obs.MCPReached = obs.MCPReached || last.MCPReached
	var ns notStarted
	if !errors.As(err, &ns) {
		return code, obs, end, err
	}
	if e, ok := interrupted(); ok {
		return over(-1, obs, e, nil)
	}
	// Not a notStarted for the caller: the session did start, and poimo knows it.
	err = fmt.Errorf("could not go on after a refused command: %v", ns.error)
	return over(code, obs, ending{reason: err.Error()}, err)
}

// refusalResume is a run that goes on after a refused step, with the session's open transcript shipper.
type refusalResume struct{ ship *transcript.Shipper }

// dropReview removes the review a refused run left: only the run that ends the session gives its verdict.
func dropReview(dir string) error {
	if err := os.Remove(filepath.Join(dir, ReviewFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing the review of a refused run: %w", err)
	}
	return nil
}

// closeTranscript ends the session's transcript, suspended or finished.
func (m *Manager) closeTranscript(ctx context.Context, id int64, ship *transcript.Shipper, suspended bool) {
	state := transcript.Finished
	if suspended {
		state = transcript.Suspended
	}
	if ship.Close(state, m.transcriptFlush()) && !suspended {
		m.drainOutbox(ctx, id) // collie could not take it all in time: it goes on, apart from the session
	}
}

var (
	shellAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)
	programName     = regexp.MustCompile(`^[A-Za-z0-9._+@/-]{1,100}$`)
	// shellBuiltins are the shell's own commands a reason may name.
	shellBuiltins = []string{".", "[", "alias", "bg", "cd", "command", "echo", "eval", "exec", "exit", "export", "false", "kill", "popd", "printf",
		"pushd", "pwd", "read", "set", "source", "test", "time", "trap", "true", "type", "ulimit", "umask", "unset", "wait"}
)

// commandPrograms are the programs a shell command runs, at most three, for a text that leaves the machine. A command
// can hold a secret anywhere, so only a word where a command goes that names a program that exists (in path, a PATH, or
// inside worktree) or a shell builtin is one.
func commandPrograms(command, worktree, path string) []string {
	var out []string
	for _, w := range commandWords(command) {
		p := programOf(w, worktree, path)
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
		if len(out) == 3 {
			break
		}
	}
	return out
}

func programOf(word, worktree, path string) string {
	if slices.Contains(shellBuiltins, word) {
		return word
	}
	name := ""
	dirs := filepath.SplitList(path)
	if !strings.Contains(word, "/") {
		if word != "" && slices.ContainsFunc(dirs, func(d string) bool { return filepath.IsAbs(d) && executable(filepath.Join(d, word)) }) {
			name = word
		}
	} else {
		full := word
		if !filepath.IsAbs(full) {
			full = filepath.Join(worktree, word)
		}
		full = filepath.Clean(full)
		rel, err := filepath.Rel(worktree, full)
		switch {
		case !executable(full):
		case err == nil && filepath.IsLocal(rel):
			name = rel
		case slices.Contains(dirs, filepath.Dir(full)):
			name = filepath.Base(full)
		}
	}
	if !programName.MatchString(name) { // the name as it would be told, however long the path to it
		return ""
	}
	return name
}

func executable(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
}

// commandWords are the words of a shell command where a command goes: the first one, and the first after each &&, ||,
// ; and |, past any leading VAR=value. Quoted text is part of its word, operators in it included.
func commandWords(command string) []string {
	var (
		out     []string
		word    strings.Builder
		inWord  bool
		waiting = true // the next word is a command
	)
	end := func() {
		if !inWord {
			return
		}
		if w := word.String(); waiting && !shellAssignment.MatchString(w) {
			out = append(out, w)
			waiting = false
		}
		word.Reset()
		inWord = false
	}
	quote := rune(0)
	rs := []rune(command)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case quote != 0 && c == quote:
			quote = 0
		case c == '\\' && quote != '\'' && i+1 < len(rs):
			i++
			if rs[i] != '\n' {
				word.WriteRune(rs[i])
				inWord = true
			}
		case quote != 0:
			word.WriteRune(c)
		case c == '\'' || c == '"':
			quote, inWord = c, true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			end()
		case c == ';' || c == '|' || (c == '&' && i+1 < len(rs) && rs[i+1] == '&'):
			end()
			waiting = true
			if i+1 < len(rs) && rs[i+1] == c {
				i++
			}
		default:
			word.WriteRune(c)
			inWord = true
		}
	}
	if quote == 0 { // a quote left open: whatever follows it is not a word
		end()
	}
	return out
}
