package session

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// qaMachinePrompt is what a QA session is told about this machine, after collie's prompt (poimo-agent's own).
//
//go:embed prompts/qa_machine.txt
var qaMachinePrompt string

// qaChromePrompt is the same for a session in the person's own Chrome.
//
//go:embed prompts/qa_machine_chrome.txt
var qaChromePrompt string

// QA is what this machine's QA sessions run with.
type QA struct {
	Browser discovery.Browser
	// Accounts reads the test accounts, for each session.
	Accounts func() ([]config.QAAccount, error)
	// Program is this poimo-agent: it runs the session's MCP servers (QAMCPCommand).
	Program string
	// Server is the server this machine is paired with: a screenshot goes only there.
	Server string
	// OwnChrome says whether this machine's owner lets QA sessions use their own Chrome now (config.Profile.OwnChrome).
	// Nothing else can: not the binding, not the dispatch. Nil is no.
	OwnChrome func() bool
	// ChromeLock is the file a session in that Chrome locks, so one runs at a time on the machine.
	ChromeLock string
}

// QAMCPCommand is the poimo-agent command, not for people, that runs a QA session's MCP servers: `browser` and `upload`.
const QAMCPCommand = "qa-mcp"

// The names of a QA session's MCP servers besides poimo's, and its upload tool.
const (
	qaBrowserServer = "playwright"
	qaChromeServer  = "claude-in-chrome" // Claude Code's own, with --chrome
	qaUploadServer  = "poimo_screenshots"
	qaUploadTool    = "upload_screenshot"
)

// qaServers are those servers as a person reads them: the session cannot do its job without any of them.
var qaServers = map[string]string{qaBrowserServer: "browser", qaChromeServer: "connection to Chrome", qaUploadServer: "upload tool"}

// qaDeniedTools run code in a page. A script can hand over the password in a shape nothing redacts.
var qaDeniedTools = []string{"browser_evaluate", "browser_run_code_unsafe"}

// qaDeniedChromeTools are the tools of Claude in Chrome a session does not get: the one that runs code in a page, the
// ones that could move it to a Chrome on another computer, and the ones that take files in or out.
var qaDeniedChromeTools = []string{"javascript_tool", "select_browser", "switch_browser", "file_upload", "upload_image", "gif_creator"}

// secretsFile, in the session dir and never in the folder the agent works in, has the test account for Playwright.
const secretsFile = "qa-secrets.env"

// QALaunch is a QA session's own part of a Launch.
type QALaunch struct {
	// Chrome is a session in the person's own Chrome: it has no Node, MCPServer, Executable nor Secrets.
	Chrome     bool
	Program    string // poimo-agent
	Node       string
	MCPServer  string // Playwright MCP's entry point
	Executable string // the browser
	// Shots is the only folder the browser writes to and the upload tool reads from: the session's working directory,
	// where Playwright also puts a file the agent named itself.
	Shots string
	// Secrets is the file with the test account, "" when this machine has none for the project.
	Secrets string
	AppURL  string
	Origin  string // the paired server's: the only place a screenshot is sent to
	// Alias is the origin of the session's MCP address. collie can serve one instance on two domains and writes its
	// links with that one: an upload link that names it is sent to Origin.
	Alias string
}

// addServers adds the session's own MCP servers. Their arguments, which anyone on the machine can read, are paths and
// origins only.
func (q QALaunch) addServers(servers map[string]any) {
	upload := []string{QAMCPCommand, "upload", "--dir", q.Shots, "--origin", q.Origin}
	if q.Alias != "" && q.Alias != q.Origin {
		upload = append(upload, "--alias", q.Alias)
	}
	servers[qaUploadServer] = map[string]any{"type": "stdio", "command": q.Program, "args": upload}
	if q.Chrome {
		return // Claude Code brings the browser's
	}
	browser := []string{QAMCPCommand, "browser", "--node", q.Node, "--server", q.MCPServer, "--executable", q.Executable, "--dir", q.Shots}
	if q.Secrets != "" {
		browser = append(browser, "--secrets", q.Secrets)
	}
	servers[qaBrowserServer] = map[string]any{"type": "stdio", "command": q.Program, "args": browser}
}

// browserTools is the MCP server with the session's browser, and its tools the session does not get.
func (q QALaunch) browserTools() (server string, denied []string) {
	if q.Chrome {
		return qaChromeServer, qaDeniedChromeTools
	}
	return qaBrowserServer, qaDeniedTools
}

// chromeFlag is always one of the two: Claude Code can connect to the person's Chrome by itself when they made that its
// default.
func (q QALaunch) chromeFlag() string {
	if q.Chrome {
		return "--chrome"
	}
	return "--no-chrome"
}

// note is what the session's prompt says about this machine.
func (q QALaunch) note() string {
	if q.Chrome {
		app := q.AppURL
		if app == "" {
			app = "not set here"
		}
		return strings.NewReplacer("{browser}", qaChromeServer, "{upload}", qaUploadTool, "{app_url}", app).Replace(qaChromePrompt)
	}
	app, signIn := q.AppURL, "- To sign in, type the literal words QA_USERNAME and QA_PASSWORD as the whole value of their fields (browser_type or browser_fill_form): "+
		"the browser puts the test account in their place. You never see the values: do not look for them, and type them only in the sign-in form of the app you test."
	if q.Secrets == "" {
		app = "not set here"
		signIn = "- This machine has no test account for this project. If the check needs one to sign in, call pass_task and say so."
	}
	return strings.NewReplacer("{browser}", qaBrowserServer, "{upload}", qaUploadTool, "{app_url}", app, "{sign_in}", signIn).Replace(qaMachinePrompt)
}

// claudeQA is the command of a QA session: headless and cut off from the person's own Claude Code setup like the
// coordinator (claudeCoordinator), whatever the binding's permission mode, with the browser and the upload tool besides
// poimo's MCP. poimo's server is allowed whole: it decides which of its tools a QA session may call. Read is there for
// what Claude Code and the browser save because it is too long to show, and only there. Every
// QA session is launched here, in the person's Chrome only when l.QA.Chrome (chromeFlag).
func claudeQA(l Launch, mcpPath, settingsPath string, env []string) Command {
	var args []string
	if l.AgentSession != "" {
		args = append(args, "--session-id", l.AgentSession)
	}
	browser, deniedTools := l.QA.browserTools()
	allowed := []string{"mcp__" + MCPServerName, "mcp__" + browser, "mcp__" + qaUploadServer, "Read(/" + filepath.ToSlash(l.QA.Shots) + "/**)"}
	if rule := claudeToolResultsRule(l.AgentSession); rule != "" {
		allowed = append(allowed, rule)
	}
	denied := slices.Clone(claudeCoordinatorDenied)
	for _, tool := range deniedTools {
		denied = append(denied, "mcp__"+browser+"__"+tool)
	}
	args = append(args, "-p", "--output-format", "stream-json", "--verbose", l.QA.chromeFlag(),
		"--setting-sources", "", "--settings", settingsPath, "--tools", "Read", "--permission-mode", "dontAsk",
		"--mcp-config", mcpPath, "--strict-mcp-config",
		"--allowedTools", strings.Join(allowed, ","),
		"--disallowedTools", strings.Join(denied, ","),
		"--", l.Prompt,
	)
	if l.QA.AppURL != "" {
		env = append(env, "QA_APP_URL="+l.QA.AppURL)
	}
	if l.QA.Chrome {
		env = append(env, "TMPDIR="+l.QA.Shots) // Chrome's screenshots go to a folder in it (chromeShots)
	}
	// The browser is outside the agent's process group.
	return Command{Binary: "claude", Env: env, Args: args, Environ: withoutQAVars, StopTree: true}
}

// withoutQAVars is base without a test account somebody put in the environment, which the agent would see, and without
// what would change the browser.
func withoutQAVars(base []string) []string { return withoutAccount(discovery.BrowserEnv(base)) }

func withoutAccount(base []string) []string {
	return slices.DeleteFunc(slices.Clone(base), func(kv string) bool { return strings.HasPrefix(kv, "QA_") })
}

// inheritedEnv is the environment of what runs for a session before its agent: a QA session's never has a test account
// somebody put in poimo-agent's, since what a setup command prints is logged and can reach poimo.
func inheritedEnv(s dispatch.Session) []string {
	if s.Dispatch.Purpose == bindings.QAPurpose {
		return withoutAccount(os.Environ())
	}
	return os.Environ()
}

// canRunQA says why this machine cannot run a QA session on the agent, whose CLI is at binary.
func (m *Manager) canRunQA(agent, binary string) error {
	switch {
	case agent != "claude":
		return fmt.Errorf("poimo-agent runs QA with a browser only with Claude Code, not with %s", agent)
	case m.QA == nil || m.QA.Program == "":
		return errors.New("this poimo-agent cannot run QA with a browser")
	case !slices.Contains(claudeModes(binary), "dontAsk"):
		return errors.New("this machine's Claude Code is too old for QA with a browser: update it")
	}
	return nil
}

// holdChrome decides whether a QA session about to start runs in the person's own Chrome and, if so, holds it for that
// session alone. release is nil when it does not.
func (q *QA) holdChrome() (release func(), err error) {
	if q.OwnChrome == nil || !q.OwnChrome() {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(q.ChromeLock), 0o700); err != nil {
		return nil, fmt.Errorf("the person's Chrome cannot be held for a session: %w", err)
	}
	f, err := os.OpenFile(q.ChromeLock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("the person's Chrome cannot be held for a session: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("another QA session is using the person's Chrome: one runs at a time")
	}
	return func() { f.Close() }, nil
}

// prepareQA finds the browser and the test account of a QA session, and writes the account where only the browser's MCP
// server reads it. From here on both values are redacted from all the session sends or logs.
//
// A session in the person's Chrome gets no account: it uses the app as that Chrome is signed in to it.
func (m *Manager) prepareQA(ctx context.Context, s dispatch.Session, dir, work string) (*QALaunch, error) {
	m.mu.Lock()
	_, chrome := m.qaChrome[s.ID]
	m.mu.Unlock()
	q := &QALaunch{Program: m.QA.Program, Chrome: chrome, Shots: work, Origin: originOf(m.QA.Server), Alias: originOf(mcpURL(s))}
	if !chrome {
		b := m.QA.Browser
		if !b.Installed() {
			return nil, errors.New("the QA browser does not work: " + discovery.BrowserReasonText(discovery.BrowserNotInstalled))
		}
		fctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		node, bad := b.FindNode(fctx)
		if bad != nil {
			return nil, errors.New("the QA browser does not work: " + discovery.BrowserReasonText(bad.Reason))
		}
		q.Node, q.MCPServer, q.Executable = node, b.MCPServer(), b.Executable()
	}
	accounts, err := m.QA.Accounts()
	if err != nil {
		return nil, errors.New("the test accounts of this machine cannot be read") // the error names a local path
	}
	codebase := s.Dispatch.Codebase
	if codebase == "" {
		codebase = s.Binding.Codebase
	}
	acct, ok := config.QAAccountFor(accounts, s.Dispatch.Project, codebase)
	if !ok {
		return q, nil
	}
	m.mu.Lock()
	if m.qaSecrets == nil {
		m.qaSecrets = map[int64][]string{}
	}
	m.qaSecrets[s.ID] = []string{acct.Username, acct.Password}
	m.mu.Unlock()
	if chrome {
		q.AppURL = acct.AppURL
		return q, nil
	}
	if err := acct.Validate(); err != nil {
		return nil, fmt.Errorf("the test account on this machine is not valid: %w", err)
	}
	env := ""
	for _, kv := range [][2]string{{"QA_USERNAME", acct.Username}, {"QA_PASSWORD", acct.Password}} {
		quoted, ok := dotenvValue(kv[1])
		if !ok {
			return nil, fmt.Errorf("the test account on this machine cannot be given to the browser: %s mixes quotes, # and \\ in a way its file has no form for", kv[0])
		}
		env += kv[0] + "=" + quoted + "\n"
	}
	q.Secrets, q.AppURL = filepath.Join(dir, secretsFile), acct.AppURL
	if err := os.WriteFile(q.Secrets, []byte(env), 0o600); err != nil {
		return nil, errors.New("the test account could not be written for the browser")
	}
	return q, nil
}

// dotenvValue writes a one-line value so dotenv, which reads Playwright's secrets file, gives back exactly it. dotenv
// has no escapes, so it is quoted with a quote it does not have; ok is false when no form fits.
func dotenvValue(v string) (quoted string, ok bool) {
	for _, q := range []string{"'", "`", `"`} {
		if strings.Contains(v, q) || strings.HasSuffix(v, `\`) || (q == `"` && strings.Contains(v, `\`)) {
			continue
		}
		return q + v + q, true
	}
	if v == strings.TrimSpace(v) && !strings.Contains(v, "#") && !strings.ContainsAny(v[:1], "'`\"") {
		return v, true
	}
	return "", false
}

// originOf is the scheme and host of an address, without the scheme's own port, or "".
func originOf(address string) string {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return ""
	}
	host := strings.ToLower(u.Host)
	if (u.Scheme == "https" && u.Port() == "443") || (u.Scheme == "http" && u.Port() == "80") {
		host = host[:strings.LastIndexByte(host, ':')]
	}
	return u.Scheme + "://" + host
}

// secretsOf are the exact values redacted from what a session sends: its token, the machine's and its test account.
func (m *Manager) secretsOf(s dispatch.Session) (secrets, account []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{s.Accepted.SessionToken}, m.Secrets...), slices.Clone(m.qaSecrets[s.ID])
}

// redactQA is the reason and failure of a QA session as they go to collie and to the log; any other session's unchanged.
func (m *Manager) redactQA(s dispatch.Session, reason string, failure *machine.Failure) string {
	if s.Dispatch.Purpose != bindings.QAPurpose {
		return reason
	}
	r := m.redactor(s)
	if failure != nil {
		failure.Message = r.String(failure.Message)
	}
	return r.String(reason)
}

// qaInterrupted is why a QA session ended with poimo-agent: it is not resumed, and collie offers the check again.
const qaInterrupted = "poimo-agent was stopped or restarted on this machine during the check; QA sessions are not resumed"
