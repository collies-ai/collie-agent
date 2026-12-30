package session

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/transcript"
)

// Launch is everything an adapter needs to build the agent's command.
type Launch struct {
	Name           string // a short name for the session, shown where the agent shows sessions
	Worktree       string // the working directory
	Prompt         string
	MCPURL         string
	PermissionMode string // the binding's mode: auto, full or plan
	Purpose        string // the dispatch's purpose: code, research, reviewer, qa-browser, coordinator or loop
	// LoopWorkspace is a loop dispatch's loop_workspace: "codebase" runs it in its worktree with shell and files
	// (headless), anything else isolated like the coordinator.
	LoopWorkspace string
	Binary        string // the agent CLI's resolved path
	// TokenEnv is the environment variable that holds the session token: adapters reference it and never write the
	// token itself to a file or a command line, where other users could read it.
	TokenEnv   string
	SessionDir string // private to this session (0700), outside the worktree
	// PhoneNotifications lets the agent push to the person's phone; off, Claude Code is told someone is at the
	// terminal (CLAUDE_CLIENT_PRESENCE_FILE), which keeps its pushes quiet.
	PhoneNotifications bool
	// RemoteControl starts Claude Code with Remote Control (--remote-control Name), so the session shows in
	// claude.ai/code and its link is reported to collie. Off, the session runs the same way without it.
	RemoteControl bool
	// AgentSession is the agent's own id for the session: the Claude Code session uuid poimo-agent picks at launch
	// (--session-id), or the Codex thread to resume. Resume relaunches that session instead of starting a new one, on
	// Prompt (the resume prompt).
	AgentSession string
	Resume       bool
	// PRCheckout says the worktree is a pull request's head that nobody vetted yet (a review started at its PR head):
	// the agent starts without any configuration the repo itself carries (Claude Code's project and local settings
	// with their hooks, Codex's project config and rules), so opening the PR runs none of its code. The person's own
	// configuration and poimo-agent's are kept. Repo is the bound repo the worktree belongs to.
	PRCheckout bool
	Repo       string
	// QA is what a QA session gets besides poimo's MCP (nil for any other).
	QA *QALaunch
}

// Command is the agent process to start.
type Command struct {
	Binary string
	Args   []string
	Env    []string // added to the environment
	// Environ, when set, turns the environment poimo-agent runs with into the agent's, before Env and the session's
	// variables are added: an agent that must not inherit some of it.
	Environ func(base []string) []string
	// StopTree says the agent works in processes outside its process group: a stop ends its whole process tree.
	StopTree bool
	// TTY runs the agent in a pseudo-terminal: for an interactive CLI.
	TTY bool
	// Answers are typed into the terminal when a startup dialog shows (TTY only): once each, and only while the agent
	// is starting, before it did any work (no activity file) and within StartupWindow.
	Answers []Answer
	// IdleFiles says the agent touches ActivityFile and IdleFile in the session dir (through its hooks): the manager
	// ends it once it has been idle for the idle timeout, typing ExitInput first (TTY only).
	IdleFiles bool
	ExitInput string
	// ShowsLink says the agent shows a session link (Claude Code with Remote Control): a resumed session waits a
	// little for it before it reports resumed.
	ShowsLink bool
}

// StartupWindow is how long after the start a startup dialog is still answered.
const StartupWindow = 2 * time.Minute

// Answer is typed into an interactive agent when a dialog shows while it starts up. Match finds the dialog's first
// line in the output (without escape codes). Then, with Respond, the dialog's lines so far are passed on every new
// line until it is done, and the keys it returns are typed one by one (none: the dialog was not understood and is
// left to a person); without Respond, Input is typed right away.
type Answer struct {
	Match   *regexp.Regexp
	Input   string
	Respond func(lines []string) (keys []string, done bool)
	// Folder, set on a question whose answer trusts a folder, reads the folder the screen names from the lines right
	// before the question and the dialog's own: the answer is typed only once the manager checked it (mayTrust). An
	// error leaves the question to a person.
	Folder func(before, lines []string) (shownFolder, error)
}

// shownFolder is the folder a trust question names on the screen.
type shownFolder struct {
	// paths are the readings of the path: a wrapped one loses the space it wraps at. None: the screen shows no path.
	paths []string
	// checkout says the question names the repo's main checkout, never the worktree the agent started in.
	checkout bool
}

func (a Answer) respond(lines []string) ([]string, bool) {
	if a.Respond != nil {
		return a.Respond(lines)
	}
	return []string{a.Input}, true
}

// The marker files an interactive agent's hooks touch in its session dir: activity when it works (a prompt, a tool),
// idle when it stops and waits for input.
const (
	ActivityFile = "activity"
	IdleFile     = "idle"
)

// PresenceFile, in the session dir, tells Claude Code someone is at the terminal so it does not push to the phone.
const PresenceFile = "presence"

// Adapter knows how to run one agent CLI on a collie job.
type Adapter interface {
	// Binary is the CLI to run (looked up in PATH).
	Binary() string
	Command(l Launch) (Command, error)
	// Observe reads one line of the agent's output (raw, escape codes included) for the session link and token usage.
	Observe(line string, o *Observed)
	// NewSessionID is the id poimo-agent gives a new session of this agent (Launch.AgentSession), or "" when the agent
	// picks its own and Observe reports it (Observed.Thread).
	NewSessionID() string
	// HasTranscript says whether the agent kept the session with this id on disk, so it can be resumed.
	HasTranscript(id string) bool
}

// What an Adapter may also know how to do:
type (
	// sessionsIn is an adapter that keeps its agent's files in the sessions dir: In returns it for one.
	sessionsIn interface{ In(dir string) Adapter }
	// verifier checks that the program found is the agent's CLI, not another of the same name.
	verifier interface{ Verify(binary string) error }
	// purposeLimiter runs only some purposes (Purposes, see AgentPurposes): RunsPurpose says why not this one, in the
	// binding's permission mode.
	purposeLimiter interface {
		Purposes() []string
		RunsPurpose(purpose, permissionMode string) error
	}
	// promptNoter adds a note about the worktree to a new session's prompt. PRPromptNote is the note when the worktree
	// holds a PR's files: what it takes from the repo comes from base, a commit of the default branch ("" when unknown).
	promptNoter interface {
		PromptNote(worktree string) string
		PRPromptNote(ctx context.Context, repo, base string) string
	}
	// guardedReviewer is an agent whose CLI cannot be held to poimo's limits by its flags alone in a review. Its session
	// starts at the PR's head or fails, so Preflight checks the PR's files before any process has the token; and its
	// answer is sent only when CheckReview finds nothing wrong, else the session ends with the reason.
	guardedReviewer interface{ CheckReview(b []byte) error }
	// preflighter checks a launch before the agent starts, with the session's environment but for its token. An error
	// refuses the session, with Observed telling a failed login; agentBlocked also refuses the agent (Manager.block).
	preflighter interface {
		Preflight(ctx context.Context, l Launch, env []string) (Observed, error)
	}
	// processChecker checks the processes the agent started: it returns the ones it looked for once they run, nil
	// while they do not, and an error when the agent must be stopped.
	processChecker interface {
		CheckProcesses(ctx context.Context, pid int) ([]proc, error)
	}
	// stderrObserver is an agent whose events come on stdout only: what it prints on stderr goes to ObserveStderr
	// instead of Observe, so nothing written there is taken for an event.
	stderrObserver interface {
		ObserveStderr(line string, o *Observed)
	}
	// endChecker says why a session that ended by itself failed though its exit code may say otherwise, or "".
	endChecker interface {
		EndProblem(o Observed, exitCode int) string
	}
	// tokenWriter is an agent that cannot read the session token from the environment (agy expands no variable in its
	// MCP config): WriteToken puts it in the session dir right before the agent starts, after Preflight, and the func it
	// returns, called once the agent ended, removes it and says why the session was not limited to poimo's tools ("" when
	// it was; the agent is then blocked here).
	tokenWriter interface {
		WriteToken(l Launch, token string) (done func() string, err error)
	}
	// prCheckoutPreparer changes a review's worktree, which holds a PR's files, before the agent starts: what the agent
	// would read by itself from it comes from base, a commit of the default branch ("" when unknown). An error refuses
	// the session.
	prCheckoutPreparer interface {
		PreparePRCheckout(ctx context.Context, repo, worktree, base string) error
	}
)

// agentBlocked is why this machine must not run an agent at all for now.
type agentBlocked struct{ reason string }

func (e agentBlocked) Error() string { return e.reason }

// TranscriptSource is an Adapter whose agent keeps a transcript of the session on disk that poimo-agent ships to
// collie (collie goal #192), with no change or flag on the agent. Adding an agent to the session viewer is
// implementing it.
type TranscriptSource interface {
	// TranscriptPath is the transcript file of the agent's session with this id, or "" while there is none.
	TranscriptPath(agentSession string) string
	// TranscriptAdapter turns that file's lines into transcript events.
	TranscriptAdapter() transcript.Adapter
}

// MCPServerName is the name poimo's MCP server gets in every session, for every agent: its tools are
// mcp__poimo_agent__* (mcp__collie_agent__* before the rename to poimo). It is not "poimo" (nor "collie") on purpose:
// Claude Code keeps a needs-auth cache keyed only by server name (<config dir>/mcp-needs-auth-cache.json), shared by
// every session of the person, and skips a server whose name is marked there. A person's own Claude Code often has a
// server named "poimo" or "collie" (poimo's setup snippet); while it waits for a sign-in, a session whose server had
// that name would start without poimo's tools (goal 189). Codex merges -c mcp_servers.<name>.* into a person's own
// [mcp_servers.<name>] of the same name. Prompts never name it.
const MCPServerName = "poimo_agent"

// Observed is what the output told about the session so far.
type Observed struct {
	URL   string
	Usage *machine.Usage
	// MCPUnavailable is why collie's MCP server is not available in the session, when the output says so (a headless
	// Claude session's init event): the session cannot do its job without it, so it is stopped and collie is told.
	MCPUnavailable string
	// Thread is the agent's own session id when its output tells it (codex's thread.started).
	Thread string
	// AuthFailure is what the agent said when its output tells it could not log in (codex's turn failing on a token it
	// could not refresh): the session is reported as an auth failure, not as work that went wrong.
	AuthFailure string
	// UsageLimit is what the agent said when its output tells it hit its usage limit (codex's turn failing with "You've
	// hit your usage limit"): the session is reported as a usage limit, not as work that went wrong. Its transcript
	// (LimitReader) is the surer source, with the reset time.
	UsageLimit string
	// Initialized says the agent started its session (a headless Claude session's init event).
	Initialized bool
	// NoTurn is why the agent ended before its first turn, when its output says so (a headless Claude session whose
	// --resume found no session: "No conversation found with session ID", or a failed result with no turn).
	NoTurn string
	// RateLimit is the last usage state the output showed (a headless Claude session's rate_limit_event), UsedCredit
	// whether any of them was on credit, and APIKey whether the agent runs on an API key (its init event's
	// apiKeySource): the session's billing comes from them.
	RateLimit  *machine.AgentUsage
	UsedCredit bool
	APIKey     bool
	// For an endChecker and a processChecker (grok): Working says a turn started, MCPReached that a call to collie's MCP
	// server worked, Result that the final result came, ResultError what it said went wrong, and ErrorLine the last
	// error the CLI printed.
	Working     bool
	MCPReached  bool
	Result      bool
	ResultError string
	ErrorLine   string
	// Refused are the tools the agent refused to run because nobody could approve them (agy's denied_actions). Its run
	// may have stopped there, with a successful result that did not do the job, or gone on (EndedRefused).
	Refused []string
	// NotRun is the last step the agent's CLI did not run, while nothing the agent did follows it. RefusedStep says a
	// refused step showed at all, Answered that the final result has text, and steps are the steps that started (agy).
	NotRun      *notRun
	RefusedStep bool
	Answered    bool
	steps       map[int]bool
}

// UsageLimit is an agent hitting its plan's usage limit: what it said, and when the limit lifts (zero when its output
// does not tell).
type UsageLimit struct {
	Message  string
	ResetsAt time.Time
}

// LimitReader is an Adapter that can tell, from the transcript it keeps (TranscriptSource), that its session ended on
// its usage limit. UsageLimitIn returns nil when the transcript shows none; exitCode is how the agent exited (-1 while
// it runs).
type LimitReader interface {
	UsageLimitIn(transcript string, exitCode int) *UsageLimit
}

// AuthReader is an Adapter that can tell, from the transcript it keeps (TranscriptSource), that its session ended on a
// failed login. AuthFailureIn returns the agent's message, or "" when the transcript shows none; exitCode is how the
// agent exited (-1 while it runs).
type AuthReader interface {
	AuthFailureIn(transcript string, exitCode int) string
}

// APIErrorReader is an Adapter that can tell, from the transcript it keeps (TranscriptSource), that its turn stopped on
// a passing API error (the connection lost mid-response, the API unreachable): one a person gets past by telling the
// agent to go on. APIErrorIn returns the agent's message, or "" when the last thing in the transcript is not one.
type APIErrorReader interface {
	APIErrorIn(transcript string) string
}

// authTail is how much of the end of a transcript AuthFailureIn reads: a login failure is the last thing the agent did.
const authTail = 256 * 1024

// readTail returns the complete lines of the last authTail bytes of the file at path.
func readTail(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var off int64
	if st, err := f.Stat(); err == nil && st.Size() > authTail {
		off = st.Size() - authTail
	}
	b := make([]byte, authTail)
	n, _ := f.ReadAt(b, off)
	lines := strings.Split(string(b[:n]), "\n")
	if off > 0 && len(lines) > 0 {
		lines = lines[1:] // cut in the middle
	}
	return lines
}

// Adapters are the agents poimo-agent can run, by the name collie uses in bindings.
var Adapters = map[string]Adapter{
	"claude": Claude{},
	"codex":  Codex{},
	"grok":   Grok{},
	"agy":    Agy{},
}

// AgentPurposes are the purposes of the agents that do not run all of them, for the heartbeat's agent_purposes: the same
// rule an offer is accepted or declined by (purposeLimiter).
func AgentPurposes() map[string][]string {
	out := map[string][]string{}
	for name, a := range Adapters {
		if l, ok := a.(purposeLimiter); ok {
			out[name] = l.Purposes()
		}
	}
	return out
}

// Claude runs an interactive Claude Code session in a pseudo-terminal, starting on the prompt. With the machine's
// remote_control setting it runs with Remote Control (`claude --remote-control <name> <prompt>`), so it shows in
// claude.ai/code and the mobile app and a person can watch or step in; Remote Control needs an interactive session. Only collie's MCP is loaded
// (--strict-mcp-config), with the session token.
//
// An interactive session does not exit when its work is done: hooks touch the activity and idle files, and the
// manager types /exit once it has been idle long enough. Claude reports its usage to collie itself (runner_rules).
type Claude struct{}

// Binary is claude.
func (Claude) Binary() string { return "claude" }

// claudePermission maps the binding's permission mode to Claude Code's: auto is Claude's own auto mode (it decides
// what needs a person and works on its own otherwise), full skips every prompt, plan only plans. Anything else is
// auto. A Claude Code without auto mode gets acceptEdits for auto (claudeMode).
var claudePermission = map[string]string{"auto": "auto", "full": "bypassPermissions", "plan": "plan"}

// claudeModes reads the permission modes a claude CLI accepts from its --help ("choices: ..."); tests replace it.
var claudeModes = func(binary string) []string {
	if binary == "" {
		return nil
	}
	if real, err := filepath.EvalSymlinks(binary); err == nil {
		binary = real // the native installer links claude to the current version: an upgrade is a new path
	}
	if v, ok := claudeModesCache.Load(binary); ok {
		return v.([]string)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, binary, "--help").Output()
	modes := parseClaudeModes(string(out))
	claudeModesCache.Store(binary, modes)
	return modes
}

var claudeModesCache sync.Map

var (
	claudeModesFlag = regexp.MustCompile(`--permission-mode[^(]*\(choices:([^)]*)\)`)
	quoted          = regexp.MustCompile(`"([A-Za-z]+)"`)
)

// parseClaudeModes finds the choices of --permission-mode in claude's help text, nil when it lists none.
func parseClaudeModes(help string) []string {
	m := claudeModesFlag.FindStringSubmatch(help)
	if m == nil {
		return nil
	}
	var modes []string
	for _, q := range quoted.FindAllStringSubmatch(m[1], -1) {
		modes = append(modes, q[1])
	}
	return modes
}

// claudeMode is the --permission-mode for the binding's mode with this claude: auto falls back to acceptEdits when
// the CLI does not list auto (or its help could not be read).
func claudeMode(permissionMode, binary string) string {
	mode, ok := claudePermission[permissionMode]
	if !ok {
		mode = claudePermission["auto"]
	}
	if mode == "auto" && !slices.Contains(claudeModes(binary), "auto") {
		return "acceptEdits"
	}
	return mode
}

// trustDialog is a wording of the dialog Claude Code shows in a repo it was never trusted in.
type trustDialog struct {
	question *regexp.Regexp
	// yes is the label of the option that trusts the folder, whole and compacted (trustLabel): a label that says more
	// may trust more, and is left to a person.
	yes string
	// heading is the line above the question that starts the dialog, when the question is not its first one.
	heading *regexp.Regexp
}

// claudeTrustRepository is the wording of 2.1.355 and later, in a worktree, with "No, exit" selected. The question is
// matched whole: "Trust this repository and your home folder?" trusts more than the repo.
var claudeTrustRepository = trustDialog{question: regexp.MustCompile(`(?i)^\s*trust\s*this\s*repository\s*\?\s*$`), yes: "yes,itrustthisrepository"}

// claudeTrustDialogs are the wordings poimo-agent answers: also the one up to 2.0, with "Yes, proceed" selected, and the
// one of the earlier 2.1 releases, which names the folder above its question.
var claudeTrustDialogs = []trustDialog{
	claudeTrustRepository,
	{question: regexp.MustCompile(`(?i)do\s*you\s*trust\s*the\s*files\s*in\s*this\s*folder\s*\?`), yes: "yes,proceed"},
	{question: regexp.MustCompile(`(?i)is\s*this\s*a\s*project\s*you\s*created\s*or\s*one\s*you\s*trust\s*\?`), yes: "yes,itrustthisfolder",
		heading: regexp.MustCompile(`(?i)^\s*accessing\s*workspace\s*:\s*$`)},
}

// claudeTrust matches the question of a trust dialog and nothing else: an option label such as "Yes, proceed" also
// appears in other dialogs. Claude Code keeps the trust for the repo's main checkout, for good, so poimo-agent accepts
// it only for a checkout inside the allowed folders (claudeTrustKeys, claudeTrustFolder, Manager.mayTrust). A repo the
// person already trusted asks nothing in its worktrees.
var claudeTrust = func() *regexp.Regexp {
	var questions []string
	for _, d := range claudeTrustDialogs {
		questions = append(questions, d.question.String())
	}
	return regexp.MustCompile(strings.Join(questions, "|"))
}()

// trustDialogOf is the wording a dialog's first line asks with.
func trustDialogOf(lines []string) (trustDialog, bool) {
	if len(lines) > 0 {
		for _, d := range claudeTrustDialogs {
			if d.question.MatchString(lines[0]) {
				return d, true
			}
		}
	}
	return trustDialog{}, false
}

var (
	// trustOption is an option of the trust dialog, as trustLabel gives it.
	trustOption = regexp.MustCompile(`^(yes|no),`)
	trustNumber = regexp.MustCompile(`^\d+\.`)
	// trustEnd is the dialog's footer: every option has been drawn by then.
	trustEnd = regexp.MustCompile(`(?i)enter\s*to\s*confirm`)
)

// trustLabel is a line of the trust dialog compacted (no spaces, lower case, frame, marker and number removed), and
// whether the marker of the selected option was on it.
func trustLabel(line string) (label string, marked bool) {
	t := strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(line, "\u00a0", " ")), ""))
	t = strings.Trim(t, "│|")
	marked = strings.HasPrefix(t, "❯") || strings.HasPrefix(t, ">")
	return trustNumber.ReplaceAllString(strings.TrimLeft(t, "❯>"), ""), marked
}

// Keys of a terminal.
const (
	keyUp    = "\x1b[A"
	keyDown  = "\x1b[B"
	keyEnter = "\r"
)

// claudeTrustKeys answers the trust dialog with "Yes": once its footer shows, it moves the selection from the selected
// option (❯) to the "Yes" one, then confirms. A dialog whose options it cannot tell apart is left to a person, never
// answered blind: Enter on a default "No, exit" ends the session.
func claudeTrustKeys(lines []string) ([]string, bool) {
	if len(written(lines)) > 40 {
		return nil, true // no footer: not the dialog we know
	}
	if !trustEnd.MatchString(lines[len(lines)-1]) {
		return nil, false
	}
	dialog, ok := trustDialogOf(lines)
	if !ok {
		return nil, true
	}
	selected, yes, n := -1, -1, 0
	for _, line := range lines {
		label, marked := trustLabel(line)
		if !trustOption.MatchString(label) {
			continue
		}
		if marked {
			selected = n
		}
		if label == dialog.yes {
			yes = n
		}
		n++
	}
	if selected < 0 || yes < 0 {
		return nil, true
	}
	var keys []string
	for i := selected; i < yes; i++ {
		keys = append(keys, keyDown)
	}
	for i := selected; i > yes; i-- {
		keys = append(keys, keyUp)
	}
	return append(keys, keyEnter), true
}

// written leaves out the blank lines: a terminal ends a line with more than one of \r and \n, and each one splits.
func written(lines []string) []string {
	var out []string
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

// maxPathLines is how many lines of the screen a path may take: more than the longest path needs.
const maxPathLines = 8

// claudeTrustFolder reads the folder the trust dialog names, and fails when it names more than one. "Trust this
// repository?" is followed by the main checkout's path, whole: one too long for the terminal wraps, each of its lines
// after a vertical bar. The older questions name the folder Claude Code started in, below the question or, in the
// wording with a heading, between the two.
func claudeTrustFolder(before, lines []string) (shownFolder, error) {
	before, lines = written(before), written(lines)
	dialog, ok := trustDialogOf(lines)
	if !ok {
		return shownFolder{}, errors.New("the screen shows no question that is known")
	}
	body := lines[1:]
	if i := slices.IndexFunc(body, func(line string) bool { label, _ := trustLabel(line); return trustOption.MatchString(label) }); i >= 0 {
		body = body[:i]
	}
	if dialog.question == claudeTrustRepository.question {
		var pieces []string
		for _, line := range body {
			piece, wrapped := strings.CutPrefix(strings.TrimLeft(line, " "), "│")
			if len(pieces) > 0 && !wrapped {
				break
			}
			if wrapped {
				piece = strings.TrimPrefix(piece, " ")
			}
			pieces = append(pieces, strings.TrimRight(piece, " "))
			if !wrapped {
				break
			}
		}
		if len(pieces) == 0 || len(pieces) > maxPathLines || !strings.HasPrefix(pieces[0], "/") {
			return shownFolder{}, errors.New("the screen shows no path that can be read")
		}
		if more := pathsIn(body[len(pieces):]); len(more) > 0 {
			return shownFolder{}, fmt.Errorf("the screen names %q too", more[0])
		}
		return shownFolder{paths: joinWrapped(pieces), checkout: true}, nil
	}
	paths := pathsIn(body)
	if dialog.heading != nil {
		for i := len(before) - 1; i >= 0; i-- {
			if dialog.heading.MatchString(before[i]) {
				paths = append(paths, pathsIn(before[i+1:])...)
				break
			}
		}
	}
	if len(paths) == 0 {
		paths = pathsIn(before) // not where it is expected: whatever is there must still be the session's
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	if len(paths) > 1 {
		return shownFolder{}, fmt.Errorf("the screen names more than one folder: %q", paths)
	}
	return shownFolder{paths: paths}, nil
}

// pathsIn are the lines that are an absolute path, without their frame.
func pathsIn(lines []string) []string {
	var paths []string
	for _, line := range lines {
		if path := strings.Trim(line, " │|"); strings.HasPrefix(path, "/") {
			paths = append(paths, path)
		}
	}
	return paths
}

// joinWrapped are the paths that wrapped lines may stand for: with and without a space at each break.
func joinWrapped(pieces []string) []string {
	paths := []string{pieces[0]}
	for _, piece := range pieces[1:] {
		var next []string
		for _, p := range paths {
			next = append(next, p+piece, p+" "+piece)
		}
		paths = next
	}
	return paths
}

// Command writes the MCP config and the hooks settings (0600, in the session dir) and builds the claude command line.
func (Claude) Command(l Launch) (Command, error) {
	mode := claudeMode(l.PermissionMode, l.Binary)
	mcp := map[string]any{"mcpServers": map[string]any{MCPServerName: map[string]any{
		"type":    "http",
		"url":     l.MCPURL,
		"headers": map[string]string{"Authorization": "Bearer ${" + l.TokenEnv + "}"},
	}}}
	mcpPath := filepath.Join(l.SessionDir, "mcp.json")
	if l.Purpose == bindings.QAPurpose {
		if l.QA == nil {
			return Command{}, errors.New("a QA session needs its browser")
		}
		l.QA.addServers(mcp["mcpServers"].(map[string]any))
	}
	if err := writeJSON(mcpPath, mcp); err != nil {
		return Command{}, fmt.Errorf("writing the MCP config: %w", err)
	}
	settingsPath := filepath.Join(l.SessionDir, "settings.json")
	settings := claudeSettings(l.SessionDir)
	if l.Purpose == "code" {
		settings["permissions"] = map[string]any{"allow": claudeMergeRules}
	}
	switch {
	case isolated(l), l.QA != nil:
		settings = claudeCoordinatorSettings
	case codebaseLoop(l):
		// headless: it exits on its own, no idle hooks
		settings = map[string]any{"hooks": map[string]any{"SessionStart": claudeCompactHook}}
	}
	if err := writeJSON(settingsPath, settings); err != nil {
		return Command{}, fmt.Errorf("writing the settings: %w", err)
	}
	var env []string
	if !l.PhoneNotifications {
		// Claude Code skips its phone pushes while this file exists, as if the person were at the terminal.
		presence := filepath.Join(l.SessionDir, PresenceFile)
		if err := os.WriteFile(presence, nil, 0o600); err != nil {
			return Command{}, fmt.Errorf("writing the presence file: %w", err)
		}
		env = append(env, "CLAUDE_CLIENT_PRESENCE_FILE="+presence)
	}
	if isolated(l) {
		return claudeCoordinator(l, mcpPath, settingsPath, env), nil
	}
	if l.QA != nil {
		return claudeQA(l, mcpPath, settingsPath, env), nil
	}
	if codebaseLoop(l) {
		return claudeHeadless(l, mode, mcpPath, settingsPath, env), nil
	}
	var session []string
	switch {
	case l.Resume:
		session = []string{"--resume", l.AgentSession} // the same session, never --fork-session
	case l.AgentSession != "":
		session = []string{"--session-id", l.AgentSession}
	}
	args := session
	if l.RemoteControl {
		args = append(args, "--remote-control", l.Name)
	}
	if l.PRCheckout {
		// Only the person's settings (~/.claude) and ours (--settings): none of the PR's .claude/settings*.json, whose
		// hooks, env, statusLine or apiKeyHelper would run before the review looks at them. Its .mcp.json is already out
		// (--strict-mcp-config).
		args = append(args, "--setting-sources", "user")
	}
	return Command{
		Binary: "claude",
		Env:    env,
		Args: append(args,
			"--permission-mode", mode,
			"--mcp-config", mcpPath, "--strict-mcp-config",
			"--settings", settingsPath,
			l.Prompt,
		),
		TTY:       true,
		Answers:   []Answer{{Match: claudeTrust, Respond: claudeTrustKeys, Folder: claudeTrustFolder}},
		IdleFiles: true,
		ExitInput: "/exit\r",
		ShowsLink: l.RemoteControl,
	}, nil
}

// isolated reports whether the session runs headless and cut off from everything but collie's MCP: the coordinator and
// repoless loops (bindings.PoimoToolsOnly). Those loops run exactly like the coordinator:
// claudeCoordinator and codexCoordinatorIsolation. A loop that targets a codebase is not isolated: it runs in its
// worktree like a build, headless (codebaseLoop).
func isolated(l Launch) bool { return bindings.PoimoToolsOnly(l.Purpose, l.LoopWorkspace) }

// codebaseLoop reports whether the session is a loop run in a checkout of its codebase: shell, files and collie's MCP
// under the binding's permission mode, headless, so it exits when the run is done (claudeHeadless).
func codebaseLoop(l Launch) bool { return bindings.CodebaseLoop(l.Purpose, l.LoopWorkspace) }

// claudeCoordinatorDenied are the built-in tools a coordinator session must never use: it has no repo, and it works
// only through collie's MCP. --tools keeps only Read, and only for the session's own saved tool results
// (claudeToolResultsRule); the deny rules stay as a second fence. Read is not in it: a deny rule would win over the
// path rule that allows it.
var claudeCoordinatorDenied = []string{
	"Bash", "BashOutput", "KillShell", "KillBash", "PowerShell",
	"Edit", "MultiEdit", "Write", "NotebookEdit", "NotebookRead", "Glob", "Grep", "LS",
	"WebFetch", "WebSearch", "Task", "Agent",
}

// claudeCoordinatorSettings turns every hook off. With the person's settings files not loaded, no hook of theirs or of
// their plugins could run anyway; this also covers a hook from any other source. A hook would run with the session's
// environment, session token included.
var claudeCoordinatorSettings = map[string]any{"disableAllHooks": true}

// claudeCoordinator is the command of a coordinator session: headless (`claude -p`, no terminal), so it exits when its
// run is done instead of idling until the idle timeout, and it skips the workspace trust dialog of its scratch dir. It
// streams JSON events, and the final result event carries the session's usage (Observe).
//
// It is isolated from the person's own Claude Code setup, whatever the binding's permission mode:
//   - --setting-sources "" loads none of their settings files (user, project, local), so none of their hooks, plugins,
//     permission rules or environment; --settings adds disableAllHooks on top. Sign-in is not a setting: the
//     subscription's login still works;
//   - --tools "Read" removes every other built-in tool (shell, writes, web, subagents), and the deny list repeats them.
//     Read is there because Claude Code saves a tool result too long to show (a big get_goal or get_coordinator_run)
//     to a file under the session's tool-results dir and hands the agent only its path: without Read the coordinator
//     could not see what it had to act on (collie goal #182). It is allowed only there (claudeToolResultsRule);
//   - --strict-mcp-config with an MCP config holding only collie's server, the only tools it can call, allowed with
//     the server rule mcp__poimo_agent (MCPServerName); anything else that would ask, a Read anywhere else included, is refused (dontAsk
//     where the CLI has it, -p's own refusal otherwise).
//
// A claude too old for these flags refuses to start, and the session ends with that exit code: it never runs with less
// isolation.
//
// Resume continues the goal's earlier coordinator session (AgentSession) with --resume: the same session id, never
// --fork-session, so the tool-results rule still names it and collie sees the same id again. Claude Code finds it
// from any working dir, even after the earlier run's scratch dir was removed.
func claudeCoordinator(l Launch, mcpPath, settingsPath string, env []string) Command {
	var args []string
	switch {
	case l.AgentSession != "" && l.Resume:
		args = append(args, "--resume", l.AgentSession)
	case l.AgentSession != "":
		args = append(args, "--session-id", l.AgentSession)
	}
	// Without a session id the tool-results dir cannot be named: no Read at all.
	tools, allowed := "", "mcp__"+MCPServerName
	if rule := claudeToolResultsRule(l.AgentSession); rule != "" {
		tools, allowed = "Read", allowed+","+rule
	}
	args = append(args, "-p", "--output-format", "stream-json", "--verbose",
		"--setting-sources", "", "--settings", settingsPath, "--tools", tools)
	if slices.Contains(claudeModes(l.Binary), "dontAsk") {
		args = append(args, "--permission-mode", "dontAsk")
	}
	args = append(args,
		"--mcp-config", mcpPath, "--strict-mcp-config",
		"--allowedTools", allowed,
		"--disallowedTools", strings.Join(claudeCoordinatorDenied, ","),
		"--", l.Prompt,
	)
	return Command{Binary: "claude", Env: env, Args: args}
}

// claudeHeadless is the command of a loop session that runs in a checkout of its codebase: headless (`claude -p`, no
// terminal and no Remote Control), so it exits when its run is done instead of idling until the idle timeout, and it
// streams JSON events whose final result carries the session's usage (Observe). Unlike the coordinator it is not
// isolated: it loads the person's settings like a build, keeps every built-in tool (shell, file reads and writes) and
// runs under the binding's permission mode: full skips every prompt, plan only plans, and auto is Claude's auto mode,
// or acceptEdits on a claude without it (claudeMode). Headless, nothing can answer a prompt: what that mode would ask
// a person about (a shell command under acceptEdits) is refused, unless the person's settings allow it with a
// permission rule. collie's MCP is the only MCP server, its tools allowed (mcp__poimo_agent, MCPServerName), so
// they never wait on a prompt nobody can answer. A loop session is never resumed: no --resume.
func claudeHeadless(l Launch, mode, mcpPath, settingsPath string, env []string) Command {
	var args []string
	if l.AgentSession != "" {
		args = append(args, "--session-id", l.AgentSession)
	}
	args = append(args, "-p", "--output-format", "stream-json", "--verbose",
		"--permission-mode", mode,
		"--mcp-config", mcpPath, "--strict-mcp-config",
		"--settings", settingsPath,
		"--allowedTools", "mcp__"+MCPServerName,
		"--", l.Prompt,
	)
	return Command{Binary: "claude", Env: env, Args: args}
}

// claudeToolResultsRule is the permission rule that lets a coordinator session Read the tool results Claude Code saved
// for it, and nothing else: <claude config dir>/projects/<project>/<session id>/tool-results/**. The project part is
// the slug Claude Code makes of the working dir, so it is a wildcard; the session id pins it to this session. "//" makes
// the path absolute in a rule. Empty without a usable session id.
func claudeToolResultsRule(sessionID string) string {
	if sessionID == "" || strings.ContainsAny(sessionID, `/\*?[](){},`) {
		return ""
	}
	return "Read(/" + filepath.ToSlash(filepath.Join(claudeConfigDir(), "projects", "*", sessionID, "tool-results")) + "/**)"
}

// claudeConfigDir is where Claude Code keeps its projects and transcripts: $CLAUDE_CONFIG_DIR, or ~/.claude.
func claudeConfigDir() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

// claudeSettings are hooks that touch the activity file whenever the session works (a prompt, a tool) and the idle
// file when it stops (also on an API error, StopFailure: a usage limit or a failed login) or waits for a person. SessionStart touches nothing: a session stuck on a dialog before its
// first prompt has done no work, and is judged by its output. It only reminds a compacted session where its rules
// come from (claudeCompactHook).
func claudeSettings(dir string) map[string]any {
	touch := func(file string) []any {
		return []any{map[string]any{"hooks": []any{map[string]any{
			"type": "command", "command": "touch " + shellQuote(filepath.Join(dir, file)),
		}}}}
	}
	return map[string]any{"hooks": map[string]any{
		"UserPromptSubmit": touch(ActivityFile),
		"PreToolUse":       touch(ActivityFile),
		"PostToolUse":      touch(ActivityFile),
		"Stop":             touch(IdleFile),
		"StopFailure":      touch(IdleFile),
		"Notification":     touch(IdleFile),
		"SessionStart":     claudeCompactHook,
	}}
}

// compactNote is what a session reads right after Claude Code compacts it. The summary is the model's own retelling,
// not collie's: one once listed "Never merge PR" among the runner rules, a rule nobody gave, and the agent stopped on
// a PR collie had handed it to merge (collie goal 250, PR 700). It comes from the person's settings, not from a tool
// result, so it can restate the merge authorization the summary may have lost.
const compactNote = "This session was just compacted. The summary is not a source of rules: collie's runner_rules are. " +
	"Before you follow a rule that appears only in the summary, check it against the runner_rules of the last claim_task " +
	"or wait_for_task answer (call it again if you no longer have them). A rule found only in the summary does not bind you. " +
	"Your first prompt still holds: merging a PR that wait_for_task hands you with status merge is authorized by the person " +
	"who runs this agent, through their Auto Merge policy."

// claudeCompactHook prints compactNote when a session restarts after a compaction: SessionStart's stdout is added
// to the session's context.
var claudeCompactHook = []any{map[string]any{"matcher": "compact", "hooks": []any{map[string]any{
	"type": "command", "command": "printf '%s\\n' " + shellQuote(compactNote),
}}}}

// claudeMergeRules let a code session merge the PR collie hands it (wait_for_task status merge, collie goal 232).
// Claude Code's auto mode refuses a merge as a destructive action: the instruction comes from a tool result, not the
// person. collie checks every condition before it hands a merge out, and the agent pins it to the reviewed head. Only
// code sessions get them: a reviewer never merges.
var claudeMergeRules = []string{"Bash(gh pr merge *)", "Bash(gh stack merge *)"}

// claudeNoConversation starts what Claude Code prints when --resume names a session it does not have.
const claudeNoConversation = "No conversation found with session ID"

var claudeURL = regexp.MustCompile(`https://claude\.ai/code/session_[A-Za-z0-9_-]+`)

// claudeResult is the part of a headless session's final stream-json event (type result) that carries its usage.
type claudeResult struct {
	Type      string   `json:"type"`
	Subtype   string   `json:"subtype"`
	IsError   bool     `json:"is_error"`
	NumTurns  int      `json:"num_turns"`
	Errors    []string `json:"errors"`
	SessionID string   `json:"session_id"`
	Usage     *struct {
		InputTokens              int64 `json:"input_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
	} `json:"usage"`
	ModelUsage map[string]json.RawMessage `json:"modelUsage"`
}

// Observe finds the claude.ai/code link of the Remote Control session (shown as text or as a terminal hyperlink) and,
// in a headless session, the usage its final result event reports. The interactive one never prints that event: it
// reports its usage to collie itself.
func (Claude) Observe(line string, o *Observed) {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "{") && strings.Contains(trimmed, `"subtype":"init"`) {
		if reason := claudeMCPUnavailable(trimmed); reason != "" && o.MCPUnavailable == "" {
			o.MCPUnavailable = reason
		}
		if apiKey, ok := claudeAPIKeySource(trimmed); ok && apiKey {
			o.APIKey = true
		}
		o.Initialized = true
		return
	}
	if u, ok := ClaudeRateLimit(trimmed, time.Now()); ok {
		o.RateLimit = &u
		if u.State == machine.UsageOnCredit {
			o.UsedCredit = true
		}
		return
	}
	if strings.HasPrefix(trimmed, claudeNoConversation) && o.NoTurn == "" {
		o.NoTurn = trimmed
		return
	}
	// The result event is one JSON object per line; its "type" key is not always first.
	if strings.HasPrefix(trimmed, "{") && strings.Contains(trimmed, `"type":"result"`) {
		var r claudeResult
		if json.Unmarshal([]byte(trimmed), &r) != nil || r.Type != "result" {
			return
		}
		if r.IsError && r.NumTurns == 0 && o.NoTurn == "" {
			// It ended before its first turn: with --resume, the session could not be found or loaded.
			o.NoTurn = r.Subtype
			if len(r.Errors) > 0 {
				o.NoTurn = r.Errors[0]
			}
		}
		if r.Usage != nil {
			o.Usage = &machine.Usage{
				SessionID:                r.SessionID,
				Model:                    mainModel(r.ModelUsage),
				InputTokens:              r.Usage.InputTokens,
				CacheCreationInputTokens: r.Usage.CacheCreationInputTokens,
				CacheReadInputTokens:     r.Usage.CacheReadInputTokens,
				OutputTokens:             r.Usage.OutputTokens,
			}
		}
		return
	}
	if o.URL == "" {
		o.URL = claudeURL.FindString(line)
	}
}

// claudeInit is the part of a headless session's first stream-json event (type system, subtype init) that says how
// each MCP server came up: connected, needs-auth, failed or pending.
type claudeInit struct {
	Type       string `json:"type"`
	Subtype    string `json:"subtype"`
	MCPServers []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"mcp_servers"`
}

// claudeMCPUnavailable reads an init event and says why collie's MCP server, or one of a QA session's own, is not available in the session, or ""
// when it is (or may still come up: pending) or the event does not list it. needs-auth is Claude Code skipping the server because its needs-auth
// cache marks the name (collie goal #189); failed is a server it could not reach.
func claudeMCPUnavailable(line string) string {
	var e claudeInit
	if json.Unmarshal([]byte(line), &e) != nil || e.Type != "system" || e.Subtype != "init" {
		return ""
	}
	for _, s := range e.MCPServers {
		if what := qaServers[s.Name]; what != "" && !slices.Contains([]string{"connected", "pending", ""}, s.Status) {
			return "the QA session's " + what + " did not start: " + s.Status
		}
		if s.Name != MCPServerName {
			continue
		}
		switch s.Status {
		case "connected", "pending", "":
		case "needs-auth":
			return "collie MCP unavailable in the session: needs auth"
		default:
			return "collie MCP unavailable in the session: " + s.Status
		}
	}
	return ""
}

// claudeEntry is the part of a Claude Code transcript line that tells an API error: Claude Code writes a synthetic
// assistant entry with isApiErrorMessage and error "authentication_failed" when it cannot log in (an expired OAuth
// session it could not refresh, or no login at all).
type claudeEntry struct {
	Type              string `json:"type"`
	Timestamp         string `json:"timestamp"`
	IsAPIErrorMessage bool   `json:"isApiErrorMessage"`
	Error             string `json:"error"`
	Message           struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
}

// AuthFailureIn says whether the session's last assistant entry is Claude Code failing to log in, with its text.
func (Claude) AuthFailureIn(path string, _ int) string {
	msg := ""
	for _, line := range readTail(path) {
		if !strings.Contains(line, `"assistant"`) {
			continue
		}
		var e claudeEntry
		if json.Unmarshal([]byte(line), &e) != nil || e.Type != "assistant" {
			continue
		}
		msg = ""
		if e.IsAPIErrorMessage && e.Error == "authentication_failed" {
			msg = "authentication_failed"
			for _, c := range e.Message.Content {
				if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
					msg = strings.TrimSpace(c.Text)
					break
				}
			}
		}
	}
	return msg
}

// APIErrorIn says whether the session's last assistant entry is Claude Code stopping its turn on a passing API error,
// with its text: an API error entry with error "server_error" ("API Error: Connection lost mid-response. The response
// above may be incomplete.", "Can't reach the API server", "Connection refused", "No response from API"). Claude Code
// already retried the request; what is left is the turn, which waits for a person to say go on.
func (Claude) APIErrorIn(path string) string {
	msg := ""
	for _, line := range readTail(path) {
		if !strings.Contains(line, `"assistant"`) {
			continue
		}
		var e claudeEntry
		if json.Unmarshal([]byte(line), &e) != nil || e.Type != "assistant" {
			continue
		}
		msg = ""
		if e.IsAPIErrorMessage && e.Error == "server_error" {
			msg = "server_error"
			for _, c := range e.Message.Content {
				if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
					msg = strings.TrimSpace(c.Text)
					break
				}
			}
		}
	}
	return msg
}

// UsageLimitIn says whether the session's last assistant entry is Claude Code stopping on its usage limit: an API
// error entry with error "rate_limit" whose text says a limit was hit (a plain rate limit Claude Code retries is not
// one). The reset time is read from that text when it carries one Claude Code is known to write ("…|<unix seconds>",
// or "resets 3pm (America/Buenos_Aires)"); otherwise it is unknown.
func (Claude) UsageLimitIn(path string, _ int) *UsageLimit {
	var lim *UsageLimit
	var at time.Time
	for _, line := range readTail(path) {
		if !strings.Contains(line, `"assistant"`) {
			continue
		}
		var e claudeEntry
		if json.Unmarshal([]byte(line), &e) != nil || e.Type != "assistant" {
			continue
		}
		lim = nil
		if !e.IsAPIErrorMessage || e.Error != "rate_limit" {
			continue
		}
		text := ""
		for _, c := range e.Message.Content {
			if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
				text = strings.TrimSpace(c.Text)
				break
			}
		}
		if !claudeLimitText.MatchString(text) {
			continue
		}
		at = time.Now()
		if t, err := time.Parse(time.RFC3339Nano, e.Timestamp); err == nil {
			at = t
		}
		lim = &UsageLimit{Message: text, ResetsAt: claudeResetsAt(text, at)}
	}
	return lim
}

// claudeLimitText is how Claude Code words a usage limit ("Claude AI usage limit reached", "You've hit your limit",
// "5-hour limit reached"), as opposed to a passing rate limit.
var claudeLimitText = regexp.MustCompile(`(?i)usage limit|hit your (usage )?limit|limit reached`)

var (
	claudeResetEpoch = regexp.MustCompile(`\|(\d{9,11})\s*$`)
	claudeResetClock = regexp.MustCompile(`(?i)resets\s+(?:at\s+)?(\d{1,2})(?::(\d{2}))?\s*([ap]m)(?:\s*\(([^)]+)\))?`)
)

// claudeResetsAt reads the reset time from Claude Code's limit text: older versions end it with "|<unix seconds>",
// newer ones say "resets 3pm (America/Buenos_Aires)" (the next such hour after at, in that zone or the machine's). Zero
// when it has neither.
func claudeResetsAt(text string, at time.Time) time.Time {
	if m := claudeResetEpoch.FindStringSubmatch(text); m != nil {
		if n, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			return time.Unix(n, 0)
		}
	}
	m := claudeResetClock.FindStringSubmatch(text)
	if m == nil {
		return time.Time{}
	}
	loc := time.Local
	if m[4] != "" {
		l, err := time.LoadLocation(strings.TrimSpace(m[4]))
		if err != nil {
			return time.Time{}
		}
		loc = l
	}
	hour, _ := strconv.Atoi(m[1])
	minute := 0
	if m[2] != "" {
		minute, _ = strconv.Atoi(m[2])
	}
	if hour < 1 || hour > 12 || minute > 59 {
		return time.Time{}
	}
	hour %= 12
	if strings.EqualFold(m[3], "pm") {
		hour += 12
	}
	return nextClock(at.In(loc), hour, minute)
}

// nextClock is the first hour:minute at or after t, in t's location: that day, or the next.
func nextClock(t time.Time, hour, minute int) time.Time {
	c := time.Date(t.Year(), t.Month(), t.Day(), hour, minute, 0, 0, t.Location())
	if c.Before(t) {
		c = c.AddDate(0, 0, 1)
	}
	return c
}

// mainModel is the model of a result event's modelUsage that wrote the most output: a session also uses a small model
// for housekeeping, which is not the one it ran on.
func mainModel(models map[string]json.RawMessage) string {
	best, most := "", int64(-1)
	for name, raw := range models {
		var u struct {
			OutputTokens int64 `json:"outputTokens"`
		}
		_ = json.Unmarshal(raw, &u)
		if u.OutputTokens > most || (u.OutputTokens == most && name < best) {
			best, most = name, u.OutputTokens
		}
	}
	return best
}

// NewSessionID is a new uuid, passed with --session-id so the session can be resumed with --resume.
func (Claude) NewSessionID() string { return newUUID() }

// HasTranscript looks for the session's transcript, <claude config dir>/projects/<project>/<uuid>.jsonl.
func (c Claude) HasTranscript(id string) bool { return c.TranscriptPath(id) != "" }

// TranscriptPath is the session's transcript, <claude config dir>/projects/<project>/<uuid>.jsonl, or "" while Claude
// Code has not written it.
func (Claude) TranscriptPath(id string) string {
	if id == "" || strings.ContainsAny(id, `/\*?[`) {
		return ""
	}
	m, _ := filepath.Glob(filepath.Join(claudeConfigDir(), "projects", "*", id+".jsonl"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

// TranscriptAdapter reads Claude Code's transcript lines.
func (Claude) TranscriptAdapter() transcript.Adapter { return transcript.NewClaude() }

// Codex runs `codex exec --json` headless with collie's MCP (streamable HTTP, bearer token from the environment). It
// never goes through Claude and has no session link: its rollout is shipped to collie as the session's transcript
// (TranscriptSource), and its usage goes with the finished event.
type Codex struct{}

// Binary is codex.
func (Codex) Binary() string { return "codex" }

// codexSandbox maps collie's permission modes to codex's sandbox: auto writes inside the workspace (with the network
// on), full has no sandbox, plan is read-only. Anything else is auto.
var codexSandbox = map[string]string{"auto": "workspace-write", "full": "danger-full-access", "plan": "read-only"}

// AgentGithubCache is where agent-github (the runner's GitHub App identity per role, see the install-runner skill)
// caches its installation tokens, relative to the home directory.
const AgentGithubCache = ".cache/agent-github"

// codexWritableRoots are the directories a workspace-write codex may write besides its worktree: the session's own
// dir, where a review writes its answer (POIMO_REVIEW_FILE), and agent-github's token cache when the runner has one.
// Without the cache a reviewer whose App token had expired could not mint a new one, so gh fell back to the person's
// login and its review counted as theirs (collie goal #202). Passed as config, which `codex exec resume` takes too.
func codexWritableRoots(l Launch) []string {
	var roots []string
	if l.SessionDir != "" {
		roots = append(roots, l.SessionDir)
	}
	if home, err := os.UserHomeDir(); err == nil {
		if cache := filepath.Join(home, AgentGithubCache); isDir(cache) {
			roots = append(roots, cache)
		}
	}
	return roots
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// codexCoordinatorIsolation keeps a coordinator session (its scratch dir is no repo: --skip-git-repo-check) away from
// the person's own Codex setup and from anything but collie's MCP:
//   - --ignore-user-config skips $CODEX_HOME/config.toml (their MCP servers, profiles, hooks, model settings); sign-in
//     still comes from CODEX_HOME. collie's server is then the only MCP server (-c mcp_servers.poimo_agent);
//   - --ignore-rules skips their execpolicy rules;
//   - --disable shell_tool removes the shell, the way to read local files. A codex that does not know it refuses to
//     start, so the session never runs with a shell. The other tools that reach past collie (the newer exec shell,
//     ChatGPT apps, plugins, hooks, browser and computer use, image tools, subagents, web search) are turned off with
//     -c: a codex too old to have one ignores the setting, and has no such tool to turn off.
var codexCoordinatorIsolation = []string{
	"--skip-git-repo-check", "--ignore-user-config", "--ignore-rules",
	"--disable", "shell_tool",
	"-c", "features.unified_exec=false",
	"-c", "features.apps=false",
	"-c", "features.plugins=false",
	"-c", "features.hooks=false",
	"-c", "features.browser_use=false",
	"-c", "features.computer_use=false",
	"-c", "features.view_image=false",
	"-c", "features.image_generation=false",
	"-c", "features.multi_agent=false",
	"-c", `web_search="disabled"`,
}

// codexUntrusted keeps a PR checkout's own Codex configuration out: the repo and the worktree are marked untrusted for
// this run only (an override, never saved), so codex loads no project layer (.codex/config.toml and what it can run:
// MCP servers, notify, hooks), and --ignore-rules skips execpolicy .rules files, which the PR could carry. The
// person's $CODEX_HOME/config.toml still applies.
func codexUntrusted(repo, worktree string) []string {
	var entries []string
	for _, p := range []string{repo, worktree} {
		if p == "" {
			continue
		}
		key, _ := json.Marshal(p)
		entries = append(entries, string(key)+` = { trust_level = "untrusted" }`)
	}
	args := []string{"--ignore-rules"}
	if len(entries) > 0 {
		args = append(args, "-c", "projects={ "+strings.Join(entries, ", ")+" }")
	}
	return args
}

// codexPoimoPreApproval approves every tool of poimo's MCP server up front. codex asks before calling a tool marked
// destructive (poimo's propose_plan, cancel_task, cancel_goal...), and with approval_policy never nobody can answer:
// codex refused the call without sending it ("MCP tool call requires approval, but approval policy is never"), so a
// coordinator never saved its plan (poimo goal G438). It is server-wide, not per tool, so tools poimo adds later are
// covered too; the session's token already limits what it may do there. approval_policy stays never for the rest.
var codexPoimoPreApproval = "mcp_servers." + MCPServerName + `.default_tools_approval_mode="approve"`

// Command builds the codex exec command line.
func (Codex) Command(l Launch) (Command, error) {
	sandbox, ok := codexSandbox[l.PermissionMode]
	if !ok {
		sandbox = codexSandbox["auto"]
	}
	coordinator := isolated(l)
	if coordinator {
		// The coordinator (and a repoless loop) only uses collie's MCP: whatever the binding says, nothing can be written and nothing asks.
		sandbox = "read-only"
	}
	var network []string
	if sandbox == "workspace-write" {
		// workspace-write cuts the network by default, and with approval_policy never nothing can ask for it: tests that
		// listen on localhost and gh (a review's comment on the PR) fail. Writes stay inside the worktree.
		network = []string{"-c", "sandbox_workspace_write.network_access=true"}
		if roots := codexWritableRoots(l); len(roots) > 0 {
			list, _ := json.Marshal(roots)
			network = append(network, "-c", "sandbox_workspace_write.writable_roots="+string(list))
		}
	}
	// A review answers with the review itself (ReviewFile), in the shape collie takes: codex enforces it. Any agent is
	// also told where to write it (POIMO_REVIEW_FILE, set by the manager).
	var review []string
	if l.Purpose == "reviewer" {
		schema, err := writeReviewSchema(l.SessionDir)
		if err != nil {
			return Command{}, err
		}
		review = []string{"--output-schema", schema, "-o", filepath.Join(l.SessionDir, ReviewFile)}
	}
	url, _ := json.Marshal(l.MCPURL)
	env, _ := json.Marshal(l.TokenEnv)
	// `codex exec resume` takes neither --cd nor --sandbox: it runs in the worktree (the process's directory) and gets
	// the sandbox as config.
	head := []string{"exec", "--json", "--cd", l.Worktree, "--sandbox", sandbox}
	if coordinator {
		head = append(head, codexCoordinatorIsolation...)
	}
	if l.Resume {
		head = []string{"exec", "resume", "--json", "-c", "sandbox_mode=\"" + sandbox + "\""}
	}
	args := append(head, "-c", "approval_policy=\"never\"")
	args = append(args, network...)
	if l.PRCheckout {
		args = append(args, codexUntrusted(l.Repo, l.Worktree)...)
	}
	args = append(args, review...)
	args = append(args,
		"-c", "mcp_servers."+MCPServerName+".url="+string(url),
		"-c", "mcp_servers."+MCPServerName+".bearer_token_env_var="+string(env),
		"-c", codexPoimoPreApproval,
	)
	if l.Resume {
		args = append(args, l.AgentSession)
	}
	return Command{Binary: "codex", Args: append(args, l.Prompt)}, nil
}

// codexEvent is the part of a `codex exec --json` event that carries usage: every turn.completed has the turn's
// tokens.
type codexEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
	Message  string `json:"message"`
	Error    *struct {
		Message string `json:"message"`
	} `json:"error"`
	Usage *struct {
		InputTokens       int64 `json:"input_tokens"`
		CachedInputTokens int64 `json:"cached_input_tokens"`
		OutputTokens      int64 `json:"output_tokens"`
	} `json:"usage"`
}

// Observe adds up the usage of every completed turn and notes the thread id (thread.started), which resumes the
// session. Codex has no session link.
func (Codex) Observe(line string, o *Observed) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") {
		return
	}
	var e codexEvent
	if json.Unmarshal([]byte(line), &e) != nil {
		return
	}
	if e.Type == "thread.started" && e.ThreadID != "" && o.Thread == "" {
		o.Thread = e.ThreadID
		return
	}
	if e.Type == "error" || e.Type == "turn.failed" {
		msg := e.Message
		if e.Error != nil {
			msg = e.Error.Message
		}
		if codexAuthMessage(msg) && o.AuthFailure == "" {
			o.AuthFailure = msg
		}
		if codexLimitMessage(msg) && o.UsageLimit == "" {
			o.UsageLimit = msg
		}
		return
	}
	if e.Type != "turn.completed" || e.Usage == nil {
		return
	}
	if o.Usage == nil {
		o.Usage = &machine.Usage{}
	}
	// codex counts cached input inside input_tokens; collie wants them apart.
	o.Usage.InputTokens += e.Usage.InputTokens - e.Usage.CachedInputTokens
	o.Usage.CacheReadInputTokens += e.Usage.CachedInputTokens
	o.Usage.OutputTokens += e.Usage.OutputTokens
}

// codexAuthMessage says whether an error message of codex is its login failing: every message codex gives when it
// cannot refresh its token (expired, reused or revoked refresh token, another account) starts the same way. The
// rollout's codex_error_info is the sure sign (AuthFailureIn); --json output carries only the message.
func codexAuthMessage(msg string) bool {
	return strings.HasPrefix(strings.TrimSpace(msg), "Your access token could not be refreshed")
}

// codexLimitMessage says whether an error message of codex is its usage limit ("You’ve hit your usage limit. …",
// with a typographic or a straight apostrophe).
func codexLimitMessage(msg string) bool {
	msg = strings.ReplaceAll(strings.TrimSpace(msg), "’", "'")
	return strings.HasPrefix(msg, "You've hit your usage limit")
}

// codexRolloutLine is the part of a rollout line that tells an error event and its kind.
type codexRolloutLine struct {
	Type    string `json:"type"`
	Payload struct {
		Type           string          `json:"type"`
		Message        string          `json:"message"`
		CodexErrorInfo json.RawMessage `json:"codex_error_info"`
	} `json:"payload"`
}

// AuthFailureIn finds, in a codex session that failed (exitCode not 0), the error event codex writes when it cannot
// log in: codex_error_info "unauthorized" (a refresh token that expired, was reused or revoked).
func (Codex) AuthFailureIn(path string, exitCode int) string {
	if exitCode == 0 {
		return ""
	}
	msg := ""
	for _, line := range readTail(path) {
		if !strings.Contains(line, "unauthorized") {
			continue
		}
		var e codexRolloutLine
		if json.Unmarshal([]byte(line), &e) != nil || e.Type != "event_msg" || e.Payload.Type != "error" {
			continue
		}
		if strings.Trim(string(e.Payload.CodexErrorInfo), `"`) == "unauthorized" {
			msg = e.Payload.Message
			if msg == "" {
				msg = "unauthorized"
			}
		}
	}
	return msg
}

// codexLimitLine is the part of a rollout line a usage limit shows in: the task_complete event whose error has
// codex_error_info "usage_limit_exceeded", and the token_count events whose rate_limits tell when each window resets.
type codexLimitLine struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Payload   struct {
		Type string `json:"type"`
		// An error event (codex's other shape for a failed turn) carries these at the top of its payload.
		Message        string          `json:"message"`
		CodexErrorInfo json.RawMessage `json:"codex_error_info"`
		Error          *struct {
			Message        string          `json:"message"`
			CodexErrorInfo json.RawMessage `json:"codex_error_info"`
		} `json:"error"`
		RateLimits *struct {
			LimitID   string            `json:"limit_id"`
			Primary   *codexLimitWindow `json:"primary"`
			Secondary *codexLimitWindow `json:"secondary"`
		} `json:"rate_limits"`
	} `json:"payload"`
}

type codexLimitWindow struct {
	UsedPercent float64 `json:"used_percent"`
	ResetsAt    int64   `json:"resets_at"`
}

// UsageLimitIn finds, in a codex session that failed (exitCode not 0), the task_complete event codex writes when it
// hits its usage limit (codex_error_info "usage_limit_exceeded", codex 0.172). The reset time is the latest resets_at
// of the full windows (used_percent 100) of the last token_count with limit_id "codex" before it: every full window
// must clear. A session started with the limit already hit has no such token_count, and the message's "try again at
// 7:54 PM" (the machine's local time) tells it instead.
func (Codex) UsageLimitIn(path string, exitCode int) *UsageLimit {
	if exitCode == 0 {
		return nil
	}
	var (
		lim    *UsageLimit
		resets time.Time
	)
	for _, line := range readTail(path) {
		if !strings.Contains(line, "rate_limits") && !strings.Contains(line, "usage_limit_exceeded") {
			continue
		}
		var e codexLimitLine
		if json.Unmarshal([]byte(line), &e) != nil || e.Type != "event_msg" {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, e.Timestamp)
		switch e.Payload.Type {
		case "token_count":
			rl := e.Payload.RateLimits
			if rl == nil || rl.LimitID != "codex" {
				continue
			}
			resets = time.Time{}
			for _, w := range []*codexLimitWindow{rl.Primary, rl.Secondary} {
				if w != nil && w.UsedPercent >= 100 && w.ResetsAt > 0 {
					if t := time.Unix(w.ResetsAt, 0); t.After(resets) {
						resets = t
					}
				}
			}
		case "task_complete", "error":
			msg, info := e.Payload.Message, e.Payload.CodexErrorInfo
			if er := e.Payload.Error; er != nil {
				msg, info = er.Message, er.CodexErrorInfo
			}
			if strings.Trim(string(info), `"`) != "usage_limit_exceeded" {
				continue
			}
			if at.IsZero() {
				at = time.Now()
			}
			if msg == "" {
				msg = "usage_limit_exceeded"
			}
			lim = &UsageLimit{Message: msg}
			switch {
			case resets.After(at): // a resets_at not after the error is stale (a line a resumed run appended)
				lim.ResetsAt = resets
			default:
				lim.ResetsAt = codexResetsAt(msg, at)
			}
			resets = time.Time{}
		}
	}
	return lim
}

var (
	codexTryAgain = regexp.MustCompile(`try again at (.+?)\.?\s*$`)
	codexOrdinal  = regexp.MustCompile(`(\d)(st|nd|rd|th)\b`)
)

// codexResetsAt reads the reset time from codex's limit message, in the machine's local time as codex writes it:
// "try again at 7:54 PM" (the next 7:54 PM after at) or, on another day, "try again at Dec 10th, 2026 9:43 AM". Zero
// when the message tells neither.
func codexResetsAt(msg string, at time.Time) time.Time {
	m := codexTryAgain.FindStringSubmatch(strings.TrimSpace(msg))
	if m == nil {
		return time.Time{}
	}
	when := strings.TrimSpace(codexOrdinal.ReplaceAllString(m[1], "$1"))
	if t, err := time.ParseInLocation("3:04 PM", when, time.Local); err == nil {
		return nextClock(at.In(time.Local), t.Hour(), t.Minute())
	}
	for _, layout := range []string{"Jan 2, 2006 3:04 PM", "Jan 2 2006 3:04 PM", "Jan 2, 3:04 PM", "Jan 2 3:04 PM"} {
		t, err := time.ParseInLocation(layout, when, time.Local)
		if err != nil {
			continue
		}
		if t.Year() == 0 {
			t = time.Date(at.In(time.Local).Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.Local)
			if t.Before(at) {
				t = t.AddDate(1, 0, 0)
			}
		}
		return t
	}
	return time.Time{}
}

// NewSessionID is empty: codex names its thread and tells it in thread.started.
func (Codex) NewSessionID() string { return "" }

// HasTranscript looks for the thread's rollout, <codex home>/sessions/YYYY/MM/DD/rollout-<time>-<thread>.jsonl.
func (c Codex) HasTranscript(id string) bool { return c.TranscriptPath(id) != "" }

// TranscriptPath is the thread's rollout, <codex home>/sessions/YYYY/MM/DD/rollout-<time>-<thread>.jsonl, or "" while
// there is none. `codex exec resume` appends to the same file.
func (Codex) TranscriptPath(id string) string {
	if id == "" || strings.ContainsAny(id, `/\*?[`) {
		return ""
	}
	dir := os.Getenv("CODEX_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".codex")
	}
	m, _ := filepath.Glob(filepath.Join(dir, "sessions", "*", "*", "*", "rollout-*-"+id+".jsonl"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

// TranscriptAdapter reads Codex's rollout lines.
func (Codex) TranscriptAdapter() transcript.Adapter { return transcript.NewCodex() }

// newUUID is a random (version 4) uuid.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// shellQuote quotes s for sh.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
