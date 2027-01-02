package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/creack/pty"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/transcript"
)

// ReviewFile is where a review agent that takes an output schema writes its answer, in the session dir.
const ReviewFile = "review.json"

// agentLog is what the agent prints, in the session dir. It is opened for appending: a resumed run goes on in it.
const agentLog = "agent.log"

// TokenEnv is the environment variable that carries the session token to the agent: the MCP config references it.
const TokenEnv = "POIMO_SESSION_TOKEN"

// sessionVars sets each of a session's variables under its POIMO_ name and under the COLLIE_ name it had before the
// rename to poimo (goal 255), so a person's session_setup script, hook or gh wrapper that reads COLLIE_* keeps working
// and poimo's prompts can name either while machines update.
func sessionVars(pairs ...string) []string {
	env := make([]string, 0, len(pairs))
	for i := 0; i+1 < len(pairs); i += 2 {
		env = append(env, "POIMO_"+pairs[i]+"="+pairs[i+1], "COLLIE_"+pairs[i]+"="+pairs[i+1])
	}
	return env
}

// API is the part of the machine API a session needs.
type API interface {
	RenewSessionToken(ctx context.Context, sessionID int64) (time.Time, error)
	SessionStarted(ctx context.Context, sessionID int64, sessionURL string, agent *machine.AgentStart, githubLogin string) error
	// reason says why the session failed when poimo-agent knows (collie's MCP was not available in it), or "".
	SessionFinished(ctx context.Context, sessionID int64, agent string, exitCode int, usage *machine.Usage, review json.RawMessage, reason string, failure *machine.Failure) error
	// The test accounts a QA session's task names, while it holds it.
	TestAccounts(ctx context.Context, sessionID int64) ([]machine.TestAccount, error)
	// Resuming after a restart: a new token for a session collie still holds, and the suspend/resume events.
	ReissueSessionToken(ctx context.Context, sessionID int64) (*machine.Reissued, error)
	SessionSuspended(ctx context.Context, sessionID int64) error
	SessionResumed(ctx context.Context, sessionID int64, sessionURL string) error
	SessionResumeFailed(ctx context.Context, sessionID int64, reason string) error
}

// Adopter takes a resumed session into the dispatcher's count: it shows in the heartbeat's running sessions and holds
// a slot like any other. done frees it.
type Adopter interface {
	Adopt(sessionID, runnerID int64, purpose string) (done func(), err error)
}

// ResumeNote is told what happened to each session found at startup: status "resuming", "resumed" or "failed" (with
// the reason).
type ResumeNote func(sessionID int64, status, reason string)

// Manager runs sessions. It implements dispatch.Sessions.
type Manager struct {
	API API
	// Dir holds one directory per session (0700): its worktree, the agent's log and private files such as the MCP
	// config. It is the profile's "sessions" directory.
	Dir string
	Log *log.Logger
	// MaxConcurrency caps the sessions running at once (the dispatcher checks it too, before acking). Sessions of an
	// uncapped purpose (dispatch.Uncapped: reviews) do not count against it, as in the dispatcher and in collie.
	MaxConcurrency int
	// Adapters and LookPath are replaced by tests.
	Adapters map[string]Adapter
	LookPath func(string) (string, error)
	// KillGrace is how long a stopped agent gets between SIGTERM and SIGKILL.
	KillGrace time.Duration
	// RenewBefore is how long before the token expires it is renewed.
	RenewBefore time.Duration
	// RetryWait is the pause between attempts to report an event; tests shorten it.
	RetryWait time.Duration
	// IdleTimeout is how long an interactive agent (Claude Code) may sit idle, waiting for input with nothing to do,
	// before it is ended. Default 15 minutes. IdlePoll is how often that is checked, and ExitGrace how long the agent
	// gets to exit after its exit command is typed (default 30 seconds) before it is stopped.
	IdleTimeout time.Duration
	IdlePoll    time.Duration
	// BusyCap is how long an interactive agent whose turn stopped is kept alive while a background command it started
	// still runs (busy: a `sleep`, a test run, a model check). Once its turn has been stopped that long it is ended
	// anyway and its process tree killed, so a command that never ends (a dev server, tail -f) cannot hold the session
	// forever. Default 2 hours, the cap collie applies to the lease of a busy session's task.
	BusyCap time.Duration
	// DoneQuiet is how long an interactive agent whose hooks never ran must write nothing before a session collie marked
	// done (MarkDone) is taken for idle. Default 30 seconds.
	DoneQuiet time.Duration
	// StuckAfter is how long after its start an interactive agent that never began to work may be ended as stopped at a
	// startup question (default 2 minutes), and StuckQuiet how long its terminal must have been silent by then (default 30
	// seconds).
	StuckAfter time.Duration
	StuckQuiet time.Duration
	// Setup is the local config's session_setup: a command per purpose run in the worktree before the agent starts.
	Setup map[string]string
	// RepoSetup is the local config's repo_setup: the repos whose own setup command (RepoSetupFile) runs in a new
	// worktree, after Setup and before the agent starts. None by default.
	RepoSetup config.RepoSetup
	// GitHubLoginTimeout is how long the started event waits for gh to tell the session's GitHub login (githubLogin)
	// before it goes out without one. Default 5 seconds.
	GitHubLoginTimeout time.Duration
	// PhoneNotifications lets Claude Code sessions push to the person's phone (settings phone_notifications).
	PhoneNotifications bool
	// RemoteControl starts Claude Code sessions with Remote Control (settings remote_control).
	RemoteControl bool
	// AnswerSettle is how long the answer to a startup dialog waits once the dialog showed (default 500ms), and
	// AnswerKeyGap the pause between its keys (default 150ms).
	AnswerSettle time.Duration
	AnswerKeyGap time.Duration
	ExitGrace    time.Duration
	// APIErrorWaits are the retries of an interactive agent whose turn stopped on a passing API error (APIErrorReader):
	// how long to wait before each one, when poimo-agent tells it to go on as a person would. A turn that stops on one
	// again after the last retry ends the session. Default 30 seconds, 2 minutes and 5 minutes.
	APIErrorWaits []time.Duration
	// ResumeURLWait is how long a resumed interactive agent gets to show its session link before the resumed event goes
	// out without one (default 30 seconds).
	ResumeURLWait time.Duration
	// Secrets are redacted from every transcript shipped to collie, besides the session's own token: the machine
	// token. TranscriptFlush is how long a session that ends waits for the rest of its transcript to ship (default 5s)
	// before that goes on in the background. TranscriptDir holds each session's transcript outbox, outside its session
	// dir so it outlives the session (default: "transcripts" next to Dir).
	Secrets         []string
	TranscriptFlush time.Duration
	TranscriptDir   string
	// CoordinatorSessions is the allow-list of the coordinator agent sessions that may be resumed (default:
	// CoordinatorSessionsFile next to Dir, in the profile's config dir).
	CoordinatorSessions *CoordinatorSessions
	// QA is what QA sessions run with. Nil: their offers are declined.
	QA *QA

	mu       sync.Mutex
	running  map[int64]bool        // session id → whether it counts against MaxConcurrency
	done     map[int64]bool        // running sessions collie said have nothing left to do (MarkDone)
	stopping map[int64]string      // running sessions collie asked to stop now, with its reason (Stop)
	stops    map[int64]chan string // where each running session's execute hears Stop (buffer 1)
	busy     map[int64]time.Time   // running sessions kept alive by a background command, since when
	// agentSessions are the agent session ids running coordinator sessions hold, so two never run one at once.
	agentSessions map[string]bool
	qaSecrets     map[int64][]string             // running QA sessions' test accounts
	qaRedactors   map[int64]*transcript.Redactor // theirs, one for all of a session: it learns the passwords made in it
	blocks        map[string]agentBlock          // agents this machine must not run for now (block)
	onRevoked     func(error)
	onAuth        func(agent, message string)
	onLimit       func(agent string, limit UsageLimit)
	onUsage       func(agent string, u machine.AgentUsage)
	usageState    func(agent string) (machine.AgentUsage, bool)
	allows        func(folder string) error
	isRevoked     bool
	resumeNote    ResumeNote
	wg            sync.WaitGroup
}

// OnRevoked sets what to call when a session endpoint answers 401: the machine was revoked, so the whole runner stops,
// not only the session.
func (m *Manager) OnRevoked(f func(error)) {
	m.mu.Lock()
	m.onRevoked = f
	m.mu.Unlock()
}

// AllowedFrom sets where the manager asks whether a folder is inside the folders allowed on this machine (nil when it
// is). Without it no folder is, so no trust question is answered.
func (m *Manager) AllowedFrom(f func(folder string) error) {
	m.mu.Lock()
	m.allows = f
	m.mu.Unlock()
}

func (m *Manager) allowed(folder string) error {
	m.mu.Lock()
	f := m.allows
	m.mu.Unlock()
	if f == nil {
		return errors.New("the allowed folders are not known")
	}
	return f(folder)
}

// OnAuthFailure sets what to call when a session's agent could not log in (its agent name and what it said): the
// runner then reports that agent failed in the heartbeat's agent_auth and checks its login on the fast beat.
func (m *Manager) OnAuthFailure(f func(agent, message string)) {
	m.mu.Lock()
	m.onAuth = f
	m.mu.Unlock()
}

// OnUsageLimit sets what to call when a session's agent hit its usage limit (its agent name, what it said and when the
// limit lifts): the runner then reports that agent in the heartbeat's agent_limits until it lifts.
func (m *Manager) OnUsageLimit(f func(agent string, limit UsageLimit)) {
	m.mu.Lock()
	m.onLimit = f
	m.mu.Unlock()
}

func (m *Manager) limitHit(agent string, limit UsageLimit) {
	m.mu.Lock()
	f := m.onLimit
	m.mu.Unlock()
	if f != nil {
		f(agent, limit)
	}
}

// OnAgentUsage sets what to call with the usage state a session's own output or transcript showed at its end: the
// runner keeps it per agent and reports it in the heartbeat's agent_usage.
func (m *Manager) OnAgentUsage(f func(agent string, u machine.AgentUsage)) {
	m.mu.Lock()
	m.onUsage = f
	m.mu.Unlock()
}

// UsageStateFrom sets where the manager reads the runner's last known usage state of an agent: a session whose own
// output shows none (an interactive Claude session) is billed api when its agent was on credit at its start or end.
func (m *Manager) UsageStateFrom(f func(agent string) (machine.AgentUsage, bool)) {
	m.mu.Lock()
	m.usageState = f
	m.mu.Unlock()
}

// onCredit says whether the runner last saw the agent on credit.
func (m *Manager) onCredit(agent string) bool {
	m.mu.Lock()
	f := m.usageState
	m.mu.Unlock()
	if f == nil {
		return false
	}
	u, ok := f(agent)
	return ok && u.State == machine.UsageOnCredit
}

func (m *Manager) agentUsage(agent string, u machine.AgentUsage) {
	m.mu.Lock()
	f := m.onUsage
	m.mu.Unlock()
	if f != nil {
		f(agent, u)
	}
}

// transcriptOf is the session's agent transcript (TranscriptSource), or "" when the agent keeps none or it is not
// there.
func transcriptOf(a Adapter, dir string) string {
	src, ok := a.(TranscriptSource)
	if !ok {
		return ""
	}
	r, err := readMeta(dir)
	if err != nil || r.AgentSession == "" {
		return ""
	}
	return src.TranscriptPath(r.AgentSession)
}

// sessionUsage puts together what the session's output (obs) and its transcript (UsageReader) told about its agent's
// usage.
func sessionUsage(a Adapter, dir string, obs Observed) SessionUsage {
	var u SessionUsage
	if ur, ok := a.(UsageReader); ok {
		if path := transcriptOf(a, dir); path != "" {
			u = ur.UsageIn(path)
		}
	}
	if obs.RateLimit != nil {
		st := *obs.RateLimit
		u.State = &st
	}
	u.UsedCredit = u.UsedCredit || obs.UsedCredit
	u.APIKey = u.APIKey || obs.APIKey
	if u.State != nil && u.APIKey {
		u.State.Billing = machine.BillingAPI
	}
	return u
}

// billUsage is the finished event's usage, with its billing: it reads the session's usage state (and passes it on to
// the runner), reports a hard limit it showed (Codex credits depleted) when the session reported no limit already
// (noLimit), and bills the session api when it ran on an API key or on credit at any point. A session whose own
// output and transcript show no usage state (an interactive Claude session) is billed api when the runner saw its
// agent on credit at its start or end. An interactive Claude session reports no usage in its output: its transcript's
// totals are sent instead, so the billing travels with them.
func (m *Manager) billUsage(s dispatch.Session, a Adapter, dir string, obs Observed, usage *machine.Usage, noLimit, creditAtStart bool) *machine.Usage {
	su := sessionUsage(a, dir, obs)
	if su.State != nil {
		m.agentUsage(s.Agent, *su.State)
	}
	if su.Hard != nil && noLimit {
		m.logf("session %d: %s (collie sends this machine no %s work until it lifts)", s.ID, limitReason(s.Agent, *su.Hard, time.Now()), s.Agent)
		m.limitHit(s.Agent, *su.Hard)
	}
	billing := su.Billing()
	if su.State == nil && (creditAtStart || m.onCredit(s.Agent)) {
		billing = machine.BillingAPI
	}
	if usage == nil {
		if tr, ok := a.(TokenReader); ok {
			if path := transcriptOf(a, dir); path != "" {
				usage = tr.TokensIn(path)
			}
		}
	}
	if usage == nil {
		return nil
	}
	u := *usage
	u.Billing = billing
	return &u
}

// usageLimitOf is the usage limit the session ended on, from the agent's transcript when it keeps one (LimitReader,
// which knows the reset time) or from its output: nil when it did not hit one.
func usageLimitOf(a Adapter, dir string, obs Observed, exitCode int) *UsageLimit {
	if lr, ok := a.(LimitReader); ok {
		if src, ok := a.(TranscriptSource); ok {
			if r, err := readMeta(dir); err == nil && r.AgentSession != "" {
				if path := src.TranscriptPath(r.AgentSession); path != "" {
					if l := lr.UsageLimitIn(path, exitCode); l != nil {
						return l
					}
				}
			}
		}
	}
	if obs.UsageLimit != "" {
		return &UsageLimit{Message: obs.UsageLimit, ResetsAt: codexResetsAt(obs.UsageLimit, time.Now())}
	}
	return nil
}

// limitReason is how a usage limit reads in the log and in the finished event's reason: "codex usage limit reached,
// resets at 19:54 -03" (with the date when it is not today), or "reset time unknown".
func limitReason(agent string, l UsageLimit, now time.Time) string {
	if l.ResetsAt.IsZero() {
		return agent + " usage limit reached, reset time unknown"
	}
	t, n := l.ResetsAt.In(time.Local), now.In(time.Local)
	layout := "15:04 MST"
	if t.Year() != n.Year() || t.YearDay() != n.YearDay() {
		layout = "Jan 2 15:04 MST"
	}
	return agent + " usage limit reached, resets at " + t.Format(layout)
}

func (m *Manager) authFailed(agent, message string) {
	m.mu.Lock()
	f := m.onAuth
	m.mu.Unlock()
	if f != nil {
		f(agent, message)
	}
}

// authFailureOf is what the agent said when the session ended on a failed login, from its output (obs) or, for an
// agent that keeps a transcript, from that: "" when it did not.
func authFailureOf(a Adapter, dir string, obs Observed, exitCode int) string {
	if obs.AuthFailure != "" {
		return obs.AuthFailure
	}
	ar, ok := a.(AuthReader)
	src, sok := a.(TranscriptSource)
	if !ok || !sok {
		return ""
	}
	r, err := readMeta(dir)
	if err != nil || r.AgentSession == "" {
		return ""
	}
	path := src.TranscriptPath(r.AgentSession)
	if path == "" {
		return ""
	}
	return ar.AuthFailureIn(path, exitCode)
}

// apiErrorOf is what the agent said when its turn stopped on a passing API error, from the transcript it keeps: "" when
// it did not.
func apiErrorOf(a Adapter, dir string) string {
	er, ok := a.(APIErrorReader)
	src, sok := a.(TranscriptSource)
	if !ok || !sok {
		return ""
	}
	r, err := readMeta(dir)
	if err != nil || r.AgentSession == "" {
		return ""
	}
	path := src.TranscriptPath(r.AgentSession)
	if path == "" {
		return ""
	}
	return er.APIErrorIn(path)
}

func (m *Manager) apiErrorWaits() []time.Duration {
	if m.APIErrorWaits != nil {
		return m.APIErrorWaits
	}
	return []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute}
}

// goOnAfter is what poimo-agent types into an interactive agent whose turn stopped on a passing API error: what a person
// would say. The response that was cut off may have left a tool call or a commit half done, so the agent looks first.
func goOnAfter(apiError string) string {
	return "Your last response was cut off by an API error (" + strings.Join(strings.Fields(apiError), " ") + "). " +
		"Check what you already did (git status, the last tool results) before you redo anything, and continue where you left off."
}

func (m *Manager) revoked(err error) {
	m.mu.Lock()
	f := m.onRevoked
	m.isRevoked = true
	m.mu.Unlock()
	if f != nil {
		f(err)
	}
}

var _ dispatch.Sessions = (*Manager)(nil)

func (m *Manager) logf(format string, args ...any) {
	if m.Log != nil {
		m.Log.Printf(format, args...)
	}
}

func (m *Manager) adapter(agent string) (Adapter, string, error) {
	adapters := m.Adapters
	if adapters == nil {
		adapters = Adapters
	}
	a, ok := adapters[agent]
	if !ok {
		return nil, "", fmt.Errorf("poimo-agent has no adapter for agent %q", agent)
	}
	look := m.LookPath
	if look == nil {
		look = exec.LookPath
	}
	path, err := look(a.Binary())
	if err != nil {
		return nil, "", fmt.Errorf("%s is not installed on this machine", a.Binary())
	}
	if v, ok := a.(verifier); ok {
		if err := v.Verify(path); err != nil {
			return nil, "", err
		}
	}
	if s, ok := a.(sessionsIn); ok {
		a = s.In(m.Dir)
	}
	return a, path, nil
}

// CanRun says whether this machine can run the agent for a purpose in a permission mode: an adapter exists and takes
// them, its CLI is installed, and no session found a reason not to run it (block).
func (m *Manager) CanRun(agent, purpose, permissionMode string) error {
	a, path, err := m.adapter(agent)
	if err != nil {
		return err
	}
	if l, ok := a.(purposeLimiter); ok {
		if err := l.RunsPurpose(purpose, permissionMode); err != nil {
			return err
		}
	}
	if purpose == bindings.QAPurpose {
		if err := m.canRunQA(agent, path); err != nil {
			return err
		}
	}
	if why := m.Blocked(agent); why != "" {
		return errors.New(why)
	}
	return nil
}

// blockedFor is how long a block stands when the agent's CLI does not change: the next dispatch then checks it again,
// before its prompt is sent.
const blockedFor = time.Hour

// agentBlock is why this machine runs no sessions of an agent: which build of its CLI showed it, and until when.
type agentBlock struct {
	reason, file string
	until        time.Time
}

// block stops this machine from taking more work for the agent, because of what a session of it showed.
func (m *Manager) block(agent, binary, reason string) {
	m.mu.Lock()
	if m.blocks == nil {
		m.blocks = map[string]agentBlock{}
	}
	m.blocks[agent] = agentBlock{reason: reason, file: discovery.FileID(binary), until: time.Now().Add(blockedFor)}
	m.mu.Unlock()
	m.logf("taking no %s work on this machine: %s", agent, reason)
}

// Blocked is why this machine takes no work for the agent though its CLI is installed, or "". It lifts when the CLI is
// updated, after blockedFor, or with a restart of poimo-agent.
func (m *Manager) Blocked(agent string) string {
	m.mu.Lock()
	b, ok := m.blocks[agent]
	m.mu.Unlock()
	if !ok {
		return ""
	}
	_, path, err := m.adapter(agent)
	if err == nil && discovery.FileID(path) == b.file && time.Now().Before(b.until) {
		return b.reason
	}
	m.mu.Lock()
	if m.blocks[agent] == b {
		delete(m.blocks, agent)
	}
	m.mu.Unlock()
	return ""
}

var errAlreadyRunning = errors.New("already running")

// cappedRunning counts the running sessions that count against MaxConcurrency. The caller holds m.mu.
func (m *Manager) cappedRunning() int {
	n := 0
	for _, capped := range m.running {
		if capped {
			n++
		}
	}
	return n
}

// Running reports whether the session is running (by its directory name), for the startup sweep.
func (m *Manager) isRunning(name string) bool {
	id, err := strconv.ParseInt(name, 10, 64)
	if err != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.running[id]
	return ok
}

// NonResumable lists the running sessions a restart would drop instead of suspending: coordinator and loop sessions,
// and sessions whose agent has not recorded what a resume needs yet (no agent session id, no transcript). A self-update
// refuses to restart while there is one.
func (m *Manager) NonResumable() []int64 {
	m.mu.Lock()
	ids := make([]int64, 0, len(m.running))
	for id := range m.running {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	slices.Sort(ids)
	var out []int64
	for _, id := range ids {
		rec, err := readMeta(filepath.Join(m.Dir, strconv.FormatInt(id, 10)))
		resumable := err == nil && rec.resumable() && rec.Dispatch.Purpose != bindings.CoordinatorPurpose
		if resumable {
			a, _, aerr := m.adapter(rec.Agent)
			resumable = aerr == nil && a.HasTranscript(rec.AgentSession)
		}
		if !resumable {
			out = append(out, id)
		}
	}
	return out
}

// Sweep removes the worktrees that sessions which are no longer running left behind (a crash, a kill -9).
func (m *Manager) Sweep(ctx context.Context) {
	n, err := Sweep(ctx, m.Dir, m.isRunning)
	if n > 0 {
		m.logf("removed %d stale session worktree(s)", n)
	}
	if err != nil {
		m.logf("sweeping stale worktrees: %v", err)
	}
}

// Resume picks up the sessions a previous run left on disk, before new work is taken: each session whose record can
// resume it is adopted (it shows in the heartbeat's running sessions and holds a slot), gets a new token from collie
// and runs again in its worktree with `claude --resume` or `codex exec resume`. A session that cannot be resumed is
// reported as resume_failed with the reason and cleaned up; one collie no longer holds is only cleaned up. Folders
// that are no session at all are swept. The work runs in the background; Resume returns once every session is adopted.
func (m *Manager) Resume(ctx context.Context, adopt Adopter, note ResumeNote) {
	m.mu.Lock()
	m.resumeNote = note
	m.mu.Unlock()
	defer m.drainOutboxes(ctx) // once the sessions that resume are running: their outboxes are theirs
	entries, err := os.ReadDir(m.Dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			m.logf("reading the sessions left by the last run: %v", err)
		}
		return
	}
	for _, e := range entries {
		if !e.IsDir() || m.isRunning(e.Name()) {
			continue
		}
		dir := filepath.Join(m.Dir, e.Name())
		id, idErr := strconv.ParseInt(e.Name(), 10, 64)
		if idErr != nil || id <= 0 {
			m.logf("removing %s: not a session", dir)
			m.cleanup(0, dir)
			continue
		}
		rec, err := readMeta(dir)
		var reason string
		switch {
		case errors.Is(err, os.ErrNotExist):
			reason = "poimo-agent stopped before the session was set up"
		case err != nil:
			reason = "its session record cannot be read: " + err.Error()
		case rec.SessionID == 0:
			reason = "it was recorded by a poimo-agent that could not resume sessions"
		case rec.SessionID != id:
			reason = fmt.Sprintf("its session record is about session %d", rec.SessionID)
		case rec.Dispatch != nil && rec.Dispatch.Purpose == bindings.CoordinatorPurpose:
			reason = "coordinator sessions are not resumed; collie runs the coordinator again"
		case rec.Dispatch != nil && rec.Dispatch.Purpose == bindings.LoopPurpose:
			reason = "loop sessions are not resumed; the loop runs again on its next trigger"
		case rec.Dispatch != nil && rec.Dispatch.Purpose == bindings.QAPurpose:
			reason = qaInterrupted
		case !rec.resumable():
			reason = "the agent had not started yet"
		}
		if reason == "" {
			reason = m.adopt(ctx, id, dir, rec, adopt)
		}
		if reason != "" {
			m.resumeFailed(ctx, id, dir, "could not resume: "+reason)
		}
	}
}

// adopt takes a resumable session in and resumes it in the background. It returns why it cannot, or "".
func (m *Manager) adopt(ctx context.Context, id int64, dir string, rec worktreeMeta, adopt Adopter) string {
	a, path, err := m.adapter(rec.Agent)
	if err != nil {
		return err.Error()
	}
	var done func()
	if adopt != nil {
		if done, err = adopt.Adopt(id, rec.Dispatch.RunnerID, rec.Dispatch.Purpose); err != nil {
			return err.Error()
		}
	}
	m.mu.Lock()
	if m.running == nil {
		m.running = map[int64]bool{}
	}
	m.running[id] = !dispatch.Uncapped(rec.Dispatch.Purpose)
	m.mu.Unlock()
	m.noteResume(id, "resuming", "")
	m.logf("session %d: resuming it (%s, %s)", id, rec.Agent, rec.AgentSession)
	m.launch(id, done, func() { m.resume(ctx, id, dir, rec, a, path) })
	return ""
}

// resumeFailed reports in the background that a session could not be resumed, and cleans it up.
func (m *Manager) resumeFailed(ctx context.Context, id int64, dir, reason string) {
	m.logf("session %d: %s", id, reason)
	m.noteResume(id, "failed", reason)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.report(ctx, id, "resume_failed", func(c context.Context) error { return m.API.SessionResumeFailed(c, id, reason) })
		m.cleanup(id, dir)
	}()
}

// resume stops what the last run left in the worktree, gets a new token and runs the session again.
func (m *Manager) resume(ctx context.Context, id int64, dir string, rec worktreeMeta, a Adapter, binary string) {
	if fi, err := os.Stat(rec.Worktree); err == nil && fi.IsDir() && ownedWorktree(rec.Repo, dir, rec.Worktree) {
		if n := stopProcessesIn(ctx, rec.Worktree); n > 0 {
			m.logf("session %d: stopped %d process(es) the last run left in its worktree", id, n)
		}
	}
	tok, err := m.reissue(ctx, id)
	switch {
	case err == nil:
	case errors.Is(err, machine.ErrGone):
		reason := "collie no longer holds this session"
		m.logf("session %d: not resumed, %s: %v", id, reason, err)
		m.noteResume(id, "failed", reason)
		m.cleanup(id, dir)
		return
	case errors.Is(err, machine.ErrRevoked):
		m.revoked(err)
		m.noteResume(id, "failed", "the machine was revoked")
		m.cleanup(id, dir)
		return
	case ctx.Err() != nil:
		return // shut down again: it stays suspended for the next start
	default:
		reason := "could not resume: no new session token: " + err.Error()
		m.logf("session %d: %s", id, reason)
		m.noteResume(id, "failed", reason)
		m.report(ctx, id, "resume_failed", func(c context.Context) error { return m.API.SessionResumeFailed(c, id, reason) })
		m.cleanup(id, dir)
		return
	}
	mode := bindings.SavedMode(rec.PermissionMode, rec.PermissionFrom)
	if rec.PermissionMode == "full" && mode != "full" {
		m.logf("session %d: it was in permission mode full, and its record does not say that this machine's config.json set it: resuming it in %s", id, mode)
	}
	s := dispatch.Session{
		ID:       id,
		Dispatch: *rec.Dispatch,
		Agent:    rec.Agent,
		Binding: bindings.Binding{Binding: machine.Binding{RunnerID: rec.Dispatch.RunnerID, Project: rec.Dispatch.Project,
			Codebase: rec.Dispatch.Codebase, Folder: rec.Repo, PermissionMode: mode}, PermissionFrom: rec.PermissionFrom},
		Accepted: machine.Accepted{SessionID: id, DispatchID: rec.Dispatch.DispatchID, MCPURL: tok.MCPURL, SessionToken: tok.Token, ExpiresAt: tok.ExpiresAt},
	}
	m.run(ctx, s, a, binary, &rec)
}

// reissue asks collie for a new session token, retrying network errors for a while: right after a reboot the network
// may not be up yet.
func (m *Manager) reissue(ctx context.Context, id int64) (*machine.Reissued, error) {
	wait := m.RetryWait
	if wait <= 0 {
		wait = 2 * time.Second
	}
	var err error
	for attempt := 1; attempt <= 8; attempt++ {
		var tok *machine.Reissued
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		tok, err = m.API.ReissueSessionToken(c, id)
		cancel()
		if err == nil || errors.Is(err, machine.ErrGone) || errors.Is(err, machine.ErrRevoked) || ctx.Err() != nil {
			return tok, err
		}
		m.logf("session %d: getting a new token (attempt %d): %v", id, attempt, err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait * time.Duration(attempt)):
		}
	}
	return nil, err
}

// Wait waits for every session to end and be cleaned up (after ctx was cancelled, on shutdown).
func (m *Manager) Wait() { m.wg.Wait() }

// Start starts the session in the background and returns. done is called once the session ended and was cleaned up.
// The dispatch was already accepted, so collie counts the session as running: when it cannot start, collie is told it
// finished (exit code -1), which frees its slot there and looks at the waiting work again, instead of waiting for a
// heartbeat to notice it is gone.
func (m *Manager) Start(ctx context.Context, s dispatch.Session, done func()) error {
	err := m.start(ctx, s, done)
	// A second Start of a running session must not end the one that runs.
	if err != nil && !errors.Is(err, errAlreadyRunning) {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.report(ctx, s.ID, "finished", func(c context.Context) error { return m.API.SessionFinished(c, s.ID, s.Agent, -1, nil, nil, "", nil) })
		}()
	}
	return err
}

func (m *Manager) start(ctx context.Context, s dispatch.Session, done func()) error {
	if err := m.CanRun(s.Agent, s.Dispatch.Purpose, s.Binding.PermissionMode); err != nil {
		return err
	}
	a, path, err := m.adapter(s.Agent)
	if err != nil {
		return err
	}
	capped := !dispatch.Uncapped(s.Dispatch.Purpose)
	m.mu.Lock()
	if m.running == nil {
		m.running = map[int64]bool{}
	}
	if _, ok := m.running[s.ID]; ok {
		m.mu.Unlock()
		return fmt.Errorf("session %d: %w", s.ID, errAlreadyRunning)
	}
	if capped && m.MaxConcurrency > 0 && m.cappedRunning() >= m.MaxConcurrency {
		m.mu.Unlock()
		return fmt.Errorf("at capacity (%d sessions)", m.MaxConcurrency)
	}
	m.running[s.ID] = capped
	m.mu.Unlock()
	m.launch(s.ID, done, func() { m.run(ctx, s, a, path, nil) })
	return nil
}

// launch runs f in the background for a session that holds a slot in m.running, then frees the slot and calls done.
func (m *Manager) launch(id int64, done func(), f func()) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer func() {
			m.mu.Lock()
			delete(m.running, id)
			delete(m.done, id)
			delete(m.busy, id)
			delete(m.stopping, id)
			delete(m.stops, id)
			delete(m.qaSecrets, id)
			delete(m.qaRedactors, id)
			m.mu.Unlock()
			if done != nil {
				done()
			}
		}()
		f()
	}()
}

// notStarted is an error from before the agent process started.
type notStarted struct{ error }

func (e notStarted) Unwrap() error { return e.error }

// run is one session from worktree to cleanup. Its lifecycle events go out through one queue, in order, so a slow
// collie never holds up the agent, its output or its supervision. resume is the record of a session resumed after a
// restart (nil for a new one): it runs again in its worktree, and a failure before the agent starts is reported as
// resume_failed.
//
// A graceful shutdown (ctx cancelled) of a session that can be resumed suspends it instead: collie is told so and its
// worktree, branch and session dir stay for the next start.
func (m *Manager) run(ctx context.Context, s dispatch.Session, a Adapter, binary string, resume *worktreeMeta) {
	dir := filepath.Join(m.Dir, strconv.FormatInt(s.ID, 10))
	// The folder was resolved and checked against the root folders when the offer was accepted: use that path as is,
	// without resolving it again. The worktree goes inside it (WorktreePath).
	worktree := WorktreePath(s.Binding.Folder, s.ID)
	switch {
	case resume != nil:
		worktree = resume.Worktree
	case repoless(s):
		worktree = ScratchPath(dir)
	}
	keep := false
	defer func() {
		if keep {
			return
		}
		m.cleanup(s.ID, dir)
	}()

	events := make(chan func(), 4) // at most started (resumed), started with the link, finished: emit never blocks
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for send := range events {
			send()
		}
	}()
	emit := func(event string, send func(context.Context) error) {
		events <- func() { m.report(ctx, s.ID, event, send) }
	}
	defer func() {
		close(events)
		<-sent
	}()

	// A coordinator session may resume the goal's earlier agent session (coordinatorResume). A resume that fails
	// before its first turn is launched once more, fresh, in the same collie session, so the run still answers.
	var co *coordinatorLaunch
	if resume == nil && resumesCoordinator(s) {
		id, why := m.coordinatorResume(s, a)
		co = &coordinatorLaunch{Resume: id}
		if why != "" {
			co.ResumeError = resumeFailedError(s.Dispatch.ResumeAgentSession, why)
			m.logf("session %d: starting a fresh coordinator session: %s", s.ID, co.ResumeError)
		}
	}
	creditAtStart := m.onCredit(s.Agent)
	exitCode, obs, end, err := m.execute(ctx, s, a, binary, dir, worktree, resume, emit, co, nil)
	if end.retry != nil {
		exitCode, obs, end, err = m.execute(ctx, s, a, binary, dir, worktree, resume, emit, end.retry, nil)
	}
	for end.again {
		exitCode, obs, end, err = m.goOnAfterRefusal(ctx, s, a, binary, dir, worktree, emit, exitCode, obs, end)
	}
	suspend := end.suspend
	usage, reason := obs.Usage, obs.MCPUnavailable
	if end.stopped != "" {
		reason = "stopped by poimo: " + end.stopped
	} else if end.isolation || reason == "" {
		reason = end.reason
	}
	var ns notStarted
	switch {
	case resume != nil && errors.As(err, &ns) && ctx.Err() != nil:
		// Shut down again before the agent could be resumed: it stays suspended for the next start.
		m.logf("session %d: not resumed before the shutdown; it stays suspended", s.ID)
		keep = true
	case resume != nil && errors.As(err, &ns):
		m.logf("session %d: could not resume: %v", s.ID, err)
		reason := "could not resume: " + err.Error()
		m.noteResume(s.ID, "failed", reason)
		if obs.AuthFailure != "" {
			m.authFailed(s.Agent, obs.AuthFailure)
		}
		emit("resume_failed", func(c context.Context) error { return m.API.SessionResumeFailed(c, s.ID, reason) })
	case suspend:
		if err := updateMeta(dir, func(r *worktreeMeta) { r.Usage = usage }); err != nil {
			m.logf("session %d: saving its usage: %v", s.ID, err)
		}
		emit("suspended", func(c context.Context) error { return m.API.SessionSuspended(c, s.ID) })
		keep = true
		m.logf("session %d suspended; it resumes when poimo-agent starts again", s.ID)
	default:
		if err != nil {
			m.logf("session %d: %v", s.ID, err)
		}
		var (
			review  json.RawMessage
			failure *machine.Failure
		)
		// An agent that could not log in did no work: what it left is no review, and collie hears why it failed.
		// A session collie stopped, or whose token died, no longer holds its task: what it wrote is not its review.
		if end.dropReview {
			if end.isolation && exitCode == 0 {
				exitCode = 1 // the CLI says all went well; the session reached more than poimo's tools
			}
			if err := os.Remove(filepath.Join(dir, ReviewFile)); err == nil && end.isolation {
				m.logf("session %d: its review is not sent: the agent was not kept to poimo's tools", s.ID)
			} else if err == nil {
				m.logf("session %d: its review is not sent: collie no longer holds this session's task", s.ID)
			}
		} else if end.stuck {
			// No login nor usage limit of this run: a resumed session's transcript may hold an earlier one, and reporting it
			// would stop the agent's work on this machine. It wrote no review either.
		} else if msg := authFailureOf(a, dir, obs, exitCode); msg != "" {
			failure = &machine.Failure{Kind: "auth", Agent: s.Agent, Message: msg}
			m.logf("session %d: %s cannot log in on this machine: %s (run `%s` as the user poimo-agent runs as; collie sends this machine no %s work until it can)",
				s.ID, s.Agent, msg, discovery.LoginCommand(s.Agent), s.Agent)
			m.authFailed(s.Agent, msg)
		} else if lim := usageLimitOf(a, dir, obs, exitCode); lim != nil {
			// An agent at its usage limit stopped before its work was done: what it left is no review either.
			failure = &machine.Failure{Kind: "usage_limit", Agent: s.Agent, Message: lim.Message}
			if !lim.ResetsAt.IsZero() {
				at := lim.ResetsAt.UTC()
				failure.ResetsAt = &at
			}
			why := limitReason(s.Agent, *lim, time.Now())
			if reason == "" {
				reason = why
			}
			m.logf("session %d: %s (collie sends this machine no %s work until then): %s", s.ID, why, s.Agent, lim.Message)
			m.limitHit(s.Agent, *lim)
		} else {
			var noReview error
			review, noReview = m.readReview(s.ID, dir, a)
			if ec, ok := a.(endChecker); ok && err == nil && ctx.Err() == nil {
				if reason == "" {
					reason = ec.EndProblem(obs, exitCode)
				}
				if reason != "" && exitCode == 0 {
					exitCode = 1 // the CLI says all went well; the session did not do its job
				}
			}
			if _, ok := a.(guardedReviewer); ok && s.Dispatch.Purpose == reviewerPurpose && review == nil && reason == "" && err == nil && ctx.Err() == nil {
				// The exit code stays the CLI's: ending without a verdict can be right (another session holds the task).
				reason = fmt.Sprintf("the %s review ended without a verdict: %v", s.Agent, noReview)
			}
		}
		reason = m.redactQA(s, reason, failure)
		usage = m.billUsage(s, a, dir, obs, usage, failure == nil, creditAtStart)
		emit("finished", func(c context.Context) error {
			return m.API.SessionFinished(c, s.ID, s.Agent, exitCode, usage, review, reason, failure)
		})
		if reason != "" {
			m.logf("session %d finished with exit code %d: %s", s.ID, exitCode, reason)
		} else {
			m.logf("session %d finished with exit code %d", s.ID, exitCode)
		}
	}
}

// cleanup removes a session's worktree, branch and directory.
func (m *Manager) cleanup(id int64, dir string) {
	cctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	stopped, err := removeWorktree(cctx, dir)
	if stopped > 0 {
		m.logf("session %d: stopped %d process(es) still running in its worktree", id, stopped)
	}
	if err != nil {
		m.logf("session %d: removing the worktree: %v", id, err)
	}
}

func (m *Manager) noteResume(id int64, status, reason string) {
	m.mu.Lock()
	f := m.resumeNote
	m.mu.Unlock()
	if f != nil {
		f(id, status, reason)
	}
}

func (m *Manager) revokedNow() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.isRevoked
}

// reviewHead is the commit a review session's worktree starts at: the head of the PR collie sent (prHead), or "" to
// start from the default branch as any session does: no PR (another purpose, an older collie), or it could not be
// fetched or checked, which is logged and never fails the session. Except for a guardedReviewer's: it would check the
// PR out itself, after Preflight looked at the default branch, so it gets an error instead.
func (m *Manager) reviewHead(ctx context.Context, s dispatch.Session, a Adapter, dir string) (string, error) {
	pr := s.Dispatch.PullRequest
	if s.Dispatch.Purpose != reviewerPurpose {
		return "", nil
	}
	_, guarded := a.(guardedReviewer)
	if pr == nil {
		if guarded {
			return "", fmt.Errorf("poimo did not say which pull request to review, and poimo-agent starts a %s review only at its head", s.Agent)
		}
		return "", nil
	}
	commit, err := prHead(ctx, s.Binding.Folder, dir, s.Binding.RepoFullName, s.ID, *pr)
	if err != nil && guarded {
		return "", fmt.Errorf("cannot start at the head of %s#%d, and poimo-agent starts a %s review nowhere else: %w", pr.Repo, pr.Number, s.Agent, err)
	}
	if err != nil {
		m.logf("session %d: cannot start at the head of %s#%d (%v); starting from the default branch", s.ID, pr.Repo, pr.Number, err)
		return "", nil
	}
	m.logf("session %d: starting at the head of %s#%d, %s", s.ID, pr.Repo, pr.Number, commit)
	return commit, nil
}

// defaultCommit is the commit of the repo's default branch, fetched first (defaultBase), or "" when it cannot be told,
// which is logged.
func (m *Manager) defaultCommit(ctx context.Context, s dispatch.Session) string {
	base, err := namedBase(ctx, s.Binding.Folder, s.Dispatch.DefaultBranch)
	if err == nil {
		base, err = git(ctx, s.Binding.Folder, "rev-parse", "--verify", "--quiet", base+"^{commit}")
	}
	if err != nil {
		m.logf("session %d: its prompt has none of the repository's instructions: %v", s.ID, err)
		return ""
	}
	return base
}

// execute prepares the worktree, runs the agent until it exits (or ctx ends, its token dies, collie stops it or it sits
// idle) and returns its exit code (-1 when it never ran or was killed), the usage its output reported and how it
// ended (ending: suspended by a graceful shutdown with what it needs to be resumed, or stopped at collie's request).
// An error from before the agent started is a notStarted. A resumed session (resume) runs again in its worktree, on
// the resume prompt.
//
// co is a coordinator session's launch (nil for other sessions): it resumes the goal's earlier agent session when
// co.Resume names one, and its started event tells collie which agent session runs. A resume that ends before its
// first turn returns ending.retry, the fresh launch to run next, instead of finishing.
//
// again is a run that goes on after a refused step (nil for any other), with resume the session's record: a resume
// that collie hears nothing of, on a prompt of its own and in the same transcript. A run that ends on a refused step returns
// ending.again when the session can go on, with the transcript's shipper still open.
func (m *Manager) execute(ctx context.Context, s dispatch.Session, a Adapter, binary, dir, worktree string, resume *worktreeMeta, emit func(string, func(context.Context) error), co *coordinatorLaunch, again *refusalResume) (int, Observed, ending, error) {
	fail := func(err error) (int, Observed, ending, error) { return -1, Observed{}, ending{}, notStarted{err} }
	var agentSession, prompt, note string
	var qa *QALaunch
	setupCommit := ""    // where the worktree was created, for the repo's own setup (repoSetup)
	prCheckout := false  // the worktree is an unvetted PR head: the agent starts without the repo's own configuration
	agentResume := false // a new collie session that resumes an earlier agent session (a coordinator's)
	// The GitHub login the started event names: a resumed session sends no started event, and asks gh nothing.
	githubLogin := func() string { return "" }
	payload := payloadText(s.Dispatch)
	if co != nil && co.Resume != "" {
		defer m.releaseAgentSession(co.Resume)
	}
	if resume == nil {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fail(err)
		}
		if co != nil && co.Resume != "" {
			agentSession, agentResume = co.Resume, true
		} else {
			agentSession = a.NewSessionID()
			if co != nil && agentSession != "" && m.holdAgentSession(agentSession) {
				defer m.releaseAgentSession(agentSession)
			}
		}
		d := s.Dispatch
		if err := updateMeta(dir, func(r *worktreeMeta) {
			r.SessionID, r.Dispatch, r.Agent, r.AgentSession = s.ID, &d, s.Agent, agentSession
			r.PermissionMode, r.PermissionFrom = s.Binding.PermissionMode, s.Binding.PermissionFrom
			if d.Purpose == "reviewer" {
				r.ReviewSchema, r.ReviewFile = filepath.Join(dir, "review.schema.json"), filepath.Join(dir, ReviewFile)
			}
		}); err != nil {
			return fail(fmt.Errorf("writing the session record: %w", err))
		}
		if repoless(s) {
			// No repo: the agent runs in an empty scratch dir inside the session dir, which cleanup removes with it. The
			// record has no repo, worktree or branch, so the session is never resumed: a coordinator or loop run that a
			// restart cut short is collie's to run again or to fail.
			if err := os.MkdirAll(worktree, 0o700); err != nil {
				return fail(fmt.Errorf("creating the scratch dir: %w", err))
			}
		} else {
			branch := fmt.Sprintf("poimo/session-%d", s.ID)
			// A codebase loop starts from the default branch collie names; a build from the one the repo knows.
			base := ""
			if bindings.CodebaseLoop(s.Dispatch.Purpose, s.Dispatch.LoopWorkspace) {
				base = s.Dispatch.DefaultBranch
			}
			// A review with a PR starts at the PR's head, fetched here so the agent never has to (a sandboxed one cannot
			// write the repo's refs); whatever goes wrong there, it starts from the default branch as any session, but for a
			// guardedReviewer's, which fails.
			commit, err := m.reviewHead(ctx, s, a, dir)
			if err != nil {
				return -1, Observed{}, ending{reason: err.Error()}, notStarted{err}
			}
			if err := addWorktreeAt(ctx, s.Binding.Folder, dir, worktree, branch, base, commit); err != nil {
				var stale staleClone
				if errors.As(err, &stale) {
					return -1, Observed{}, ending{reason: stale.Error()}, notStarted{err}
				}
				return fail(fmt.Errorf("creating the worktree: %w", err))
			}
			dropFetchRef(ctx, s.Binding.Folder, dir)
			// Taken before session_setup, which could move the branch.
			if repoSetupPurpose(s) != "" {
				if setupCommit, err = git(ctx, s.Binding.Folder, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}"); err != nil {
					return fail(fmt.Errorf("reading the worktree's commit: %w", err))
				}
			}
			if commit != "" {
				if err := updateMeta(dir, func(r *worktreeMeta) { r.PRHead = commit }); err != nil {
					return fail(fmt.Errorf("writing the session record: %w", err))
				}
				note, prCheckout = prHeadNote(*s.Dispatch.PullRequest, commit, branch), true
			}
		}
		if co == nil || !co.Retry { // a retry's setup already ran
			err := m.setup(ctx, s, worktree)
			if err == nil && m.stopRequested(s.ID) == "" {
				err = m.repoSetup(ctx, s, dir, worktree, setupCommit)
			}
			// Stopped meanwhile: the agent never starts.
			if stopped := m.stopRequested(s.ID); stopped != "" {
				return -1, Observed{}, ending{stopped: stopped, dropReview: true}, notStarted{errors.New("stopped before the agent started")}
			}
			if err != nil {
				return -1, Observed{}, ending{reason: err.Error()}, notStarted{err}
			}
		}
		var prBase string // the default branch's commit, for a review at a PR's head
		if prCheckout {
			_, noter := a.(promptNoter)
			pp, preparer := a.(prCheckoutPreparer)
			if noter || preparer {
				prBase = m.defaultCommit(ctx, s)
			}
			if preparer {
				if err := pp.PreparePRCheckout(ctx, s.Binding.Folder, worktree, prBase); err != nil {
					return -1, Observed{}, ending{reason: err.Error()}, notStarted{err}
				}
				if err := updateMeta(dir, func(r *worktreeMeta) { r.PRBase = prBase }); err != nil {
					return fail(fmt.Errorf("writing the session record: %w", err))
				}
			}
		}
		if n, ok := a.(promptNoter); ok && !repoless(s) {
			if prCheckout {
				note += "\n\n" + n.PRPromptNote(ctx, s.Binding.Folder, prBase)
			} else {
				note += "\n\n" + n.PromptNote(worktree)
			}
			note = strings.TrimSpace(note)
		}
		if s.Dispatch.Purpose == bindings.QAPurpose {
			var err error
			qa, err = m.prepareQA(ctx, s, dir, worktree)
			defer qa.close()
			if err != nil {
				return -1, Observed{}, ending{reason: err.Error()}, notStarted{err}
			}
			note = qa.note()
		}
		prompt = promptWithNote(s.Dispatch.Purpose, s.Dispatch.LoopWorkspace, payload, note)
		githubLogin = m.githubLogin(ctx, s, worktree)
	} else {
		if err := checkResumable(ctx, *resume, dir, a); err != nil {
			return fail(err)
		}
		// The idle and startup clocks start again: the markers are the previous run's.
		_ = os.Remove(filepath.Join(dir, ActivityFile))
		_ = os.Remove(filepath.Join(dir, IdleFile))
		agentSession, prompt, prCheckout = resume.AgentSession, resumePrompt, resume.PRHead != ""
		if again != nil {
			prompt = refusedPrompt
		} else {
			if err := updateMeta(dir, func(r *worktreeMeta) { r.Resumes++ }); err != nil {
				return fail(fmt.Errorf("writing the session record: %w", err))
			}
			if resume.RefusalPending { // poimo-agent stopped before the run that goes on after a refusal
				if err := dropReview(dir); err != nil {
					return fail(err)
				}
				prompt += "\n" + strings.TrimPrefix(refusedPrompt, "continue\n\n")
			}
		}
		// What the agent reads by itself is set back again: the previous run may have changed it.
		if pp, ok := a.(prCheckoutPreparer); ok && prCheckout {
			if err := pp.PreparePRCheckout(ctx, s.Binding.Folder, worktree, resume.PRBase); err != nil {
				return -1, Observed{}, ending{reason: err.Error()}, notStarted{err}
			}
		}
	}
	name := fmt.Sprintf("collie %s #%d", s.Dispatch.Project, s.ID)
	launch := Launch{
		Name: name, Worktree: worktree, Prompt: prompt, MCPURL: mcpURL(s),
		PermissionMode: s.Binding.PermissionMode, Purpose: s.Dispatch.Purpose, LoopWorkspace: s.Dispatch.LoopWorkspace, Binary: binary, TokenEnv: TokenEnv, SessionDir: dir,
		PhoneNotifications: m.PhoneNotifications, RemoteControl: m.RemoteControl, AgentSession: agentSession, Resume: resume != nil || agentResume,
		PRCheckout: prCheckout, Repo: s.Binding.Folder, QA: qa,
	}
	spec, err := a.Command(launch)
	if err != nil {
		return fail(err)
	}
	environ := os.Environ()
	if spec.Environ != nil {
		environ = spec.Environ(environ)
	}
	environ = append(environ, spec.Env...)
	if pf, ok := a.(preflighter); ok {
		if obs, err := pf.Preflight(ctx, launch, withoutToken(environ)); err != nil {
			var blocked agentBlocked
			if errors.As(err, &blocked) && ctx.Err() == nil {
				m.block(s.Agent, binary, blocked.reason)
			}
			return -1, obs, ending{reason: err.Error()}, notStarted{err}
		}
	}

	logFile, err := os.OpenFile(filepath.Join(dir, agentLog), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fail(err)
	}
	defer logFile.Close()
	var tokenDone func() string // a tokenWriter's: removes the token it wrote, says what went wrong
	if tw, ok := a.(tokenWriter); ok {
		tokenDone, err = tw.WriteToken(launch, s.Accepted.SessionToken)
		if err != nil {
			return fail(err)
		}
		defer func() {
			if tokenDone != nil {
				tokenDone()
			}
		}()
	}

	cmd := exec.Command(binary, spec.Args...)
	cmd.Dir = worktree
	cmd.Env = append(environ, sessionVars("SESSION_TOKEN", s.Accepted.SessionToken, "MCP_URL", mcpURL(s))...)
	// The agent gets the session's details too, as session_setup does: a tool of the person's (a gh wrapper that picks
	// the GitHub identity) can tell which session and purpose it runs for from any directory, not only the worktree.
	cmd.Env = append(cmd.Env, sessionEnv(s)...)
	if s.Dispatch.Purpose == "reviewer" {
		// Whatever the agent, a review can answer in poimo's review shape: poimo's review steps tell it to write the
		// verdict to POIMO_REVIEW_FILE (or COLLIE_REVIEW_FILE; codex is also held to it by --output-schema), and readReview
		// sends it.
		schema, err := writeReviewSchema(dir)
		if err != nil {
			return fail(err)
		}
		cmd.Env = append(cmd.Env, sessionVars("REVIEW_FILE", filepath.Join(dir, ReviewFile), "REVIEW_SCHEMA", schema)...)
	}
	var (
		out   io.Reader
		errs  io.Reader      // a stderrObserver's stderr, apart from out
		errsW *io.PipeWriter // its pipe
		tty   *os.File       // the terminal of an interactive agent
		pipeW *io.PipeWriter // the output pipe of a headless one
	)
	// A resumed agent session's transcript already holds the earlier runs, shipped with their own collie sessions:
	// this one ships only what is added from here on.
	var shipFrom int64
	if src, ok := a.(TranscriptSource); ok && agentResume {
		if fi, err := os.Stat(src.TranscriptPath(agentSession)); err == nil {
			shipFrom = fi.Size()
		}
	}
	starts := watchStart(a, dir, agentSession)
	if co != nil {
		if err := m.coordinatorSessions().Add(agentSession, s.Dispatch.Project, s.Dispatch.GoalID, time.Now()); err != nil {
			m.logf("session %d: recording its agent session in the coordinator allow-list: %v", s.ID, err)
		}
	}
	if spec.TTY {
		// A new session with the terminal as its controlling one: the agent leads its own process group.
		tty, err = pty.StartWithSize(cmd, &pty.Winsize{Rows: 50, Cols: 220})
		if err != nil {
			return fail(fmt.Errorf("starting %s: %w", a.Binary(), err))
		}
		defer tty.Close()
		out = tty
	} else {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // its own process group, so a stop reaches its children
		if spec.StopTree {
			cmd.WaitDelay = 5 * time.Second // what it leaves outside its group may still hold its output: stopped below
		}
		var r *io.PipeReader
		r, pipeW = io.Pipe()
		cmd.Stdout, cmd.Stderr = pipeW, pipeW
		if _, ok := a.(stderrObserver); ok {
			errs, errsW = io.Pipe()
			cmd.Stderr = errsW
		}
		if err := cmd.Start(); err != nil {
			pipeW.Close()
			if errsW != nil {
				errsW.Close()
			}
			return fail(fmt.Errorf("starting %s: %w", a.Binary(), err))
		}
		out = r
	}
	if qa != nil && qa.service != nil {
		qa.service.began(cmd.Process.Pid)
	}
	started := time.Now()
	shown := newScreen(started)
	if tty != nil {
		out = io.TeeReader(out, shown)
	}
	if resume != nil && resume.RefusalPending { // the agent is being told: a later restart is one like any other
		if err := updateMeta(dir, func(r *worktreeMeta) { r.RefusalPending = false }); err != nil {
			m.logf("session %d: writing the session record: %v", s.ID, err)
		}
	}
	var ship *transcript.Shipper
	if again != nil {
		ship = again.ship // the same agent.log goes on
	} else if co != nil && co.ship != nil {
		ship = co.ship // a retry: the failed resume's shipper follows the fresh session's transcript (Relocate)
	} else {
		ship = m.shipTranscript(s, a, dir, resume != nil, shipFrom, co != nil)
	}
	// A coordinator's started event names its agent session. One that resumes waits for the agent's init event, so a
	// resume that fails before it (and is launched again fresh) sends no started event of its own.
	var agentStart *machine.AgentStart
	if co != nil {
		agentStart = &machine.AgentStart{AgentSessionID: agentSession, Resumed: agentResume, ResumeError: co.ResumeError}
	}
	var startedOnce sync.Once
	sendStarted := func() {
		startedOnce.Do(func() {
			emit("started", func(c context.Context) error { return m.API.SessionStarted(c, s.ID, "", agentStart, githubLogin()) })
		})
	}
	// A resumed session sends one resumed event (collie counts each one): with the session link when the agent shows
	// one soon enough, else without it.
	var resumedOnce sync.Once
	resumed := func(url string) {
		if again != nil {
			return // the same session goes on
		}
		resumedOnce.Do(func() {
			m.noteResume(s.ID, "resumed", "")
			emit("resumed", func(c context.Context) error { return m.API.SessionResumed(c, s.ID, url) })
		})
	}
	var resumeWait <-chan time.Time
	if resume != nil {
		m.logf("session %d: resumed %s in %s (%s)", s.ID, a.Binary(), worktree, payload)
		if spec.ShowsLink {
			wait := m.ResumeURLWait
			if wait <= 0 {
				wait = 30 * time.Second
			}
			t := time.NewTimer(wait)
			defer t.Stop()
			resumeWait = t.C
		} else {
			resumed("")
		}
	} else {
		if agentResume {
			m.logf("session %d: started %s in %s (%s), resuming agent session %s", s.ID, a.Binary(), worktree, payload, agentSession)
		} else {
			m.logf("session %d: started %s in %s (%s)", s.ID, a.Binary(), worktree, payload)
			sendStarted()
		}
	}

	waited := make(chan error, 1)
	go func() {
		err := cmd.Wait() // an interactive agent's leftovers get SIGHUP from the kernel when it exits
		if pipeW != nil {
			pipeW.Close()
		}
		if errsW != nil {
			errsW.Close()
		}
		waited <- err
	}()

	// Drain the output from the start: keep it in the session's log (without terminal escape codes), report the
	// session link once it shows up, answer the dialogs the adapter knows, and note when the agent last wrote.
	var (
		obs        Observed
		lastOutput atomic.Int64
	)
	// noMCP gets why collie's MCP is not available, once the output tells it: the session is stopped, since it cannot
	// do its job (or even report it) without collie's tools.
	noMCP := make(chan string, 1)
	// unsafe gets why the agent must be stopped for how its processes started (processChecker), and working says the
	// agent started its turn: by then they must have been seen.
	unsafe := make(chan error, 1)
	working := make(chan struct{})
	var (
		watchedMu sync.Mutex
		watched   []proc
	)
	var checked chan struct{} // closed once the check ended
	if pc, ok := a.(processChecker); ok {
		checkCtx, stopCheck := context.WithCancel(ctx)
		defer stopCheck()
		checked = make(chan struct{})
		go func() {
			defer close(checked)
			found, err := checkProcesses(checkCtx, pc, cmd.Process.Pid, working)
			watchedMu.Lock()
			watched = found
			watchedMu.Unlock()
			if err != nil && checkCtx.Err() == nil {
				unsafe <- err
			}
		}()
	}
	if resume != nil && resume.Usage != nil {
		u := *resume.Usage // what the agent reported before it was suspended
		obs.Usage = &u
	}
	lastOutput.Store(time.Now().UnixNano())
	scanned := make(chan struct{})
	answerCtx, stopAnswers := context.WithCancel(ctx)
	defer stopAnswers()
	var printed sync.Mutex // logFile's and obs's, while stderr is read apart
	errsRead := make(chan struct{})
	go func() {
		defer close(errsRead)
		if errs == nil {
			return
		}
		so := a.(stderrObserver)
		sc := bufio.NewScanner(errs)
		sc.Buffer(make([]byte, 64*1024), maxLine+1)
		sc.Split(lineSplitter(maxLine))
		for sc.Scan() {
			lastOutput.Store(time.Now().UnixNano())
			text := stripEscapes(sc.Text())
			printed.Lock()
			if strings.TrimSpace(text) != "" {
				fmt.Fprintln(logFile, text)
			}
			so.ObserveStderr(text, &obs)
			printed.Unlock()
		}
		_, _ = io.Copy(io.Discard, errs)
	}()
	logged := func(text string) string { return text }
	if qa != nil {
		logged = m.redactor(s).String
	}
	go func() {
		defer close(scanned)
		defer func() { <-errsRead }()
		answered := make([]bool, len(spec.Answers))
		dialogs := make([][]string, len(spec.Answers)) // the lines of each dialog since its question showed
		before := make([][]string, len(spec.Answers))  // and the ones right before it
		var recent []string                            // the last lines written
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64*1024), maxLine+1)
		sc.Split(lineSplitter(maxLine))
		for sc.Scan() {
			lastOutput.Store(time.Now().UnixNano())
			raw := sc.Text()
			text := stripEscapes(raw)
			printed.Lock()
			if strings.TrimSpace(text) != "" {
				fmt.Fprintln(logFile, logged(text))
			}
			hadURL, hadThread, hadMCP, hadInit := obs.URL != "", obs.Thread != "", obs.MCPUnavailable != "", obs.Initialized
			hadWork := obs.Working
			a.Observe(raw, &obs)
			printed.Unlock()
			if !hadWork && obs.Working {
				close(working)
			}
			if !hadInit && obs.Initialized && agentResume {
				sendStarted()
			}
			if !hadMCP && obs.MCPUnavailable != "" {
				noMCP <- obs.MCPUnavailable
			}
			if !hadURL && obs.URL != "" {
				url := obs.URL
				m.logf("session %d: %s", s.ID, url)
				if resume != nil {
					resumed(url)
				} else {
					emit("started", func(c context.Context) error { return m.API.SessionStarted(c, s.ID, url, agentStart, githubLogin()) })
				}
			}
			if !hadThread && obs.Thread != "" && resume == nil {
				thread := obs.Thread
				if err := updateMeta(dir, func(r *worktreeMeta) { r.AgentSession = thread }); err != nil {
					m.logf("session %d: saving its thread id: %v", s.ID, err)
				}
			}
			for i, ans := range spec.Answers {
				if answered[i] || tty == nil || !m.startingUp(dir, started) {
					continue
				}
				if dialogs[i] == nil && ans.Match.MatchString(text) {
					dialogs[i], before[i] = []string{}, slices.Clone(recent)
				}
				if dialogs[i] == nil {
					continue
				}
				dialogs[i] = append(dialogs[i], text)
				keys, done := ans.respond(dialogs[i])
				if !done {
					continue
				}
				answered[i] = true
				if len(keys) == 0 {
					m.logf("session %d: %s shows a dialog poimo-agent cannot answer; answer it in the session", s.ID, a.Binary())
					continue
				}
				if ans.Folder == nil {
					go typeKeys(tty, keys, m.answerSettle(), m.answerKeyGap(), shown.answered)
					continue
				}
				folder, err := ans.Folder(before[i], dialogs[i])
				go func() {
					if err == nil {
						err = m.mayTrust(answerCtx, s.Binding.Folder, worktree, folder, resume != nil, func() bool { return m.startingUp(dir, started) })
					}
					if err != nil {
						if answerCtx.Err() == nil {
							m.logf("session %d: %s asks whether to trust a folder, and poimo-agent does not answer: %v", s.ID, a.Binary(), err)
						}
						return
					}
					typeKeys(tty, keys, m.answerSettle(), m.answerKeyGap(), shown.answered)
				}()
			}
			if strings.TrimSpace(text) != "" {
				recent = append(recent, text)
				recent = recent[max(0, len(recent)-linesBefore):]
			}
		}
		_, _ = io.Copy(io.Discard, out)
	}()

	renewCtx, stopRenew := context.WithCancel(ctx)
	defer stopRenew()
	tokenDead := make(chan error, 1)
	go m.renew(renewCtx, s, tokenDead)

	var tick <-chan time.Time
	if spec.IdleFiles {
		poll := m.IdlePoll
		if poll <= 0 {
			poll = 15 * time.Second
		}
		t := time.NewTicker(poll)
		defer t.Stop()
		tick = t.C
	}

	stopReq := m.stopChan(s.ID)
	var (
		waitErr   error
		shutdown  bool
		tokenGone bool
		watch     busyWatch
		// authLooked is the turn stop whose transcript was last read for a failed login, a usage limit or an API
		// error: each stop is read once.
		authLooked time.Time
		// A turn that stopped on a passing API error is told to go on (goOn) once goOnAt comes, while that stop
		// (goOnFor) is still the last one. apiErrors counts the turns in a row that stopped on one; apiError is the last
		// one's message, the session's reason when they run out.
		goOnAt, goOnFor time.Time
		goOn            string
		apiErrors       int
		apiError        string
		// stuck: the agent never began to work, stopped at a startup question (ended has its text).
		stuck bool
		// ended is why poimo-agent ended the agent, for the finished event's reason, when the agent cannot tell it.
		ended string
	)
	stop := func() { m.stop(cmd, waited) }
	if spec.StopTree {
		stop = func() { m.killNow(context.WithoutCancel(ctx), s.ID, cmd, waited) } // its tree is listed after a shutdown too
	}
loop:
	for {
		select {
		case waitErr = <-waited:
			break loop
		case <-resumeWait:
			resumed("")
		case reason := <-noMCP:
			m.logf("session %d: stopping the agent, %s", s.ID, reason)
			stop()
			waitErr = errors.New("stopped")
			break loop
		case err := <-unsafe:
			ended = err.Error()
			m.logf("session %d: stopping the agent: %s", s.ID, ended)
			m.block(s.Agent, binary, ended)
			stop()
			waitErr = errors.New("stopped")
			break loop
		case <-ctx.Done():
			m.logf("session %d: stopping the agent (%v)", s.ID, ctx.Err())
			stop()
			waitErr = errors.New("stopped")
			shutdown = true
			if qa != nil {
				ended = qaInterrupted
			}
			break loop
		case err := <-tokenDead:
			m.logf("session %d: stopping the agent, its token is no longer valid: %v", s.ID, err)
			stop()
			waitErr = errors.New("stopped")
			tokenGone = true
			break loop
		case reason := <-stopReq:
			m.logf("session %d: collie asks to stop it now (%s), stopping the agent", s.ID, reason)
			m.setBusy(s.ID, time.Time{})
			m.killNow(ctx, s.ID, cmd, waited)
			waitErr = errors.New("stopped")
			break loop
		case <-tick:
			done := m.isDone(s.ID)
			idle := m.idle(dir, started, time.Unix(0, lastOutput.Load()), done)
			switch {
			case done:
			case hooksRan(dir):
				idle = watch.idle(ctx, m, s.ID, dir, cmd.Process.Pid)
			case idle:
				// No hooks (turned off): the agent counts as stopped since its output went quiet, and a background
				// command keeps it alive the same way.
				idle = watch.since(ctx, m, s.ID, latest(started, time.Unix(0, lastOutput.Load())), cmd.Process.Pid)
			}
			// An interactive agent that could not log in stops its turn on the error and would sit there until the
			// idle timeout: it can do nothing more, so it is ended now.
			// One at its usage limit would wait there for the reset (hours, or days for a weekly limit) while its task's
			// lease lapses: it is ended too, so collie gives the task to another runner at once.
			// None of it before this run began to work: the idle file may be a question's notification, and the transcript's
			// last error a resumed session's earlier run's.
			began := starts.began()
			noLogin, limited, gaveUp := "", false, false
			if stopped := turnStoppedAt(dir); began && !idle && !stopped.IsZero() && !stopped.Equal(authLooked) {
				authLooked = stopped
				noLogin = authFailureOf(a, dir, Observed{}, -1)
				if noLogin == "" {
					limited = usageLimitOf(a, dir, Observed{}, -1) != nil
				}
				idle = noLogin != "" || limited
				// A turn stopped on a passing API error waits for a person to say go on: poimo-agent says it, after a
				// while (the network or the API may need it), a few times in a row at most.
				goOnAt, goOn = time.Time{}, ""
				if msg := apiErrorOf(a, dir); !idle && msg != "" {
					apiError = msg
					waits := m.apiErrorWaits()
					if apiErrors < len(waits) {
						goOnAt, goOnFor, goOn = time.Now().Add(waits[apiErrors]), stopped, goOnAfter(msg)
						apiErrors++
						m.logf("session %d: the agent's turn stopped on an API error (%s); telling it to go on in %v (retry %d of %d)",
							s.ID, msg, waits[apiErrors-1], apiErrors, len(waits))
					} else {
						idle, gaveUp = true, true
					}
				} else if !idle {
					apiErrors, apiError = 0, ""
				}
			}
			if goOn != "" && !idle && !time.Now().Before(goOnAt) {
				if tty != nil && turnStoppedAt(dir).Equal(goOnFor) {
					m.logf("session %d: telling the agent to go on after the API error", s.ID)
					go typeKeys(tty, []string{goOn, "\r"}, 0, m.answerSettle(), nil)
				}
				goOnAt, goOn = time.Time{}, ""
			}
			// An agent that never began to work may be stopped at a question nobody knows, where any key is an answer:
			// whatever ends it, nothing is typed.
			if !idle && !began {
				idle = m.stuck(time.Now(), started, began, shown)
			}
			if !idle {
				continue
			}
			if !began {
				if ended = m.stuckReason(s, shown); ended != "" {
					stuck = true
					m.logf("session %d: %s; ending it, nothing was typed", s.ID, ended)
				} else {
					m.logf("session %d: %s never began to work, ending it", s.ID, a.Binary())
				}
				m.setBusy(s.ID, time.Time{})
				m.withTree(ctx, s.ID, cmd, stop)
				waitErr = errors.New("stopped")
				break loop
			}
			switch {
			case noLogin != "":
				m.logf("session %d: the agent stopped because it cannot log in, ending it", s.ID)
			case limited:
				m.logf("session %d: the agent stopped on its usage limit, ending it", s.ID)
			case gaveUp:
				m.logf("session %d: the agent's turn stopped on an API error again after %d retries (%s), ending it", s.ID, apiErrors, apiError)
				ended = fmt.Sprintf("%s API error after %d retries: %s", s.Agent, apiErrors, apiError)
			case done:
				m.logf("session %d: collie says it has nothing left to do and the agent is idle, ending it", s.ID)
			case watch.capped:
				m.logf("session %d: the agent's turn stopped %v ago (the busy cap) and its background command still runs, ending it", s.ID, m.busyCap())
			default:
				m.logf("session %d: the agent has been idle for %v, ending it", s.ID, m.idleTimeout())
			}
			m.setBusy(s.ID, time.Time{})
			m.withTree(ctx, s.ID, cmd, func() { waitErr = m.end(cmd, tty, spec.ExitInput, waited) })
			break loop
		}
	}
	watchedMu.Lock()
	if left := stillRunning(watched); len(left) > 0 {
		m.logf("session %d: stopping %d process(es) its agent left running", s.ID, len(left))
		stopTree(left, m.killGrace())
	}
	watchedMu.Unlock()
	// isolation: the agent may have reached more than poimo's tools. Its run is over for good: no review is sent, it
	// is not suspended, nor retried, and that is why it ended.
	isolation := false
	if tokenDone != nil {
		why := tokenDone()
		tokenDone = nil
		if why != "" {
			m.logf("session %d: %s", s.ID, why)
			m.block(s.Agent, binary, why)
			ended, isolation = why, true
		}
	}
	select {
	case <-scanned:
	case <-time.After(5 * time.Second): // a terminal some leftover still holds: stop reading it
		if tty != nil {
			tty.Close()
		}
		<-scanned
	}
	if checked != nil && ended == "" && obs.Working && ctx.Err() == nil {
		// It may have ended before the check did: a turn nobody saw start safely is not a good one.
		<-checked
		select {
		case err := <-unsafe:
			ended, isolation = err.Error(), true
			m.block(s.Agent, binary, ended)
		default:
		}
	}
	if resume != nil {
		resumed("") // it ended before showing its link: collie hears of the resume before the end
	}
	// A stop collie asked for wins over a shutdown that came at the same time: its task is gone, nothing to resume.
	stopped := m.stopRequested(s.ID)
	if agentResume && obs.NoTurn != "" && !shutdown && !tokenGone && !isolation && stopped == "" && ctx.Err() == nil {
		why := resumeFailedError(agentSession, obs.NoTurn)
		m.logf("session %d: %s; starting a fresh agent session instead", s.ID, why)
		return exitCode(cmd, waitErr), obs, ending{retry: &coordinatorLaunch{ResumeError: why, Retry: true, ship: ship}}, nil
	}
	if agentResume {
		sendStarted() // it ended before its init event: collie still hears it started, before it finished
	}
	code := exitCode(cmd, waitErr)
	if stuck && code == 0 {
		code = 1 // it may end well when told to stop; the session did not do its job
	}
	if n := obs.NotRun; n != nil {
		n.programs = commandPrograms(n.command, worktree, os.Getenv("PATH"))
		if !n.refused {
			m.logf("session %d: %s ended after a command that did not run: %s: %s", s.ID, a.Binary(), n.name(), oneLine(m.redactor(s).String(n.err), 500))
		}
	}
	if !shutdown && !tokenGone && !isolation && stopped == "" && ended == "" && m.goesOnAfterRefusal(s, a, dir, obs, code) {
		return code, obs, ending{again: true, ship: ship}, nil
	}
	suspend := false
	if shutdown && stopped == "" && !isolation && !m.revokedNow() {
		r, err := readMeta(dir)
		suspend = err == nil && r.resumable() && a.HasTranscript(r.AgentSession)
	}
	m.closeTranscript(ctx, s.ID, ship, suspend)
	return code, obs, ending{suspend: suspend, stopped: stopped, dropReview: stopped != "" || tokenGone || isolation, isolation: isolation, stuck: stuck, reason: ended}, nil
}

// processWait is how long a processChecker's processes get to show.
var processWait = 30 * time.Second

// checkProcesses runs the adapter's check until it finds what it looks for or an error. It cannot tell when the agent
// started its turn, or processWait passed, and they were not seen.
func checkProcesses(ctx context.Context, pc processChecker, pid int, working <-chan struct{}) ([]proc, error) {
	deadline := time.After(processWait)
	for {
		last := false
		select {
		case <-ctx.Done():
			return nil, nil
		case <-working:
			last = true
		case <-deadline:
			last = true
		default:
		}
		found, err := pc.CheckProcesses(ctx, pid)
		if err != nil || found != nil {
			return found, err
		}
		if last {
			return nil, grokCannotTell("its background process was not seen")
		}
		select {
		case <-ctx.Done():
		case <-working:
		case <-time.After(processPoll):
		}
	}
}

// stillRunning are the processes of procs that still run with the command line they had: a pid may be another's by now.
func stillRunning(procs []proc) []proc {
	var out []proc
	for i, p := range withCommandLines(context.Background(), procs) {
		if p.command != "" && p.command == procs[i].command {
			out = append(out, p)
		}
	}
	return out
}

// withoutToken is env without a session token, should poimo-agent itself have one in its environment.
func withoutToken(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		return strings.HasPrefix(kv, TokenEnv+"=") || strings.HasPrefix(kv, "COLLIE_SESSION_TOKEN=")
	})
}

// ending is how execute ended a session besides its exit code: suspended for a resume, stopped at collie's request
// (its reason), whether what the agent wrote must not be sent as its review, and why poimo-agent ended it otherwise
// (reason: the API errors it retried ran out).
type ending struct {
	suspend    bool
	stopped    string
	dropReview bool
	// isolation: the agent was not kept to poimo's tools (reason says how); it wins over any other reason.
	isolation bool
	// stuck: the agent never began to work, stopped at a startup question (reason has its text).
	stuck  bool
	reason string
	// retry is the fresh launch to run next, in the same collie session, after a coordinator's resume failed before
	// its first turn.
	retry *coordinatorLaunch
	// again: the run ended on a refused step and the session goes on (goOnAfterRefusal), with ship, its transcript's
	// open shipper.
	again bool
	ship  *transcript.Shipper
}

// withTree runs end, which ends the agent, and then stops what the agent started outside its process group (a
// background command, in a session of its own): that outlives it, so its tree is collected before the agent exits
// and its children reparent.
func (m *Manager) withTree(ctx context.Context, id int64, cmd *exec.Cmd, end func()) {
	tree := descendantsOf(processTable(ctx), cmd.Process.Pid)
	end()
	if left := alive(pidsOf(tree)); len(left) > 0 {
		m.logf("session %d: stopping %d process(es) its agent left running: %v", id, len(left), left)
		stopTree(tree, m.killGrace())
	}
}

// killNow stops the agent at once, mid-turn or not (no exit command is typed), and its whole process tree.
func (m *Manager) killNow(ctx context.Context, id int64, cmd *exec.Cmd, waited <-chan error) {
	m.withTree(ctx, id, cmd, func() { m.stop(cmd, waited) })
}

// shipTranscript starts shipping the session's transcript to collie, when its agent keeps one (TranscriptSource) and
// the machine API takes it. The shipper runs on its own: whatever happens to it, the agent's session goes on. A resumed
// session continues from what its last run shipped (transcript.StateFile in its dir).
//
// from is where shipping starts in the transcript (its size when the agent resumed an agent session an earlier collie
// session ran: that one shipped it). relocate follows the agent session the record names when it changes (a
// coordinator's fresh launch after a failed resume).
func (m *Manager) shipTranscript(s dispatch.Session, a Adapter, dir string, resumed bool, from int64, relocate bool) *transcript.Shipper {
	src, ok := a.(TranscriptSource)
	poster, pok := m.API.(transcript.Poster)
	if !ok || !pok {
		return nil
	}
	var lastSession, lastPath string
	sh := &transcript.Shipper{
		SessionID: s.ID, Dir: m.outboxDir(s.ID), API: poster, NewAdapter: src.TranscriptAdapter, Logf: m.logf,
		Redactor: m.redactor(s),
		From:     from, Relocate: relocate,
		// The agent's session id is read from the record each time: an agent that names its own (codex) tells it later.
		// It is looked up again only when the record names another agent session (Relocate calls it on every read).
		Locate: func() string {
			r, err := readMeta(dir)
			if err != nil {
				return ""
			}
			if r.AgentSession != lastSession || lastPath == "" {
				lastSession, lastPath = r.AgentSession, src.TranscriptPath(r.AgentSession)
			}
			return lastPath
		},
	}
	state := transcript.Started
	if resumed {
		state = transcript.Resumed
	}
	sh.Start(state)
	return sh
}

func (m *Manager) transcriptDir() string {
	if m.TranscriptDir != "" {
		return m.TranscriptDir
	}
	return filepath.Join(filepath.Dir(m.Dir), "transcripts")
}

func (m *Manager) outboxDir(id int64) string {
	return filepath.Join(m.transcriptDir(), strconv.FormatInt(id, 10))
}

// drainOutbox sends what a session's transcript outbox still holds, in the background, until collie has it all (the
// outbox is then removed) or poimo-agent stops (it stays for the next run).
func (m *Manager) drainOutbox(ctx context.Context, id int64) {
	poster, ok := m.API.(transcript.Poster)
	if !ok {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		(&transcript.Shipper{SessionID: id, Dir: m.outboxDir(id), API: poster, Logf: m.logf}).Drain(ctx)
	}()
}

// drainOutboxes drains, at startup, the transcript outboxes a previous run left for sessions that are not running
// again: sessions that finished while collie could not be reached, or that could not be resumed.
func (m *Manager) drainOutboxes(ctx context.Context) {
	entries, err := os.ReadDir(m.transcriptDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		id, err := strconv.ParseInt(e.Name(), 10, 64)
		if !e.IsDir() || err != nil || id <= 0 || m.isRunning(e.Name()) {
			continue
		}
		m.drainOutbox(ctx, id)
	}
}

func (m *Manager) transcriptFlush() time.Duration {
	if m.TranscriptFlush > 0 {
		return m.TranscriptFlush
	}
	return 5 * time.Second
}

// checkResumable checks that what a resume needs is still there: the worktree (a session worktree, still a checkout
// git knows) and the agent's transcript of the session. The branch it is on is not checked: an agent usually works on
// a branch of its own (git checkout -b for its PR) and may delete the session's, and the resume goes on wherever it
// left the worktree.
func checkResumable(ctx context.Context, r worktreeMeta, dir string, a Adapter) error {
	if !ownedWorktree(r.Repo, dir, r.Worktree) {
		return fmt.Errorf("%s is not a session worktree", r.Worktree)
	}
	if fi, err := os.Stat(r.Worktree); err != nil || !fi.IsDir() {
		return fmt.Errorf("its worktree %s is gone", r.Worktree)
	}
	if _, err := git(ctx, r.Worktree, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
		return fmt.Errorf("its worktree %s is no longer a git checkout", r.Worktree)
	}
	if !a.HasTranscript(r.AgentSession) {
		return fmt.Errorf("%s kept no transcript of session %s", a.Binary(), r.AgentSession)
	}
	return nil
}

// startingUp reports whether the agent is still starting: it did no work yet (its hooks never marked activity) and
// it started less than StartupWindow ago. Only then are startup dialogs answered.
func (m *Manager) startingUp(dir string, started time.Time) bool {
	return time.Since(started) < StartupWindow && mtime(filepath.Join(dir, ActivityFile)).IsZero()
}

// linesBefore is how many lines before a dialog's question are kept for Answer.Folder.
const linesBefore = 4

// mayTrust checks the folder a trust question names before it is answered, and says why it must not be. The agent keeps
// its trust for the repo's main checkout even when it starts in a worktree, so that checkout must be inside the folders
// allowed on this machine: a bound folder that is itself a linked worktree may belong to one outside them. The path on
// the screen must be that checkout (or, where the question names the folder the agent started in, its worktree). A
// session resumed right after poimo-agent started waits for the allowed folders, unknown until the first bindings
// sync, as long as starting says the question may still be answered.
func (m *Manager) mayTrust(ctx context.Context, folder, worktree string, shown shownFolder, resumed bool, starting func() bool) error {
	checkout, err := mainCheckout(ctx, folder)
	if err != nil {
		return err
	}
	if len(shown.paths) > 0 {
		folders := []string{checkout}
		if !shown.checkout {
			folders = append(folders, worktree)
		}
		if !namesOnly(shown.paths, folders) {
			return fmt.Errorf("the screen names %q, not the repository of the session (%s)", shown.paths[0], checkout)
		}
	}
	for {
		err := m.allowed(checkout)
		if err == nil {
			if !starting() {
				return errors.New("the agent is no longer starting")
			}
			return nil
		}
		if !resumed || !starting() {
			return fmt.Errorf("its main checkout is not allowed on this machine: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// namesOnly reports whether the paths that exist, at least one, are all one of the folders, however they are spelled.
func namesOnly(paths, folders []string) bool {
	found := false
	for _, path := range paths {
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}
		if !slices.ContainsFunc(folders, func(folder string) bool {
			f, err := os.Stat(folder)
			return err == nil && os.SameFile(fi, f)
		}) {
			return false
		}
		found = true
	}
	return found
}

func (m *Manager) answerSettle() time.Duration {
	if m.AnswerSettle > 0 {
		return m.AnswerSettle
	}
	return 500 * time.Millisecond
}

func (m *Manager) answerKeyGap() time.Duration {
	if m.AnswerKeyGap > 0 {
		return m.AnswerKeyGap
	}
	return 150 * time.Millisecond
}

func (m *Manager) idleTimeout() time.Duration {
	if m.IdleTimeout > 0 {
		return m.IdleTimeout
	}
	return 15 * time.Minute
}

// idle reports whether an interactive agent has been waiting for input, with nothing to do, for the idle timeout.
// Its hooks touch the activity file when it works and the idle file when it stops: it is idle when the last touch was
// the idle file, that long ago. An agent whose hooks never ran (hooks disabled in its settings) is judged by its
// output instead: idle once it wrote nothing for that long.
//
// A session collie marked done (MarkDone) does not wait for the timeout: it is idle as soon as the last touch is the
// idle file, so work after the mark (a person typing over Remote Control touches the activity file) keeps it running
// until the agent stops again. Without hooks it is idle once the agent wrote nothing for DoneQuiet.
func (m *Manager) idle(dir string, started, lastOutput time.Time, done bool) bool {
	timeout := m.idleTimeout()
	act, idle := mtime(filepath.Join(dir, ActivityFile)), mtime(filepath.Join(dir, IdleFile))
	if act.IsZero() && idle.IsZero() {
		if done {
			return time.Since(lastOutput) > m.doneQuiet()
		}
		return time.Since(started) > timeout && time.Since(lastOutput) > timeout
	}
	if done {
		timeout = 0
	}
	return !idle.IsZero() && !idle.Before(act) && time.Since(idle) >= timeout
}

func (m *Manager) busyCap() time.Duration {
	if m.BusyCap > 0 {
		return m.BusyCap
	}
	return 2 * time.Hour
}

// busyWatch follows one session's background commands between idle polls.
type busyWatch struct {
	busy   bool      // a background command ran at the last poll
	ended  time.Time // when the last one was seen gone: the idle timeout runs from then
	capped bool      // the session is ended at the busy cap
	// unknown are the pids already logged as git fsmonitor daemons that are not the helper withoutHelper knows.
	unknown map[int]bool
}

// hooksRan reports whether the agent's hooks ever touched its idle files.
// turnStoppedAt is when the agent's turn stopped (its idle file), or zero while it works or its hooks never ran.
func turnStoppedAt(dir string) time.Time {
	act, stopped := mtime(filepath.Join(dir, ActivityFile)), mtime(filepath.Join(dir, IdleFile))
	if stopped.IsZero() || stopped.Before(act) {
		return time.Time{}
	}
	return stopped
}

func hooksRan(dir string) bool {
	return !mtime(filepath.Join(dir, ActivityFile)).IsZero() || !mtime(filepath.Join(dir, IdleFile)).IsZero()
}

// idle is the idle check of an agent whose hooks touch the idle files and that collie did not mark done (a done
// session is never kept alive: idle() ends it once its turn stops). The agent whose turn stopped is idle when no
// background command of its own runs and the idle timeout passed since its turn stopped or since its last background
// command was seen gone, whichever is later. A background command keeps it alive (busy, reported in the heartbeat)
// until its turn has been stopped for BusyCap.
func (w *busyWatch) idle(ctx context.Context, m *Manager, id int64, dir string, agent int) bool {
	act, stopped := mtime(filepath.Join(dir, ActivityFile)), mtime(filepath.Join(dir, IdleFile))
	if stopped.IsZero() || stopped.Before(act) { // working
		w.working(m, id)
		return false
	}
	return w.since(ctx, m, id, stopped, agent)
}

// working notes the agent works again: it is no longer busy, and the idle timeout runs from its next stop.
func (w *busyWatch) working(m *Manager, id int64) {
	if w.busy {
		w.busy = false
		m.setBusy(id, time.Time{})
		m.logf("session %d: the agent is working again; no longer busy", id)
	}
	w.ended = time.Time{}
}

// since is the idle check of an agent whose turn stopped at stopped: kept alive while a background command of its own
// runs (up to BusyCap after stopped), idle once the idle timeout passed since stopped or since that command was seen
// gone, whichever is later. Claude Code's own git helper is not such a command (withoutHelper).
func (w *busyWatch) since(ctx context.Context, m *Manager, id int64, stopped time.Time, agent int) bool {
	if bg := withoutHelper(withCommandLines(ctx, backgroundOf(processTable(ctx), agent)), agent); len(bg) > 0 {
		w.logUnknownHelper(m, id, bg)
		if time.Since(stopped) >= m.busyCap() {
			w.capped = true
			return true
		}
		if !w.busy {
			w.busy = true
			m.setBusy(id, time.Now())
			m.logf("session %d: the agent's turn stopped but its background command still runs (pid %v); kept alive while it runs, up to %v after the turn stopped",
				id, pidsOf(bg), m.busyCap())
		}
		return false
	}
	if w.busy {
		w.busy = false
		w.ended = time.Now()
		m.setBusy(id, time.Time{})
		m.logf("session %d: its background command ended; it ends if it stays idle for %v", id, m.idleTimeout())
	}
	from := stopped
	if w.ended.After(from) {
		from = w.ended
	}
	return time.Since(from) >= m.idleTimeout()
}

// logUnknownHelper says, once per process, that a counted process mentions git's fsmonitor daemon without being the
// helper withoutHelper knows: a Claude Code update may have changed it, and stopped sessions then stay open up to
// BusyCap. Only pids: a command line may hold secrets.
func (w *busyWatch) logUnknownHelper(m *Manager, id int64, bg []proc) {
	var pids []int
	for _, p := range bg {
		if strings.Contains(p.command, fsmonitorDaemon) && !w.unknown[p.pid] {
			if w.unknown == nil {
				w.unknown = map[int]bool{}
			}
			w.unknown[p.pid] = true
			pids = append(pids, p.pid)
		}
	}
	if len(pids) > 0 {
		m.logf("session %d: a process mentions git's %s but is not the helper poimo-agent knows from Claude Code (pid %v); it counts as the agent's command. If the agent did not start it, a Claude Code update may have changed its helper",
			id, fsmonitorDaemon, pids)
	}
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func pidsOf(procs []proc) []int {
	out := make([]int, 0, len(procs))
	for _, p := range procs {
		out = append(out, p.pid)
	}
	return out
}

// setBusy records that a running session is busy since since, or no longer busy (zero since).
func (m *Manager) setBusy(id int64, since time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if since.IsZero() {
		delete(m.busy, id)
		return
	}
	if _, ok := m.running[id]; !ok {
		return
	}
	if m.busy == nil {
		m.busy = map[int64]time.Time{}
	}
	m.busy[id] = since
}

// Busy returns the running sessions whose agent stopped its turn while a background command it started still runs,
// with when that was first seen, by session id: the heartbeat's busy_sessions.
func (m *Manager) Busy() []machine.BusySession {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]machine.BusySession, 0, len(m.busy))
	for id, since := range m.busy {
		out = append(out, machine.BusySession{SessionID: id, Since: since})
	}
	slices.SortFunc(out, func(a, b machine.BusySession) int { return int(a.SessionID - b.SessionID) })
	return out
}

func (m *Manager) doneQuiet() time.Duration {
	if m.DoneQuiet > 0 {
		return m.DoneQuiet
	}
	return 30 * time.Second
}

// MarkDone records that collie says a running session has nothing left to do (the cable's session_done or the
// heartbeat's done_session_ids): its interactive agent is ended as soon as it is idle instead of after the idle
// timeout. A session that is not running here is ignored, and marking one twice changes nothing. Headless agents exit
// on their own and are not affected.
func (m *Manager) MarkDone(sessionID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.running[sessionID]; !ok || m.done[sessionID] {
		return
	}
	if m.done == nil {
		m.done = map[int64]bool{}
	}
	m.done[sessionID] = true
	m.logf("session %d: collie says it has nothing left to do; it ends once its agent is idle", sessionID)
}

// Stop asks to end a running session now, mid-turn or not, and its whole process tree (the heartbeat's stop_sessions
// or the cable's session_stop): collie cancelled its task. It is reported finished with exit code -1 and the reason,
// it is never suspended, and the review it may have written is not sent. A session that is not running here is
// ignored (collie keeps asking until it hears finished), and asking again changes nothing. It never blocks.
func (m *Manager) Stop(sessionID int64, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.running[sessionID]; !ok {
		return
	}
	if _, ok := m.stopping[sessionID]; ok {
		return
	}
	if m.stopping == nil {
		m.stopping = map[int64]string{}
	}
	if reason == "" {
		reason = "its task was cancelled"
	}
	m.stopping[sessionID] = reason
	m.logf("session %d: collie asks to stop it now: %s", sessionID, reason)
	select {
	case m.stopChanLocked(sessionID) <- reason:
	default:
	}
}

// stopChan is where a running session hears Stop; a stop asked before the agent started waits in it.
func (m *Manager) stopChan(id int64) chan string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopChanLocked(id)
}

func (m *Manager) stopChanLocked(id int64) chan string {
	if m.stops == nil {
		m.stops = map[int64]chan string{}
	}
	ch, ok := m.stops[id]
	if !ok {
		ch = make(chan string, 1)
		m.stops[id] = ch
	}
	return ch
}

func (m *Manager) stopRequested(id int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopping[id]
}

func (m *Manager) isDone(id int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.done[id]
}

func mtime(path string) time.Time {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

// end ends an idle interactive agent the way a person would (typing its exit command), and stops it if it does not
// exit within a while.
func (m *Manager) end(cmd *exec.Cmd, tty *os.File, input string, waited <-chan error) error {
	if tty != nil && input != "" {
		grace := m.ExitGrace
		if grace <= 0 {
			grace = 30 * time.Second
		}
		_, _ = tty.WriteString(input)
		select {
		case err := <-waited:
			return err
		case <-time.After(grace):
		}
	}
	m.stop(cmd, waited)
	return errors.New("stopped")
}

// maxLine is the longest line of output read whole; a longer one is skipped up to its end.
const maxLine = 1 << 20

// lineSplitter splits output on \n or \r (a terminal program redraws lines with \r). A line longer than max is
// dropped and reading resumes after its end, so one huge record never stops the scan.
func lineSplitter(max int) bufio.SplitFunc {
	skipping := false
	return func(data []byte, atEOF bool) (int, []byte, error) {
		i := bytes.IndexAny(data, "\r\n")
		switch {
		case i >= 0 && skipping:
			skipping = false
			return i + 1, nil, nil // the tail of a dropped line
		case i >= 0:
			return i + 1, data[:i], nil
		case len(data) >= max:
			skipping = true
			return len(data), nil, nil
		case atEOF && len(data) > 0 && !skipping:
			return len(data), data, nil
		case atEOF:
			return len(data), nil, nil
		}
		return 0, nil, nil
	}
}

// escapes are terminal control sequences: CSI (colors, cursor moves), OSC (titles, hyperlinks) and single-character
// escapes.
var escapes = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// cursorMove is CSI n C (forward n columns) or CSI n G (to column n): an interactive CLI such as Claude Code draws the
// spaces between words with them.
var cursorMove = regexp.MustCompile(`^\x1b\[([0-9]*)([CG])$`)

// stripEscapes removes the control sequences, keeping the spaces that cursor moves along the line stand for.
func stripEscapes(s string) string {
	var b strings.Builder
	col := 0 // the columns written so far
	text := func(t string) {
		b.WriteString(t)
		for _, r := range t {
			col += columns(r)
		}
	}
	end := 0
	for _, at := range escapes.FindAllStringIndex(s, -1) {
		text(s[end:at[0]])
		end = at[1]
		move := cursorMove.FindStringSubmatch(s[at[0]:at[1]])
		if move == nil {
			continue
		}
		n, _ := strconv.Atoi(move[1])
		n = max(n, 1)
		if move[2] == "G" {
			if n = n - 1 - col; n < 0 { // back over what is written: keep the two texts apart
				col += n
				b.WriteByte(' ')
				continue
			}
		}
		text(strings.Repeat(" ", min(n, 256)))
	}
	text(s[end:])
	return b.String()
}

// columns is how many columns of the terminal a character takes: none for one that combines with the character before
// (an accent, as macOS spells them in paths), two for the wide ones (Chinese, Japanese, Korean, emoji).
func columns(r rune) int {
	switch {
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		return 0
	case r >= 0x1100 && r <= 0x115f, r >= 0x2e80 && r <= 0xa4cf, r >= 0xac00 && r <= 0xd7a3, r >= 0xf900 && r <= 0xfaff,
		r >= 0xfe30 && r <= 0xfe6f, r >= 0xff00 && r <= 0xff60, r >= 0xffe0 && r <= 0xffe6, r >= 0x1f300 && r <= 0x1faff,
		r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}

// setup runs the local config's session_setup command for the dispatch's purpose in the worktree, before the agent
// starts: whatever the person needs there (an identity for the agent, tooling). Its output goes to the session's
// log. A command that fails, or runs past two minutes, stops the session: its agent would run without it.
func (m *Manager) setup(ctx context.Context, s dispatch.Session, worktree string) error {
	command := strings.TrimSpace(m.Setup[s.Dispatch.Purpose])
	if command == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = worktree
	cmd.Env = append(inheritedEnv(s), sessionEnv(s)...)
	out, err := cmd.CombinedOutput()
	m.logf("session %d: session_setup (%s): %s", s.ID, s.Dispatch.Purpose, strings.TrimSpace(string(out)))
	if err != nil {
		return fmt.Errorf("session_setup for %s failed: %v: %s", s.Dispatch.Purpose, err, m.tail(s, out))
	}
	return nil
}

// githubLoginQuery asks gh which GitHub identity it acts as. GraphQL's viewer answers for an App's installation token
// too (its bot login), where REST /user answers 403.
var githubLoginQuery = []string{"api", "graphql", "-f", "query={viewer{login}}", "--jq", ".data.viewer.login"}

// githubLoginPattern is what a GitHub login looks like: a user's, or an App's bot (name[bot]).
var githubLoginPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,98})(?:\[bot\])?$`)

// githubLogin starts asking the gh on PATH, in the worktree and with the session's details (as session_setup and the
// agent get them, so a per-purpose identity wrapper answers as it will for the agent), which GitHub login the session
// acts as. It returns a function that waits for the answer: "" when gh fails, prints anything but one login, or takes
// longer than GitHubLoginTimeout. The session never waits on it: only its started event does. gh's output is never
// logged, so a token it might print goes nowhere.
func (m *Manager) githubLogin(ctx context.Context, s dispatch.Session, worktree string) func() string {
	timeout := m.GitHubLoginTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	answer := make(chan string, 1)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "gh", githubLoginQuery...)
		cmd.Dir = worktree
		cmd.Env = append(inheritedEnv(s), sessionEnv(s)...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		// A timeout kills gh and whatever it ran, and a leftover that still holds its output open does not hold the answer.
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		login := strings.TrimSpace(string(out))
		switch {
		case err != nil:
			m.logf("session %d: no GitHub login for the started event: gh: %v", s.ID, err)
			login = ""
		case !githubLoginPattern.MatchString(login):
			m.logf("session %d: no GitHub login for the started event: gh answered no login", s.ID)
			login = ""
		}
		answer <- login
	}()
	return sync.OnceValue(func() string { return <-answer })
}

// sessionEnv is what session_setup and the agent learn about their session, as POIMO_* and COLLIE_* (sessionVars).
// POIMO_ENVIRONMENT is the environment an
// ops session acts on: the dispatch's, else its binding's; it is always set, empty when there is none, so a value
// inherited from the machine's own environment never reaches a session.
func sessionEnv(s dispatch.Session) []string {
	return sessionVars(
		"SESSION_ID", strconv.FormatInt(s.ID, 10), "PURPOSE", s.Dispatch.Purpose,
		"PROJECT", s.Dispatch.Project, "CODEBASE", s.Dispatch.Codebase,
		"ENVIRONMENT", sessionEnvironment(s),
	)
}

// sessionEnvironment is the environment a session acts on: the dispatch's, else its binding's (an ops binding is
// scoped to one environment), else none. A name that is only spaces is none. When both name one, it is the same: an offer
// where they differ is declined (dispatch.Dispatcher).
func sessionEnvironment(s dispatch.Session) string {
	if e := strings.TrimSpace(s.Dispatch.Environment); e != "" {
		return e
	}
	return strings.TrimSpace(s.Binding.Environment)
}

// writeReviewSchema writes the review shape to the session dir and returns its path.
func writeReviewSchema(dir string) (string, error) {
	schema := filepath.Join(dir, "review.schema.json")
	if err := os.WriteFile(schema, reviewSchema, 0o600); err != nil {
		return "", fmt.Errorf("writing the review schema: %w", err)
	}
	return schema, nil
}

// readReview returns the review the agent answered with (ReviewFile), when it wrote one with a known verdict, and that a
// guardedReviewer finds whole. The error says why there is none to send.
func (m *Manager) readReview(id int64, dir string, a Adapter) (json.RawMessage, error) {
	b, err := os.ReadFile(filepath.Join(dir, ReviewFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("it wrote no review file")
	}
	if err != nil {
		return nil, fmt.Errorf("its review file cannot be read: %w", err)
	}
	if g, ok := a.(guardedReviewer); ok {
		if err := g.CheckReview(b); err != nil {
			m.logf("session %d: the review the agent wrote is not valid; not sent: %v", id, err)
			return nil, fmt.Errorf("its review file is not valid: %w", err)
		}
	}
	var r struct {
		Verdict string `json:"verdict"`
	}
	if json.Unmarshal(b, &r) != nil || (r.Verdict != "approve" && r.Verdict != "changes_requested" && r.Verdict != "escalate") {
		m.logf("session %d: the review the agent wrote is not valid; not sent", id)
		return nil, errors.New("its review file has no known verdict")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, b); err != nil {
		return nil, err
	}
	return compact.Bytes(), nil
}

// typeKeys types an answer into the agent's terminal, one key at a time: Claude Code drops keys that arrive while it
// is still drawing the dialog, or together in one read.
func typeKeys(tty *os.File, keys []string, settle, gap time.Duration, last func()) {
	time.Sleep(settle)
	for i, k := range keys {
		if i > 0 {
			time.Sleep(gap)
		}
		if i == len(keys)-1 && last != nil {
			last()
		}
		if _, err := tty.WriteString(k); err != nil {
			return
		}
	}
}

func (m *Manager) killGrace() time.Duration {
	if m.KillGrace > 0 {
		return m.KillGrace
	}
	return 10 * time.Second
}

// stop sends the agent's process group SIGTERM, then SIGKILL after KillGrace, and waits for it.
func (m *Manager) stop(cmd *exec.Cmd, waited <-chan error) {
	grace := m.killGrace()
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-waited:
	case <-time.After(grace):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-waited
	}
}

func exitCode(cmd *exec.Cmd, err error) int {
	if err == nil && cmd.ProcessState != nil {
		return cmd.ProcessState.ExitCode()
	}
	if cmd.ProcessState != nil && cmd.ProcessState.Exited() {
		return cmd.ProcessState.ExitCode()
	}
	return -1 // killed by a signal, or stopped
}

// renew keeps the session token alive: it renews it RenewBefore its expiry, and reports on dead when collie says the
// session is gone or the machine was revoked.
func (m *Manager) renew(ctx context.Context, s dispatch.Session, dead chan<- error) {
	before := m.RenewBefore
	if before <= 0 {
		before = 10 * time.Minute
	}
	expires := s.Accepted.ExpiresAt
	for {
		wait := time.Until(expires) - before
		if expires.IsZero() || wait < time.Second {
			wait = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		next, err := m.API.RenewSessionToken(ctx, s.ID)
		switch {
		case err == nil:
			expires = next
		case ctx.Err() != nil:
			return
		case errors.Is(err, machine.ErrRevoked):
			m.revoked(err) // the machine is cut off: the runner stops, and this session with it
			dead <- err
			return
		case errors.Is(err, machine.ErrGone):
			dead <- err // only this session ended
			return
		default:
			m.logf("session %d: renewing the token: %v (retrying)", s.ID, err)
			expires = time.Now().Add(before + time.Minute) // try again in a minute
		}
	}
}

// report sends a lifecycle event, retrying network errors and collie's "send it again" a few times. It still
// reports while poimo-agent shuts down (ctx cancelled), so the session's slot is freed.
func (m *Manager) report(ctx context.Context, sessionID int64, event string, send func(context.Context) error) {
	wait := m.RetryWait
	if wait <= 0 {
		wait = 2 * time.Second
	}
	for attempt := 1; attempt <= 5; attempt++ {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		err := send(c)
		cancel()
		switch {
		case err == nil:
			return
		case errors.Is(err, machine.ErrRevoked):
			m.logf("session %d: %s event not recorded: %v", sessionID, event, err)
			m.revoked(err)
			return
		case errors.Is(err, machine.ErrGone):
			m.logf("session %d: %s event not recorded: %v", sessionID, event, err)
			return
		}
		m.logf("session %d: reporting %s (attempt %d): %v", sessionID, event, attempt, err)
		time.Sleep(wait * time.Duration(attempt))
	}
}

// repoless reports whether the session works without a repo: a coordinator, QA or repoless loop session. A loop that
// targets a codebase runs in a worktree, like a build.
func repoless(s dispatch.Session) bool {
	return bindings.RepolessDispatch(s.Dispatch.Purpose, s.Dispatch.LoopWorkspace)
}

// ScratchPath is the working directory of a session without a repo: <session dir>/work.
func ScratchPath(sessionDir string) string { return filepath.Join(sessionDir, "work") }

func mcpURL(s dispatch.Session) string {
	if s.Accepted.MCPURL != "" {
		return s.Accepted.MCPURL
	}
	return s.Dispatch.MCPURL
}

// payloadText is the job reference as collie writes it (RunnerDispatch#payload), from the offer's payload field or,
// when missing, rebuilt from its kind and reference, without the "collie " prefix older collies wrote.
func payloadText(d machine.Dispatch) string {
	var p string
	if len(d.Payload) > 0 && d.Payload[0] == '"' {
		_ = jsonUnmarshalString(d.Payload, &p)
	}
	if p != "" {
		return p
	}
	if d.Kind == "work_goal" && d.Codebase != "" {
		return fmt.Sprintf("work_goal #%s in %s", d.Reference, d.Codebase)
	}
	return fmt.Sprintf("%s #%s", d.Kind, d.Reference)
}
