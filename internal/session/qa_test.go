package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// qaCLI is a claude that keeps what its QA session was given, by session: its arguments, environment and MCP config. FAKE_STAY leaves a process in a session of its own, as Playwright's browser is, and waits.
const qaCLI = `#!/bin/sh
out="$FAKE_OUT/$POIMO_SESSION_ID"; mkdir -p "$out"
printf '%s\n' "$@" > "$out/args"; env > "$out/env"; pwd > "$out/pwd"
cp ../mcp.json "$out/mcp.json"
ls -A .. > "$out/session-dir"
if [ -n "$FAKE_LINE" ]; then echo "$FAKE_LINE"; fi
if [ -n "$FAKE_STAY" ]; then
  if command -v setsid >/dev/null 2>&1; then setsid sleep 291 >/dev/null 2>&1 & else perl -e 'setpgrp(0,0);exec(@ARGV)' sleep 291 >/dev/null 2>&1 & fi
  echo $! > "$out/browser"
  sleep 292
fi
exit ${FAKE_EXIT:-0}
`

const qaUser, qaPassword = "ana@example.com", "p#'1"

// qaEnv is a manager with a stand-in browser and claude, and an account for shop's web and one for all of shop.
func qaEnv(t *testing.T) (m *Manager, api *fakeAPI, out string, logs *syncBuffer) {
	t.Helper()
	m, api, repo, out := env(t)
	base := filepath.Dir(repo)
	browser := discovery.Browser{Dir: filepath.Join(base, "browser")}
	for path, text := range map[string]string{
		filepath.Join(base, "bin", "claude"): qaCLI,
		filepath.Join(base, "bin", "node"):   "#!/bin/sh\necho v24.0.0\n",
		browser.MCPServer():                  "",
		filepath.Join(browser.Root(), "node_modules", "playwright-core", "package.json"):                       "{}",
		filepath.Join(browser.Root(), "browsers", "chromium_headless_shell-1", "any", "chrome-headless-shell"): "",
	} {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	modes := claudeModes
	claudeModes = func(string) []string { return []string{"auto", "dontAsk"} }
	t.Cleanup(func() { claudeModes = modes })
	logs = &syncBuffer{}
	m.Log = log.New(logs, "", 0)
	m.QA = &QA{Browser: browser, Program: "/opt/poimo-agent", Server: "https://collies.test", Profile: config.Profile{Name: "default", Dir: filepath.Join(base, "profile")}, Accounts: func() ([]config.QAAccount, error) {
		return []config.QAAccount{
			{Project: "shop", AppURL: "https://shop.example.com", Username: "all@example.com", Password: "whole-project"},
			{Project: "shop", Codebase: "web", AppURL: "https://web.example.com", Username: qaUser, Password: qaPassword},
		}, nil
	}}
	return m, api, out, logs
}

// qaSession is a check of codebase on a binding of bound ("" for the whole project).
func qaSession(id int64, project, codebase, bound string) dispatch.Session {
	return dispatch.Session{ID: id, Agent: "claude",
		Dispatch: machine.Dispatch{DispatchID: id, SessionID: id, RunnerID: 4, Kind: "verify", Purpose: "qa-browser", Reference: "5", Project: project, Codebase: codebase},
		Binding: bindings.Binding{Binding: machine.Binding{RunnerID: 4, Project: project, Codebase: bound, Purpose: "qa-browser", PermissionMode: "full",
			MaxConcurrency: 3, Agents: map[string]string{"qa-browser": "claude"}}},
		Accepted: machine.Accepted{SessionID: id, SessionToken: "cms_secret", MCPURL: "https://poimo.test/p/shop/mcp", ExpiresAt: time.Now().Add(time.Hour)}}
}

func TestAQASessionGetsTheBrowserAndNothingElse(t *testing.T) {
	m, api, out, logs := qaEnv(t)
	for _, name := range []string{"QA_USERNAME", "QA_PASSWORD", "QA_APP_URL", "PLAYWRIGHT_MCP_CDP_ENDPOINT"} {
		t.Setenv(name, "inherited")
	}
	run(t, m, qaSession(1, "shop", "web", "web"))
	dir, got := filepath.Join(m.Dir, "1"), filepath.Join(out, "1")
	work := ScratchPath(dir)
	if pwd := read(t, filepath.Join(got, "pwd")); pwd != work {
		t.Errorf("it ran in %s, want %s", pwd, work)
	}
	args := strings.Split(read(t, filepath.Join(got, "args")), "\n")
	for _, flag := range []string{"-p", "--no-chrome", "--strict-mcp-config"} {
		if !slices.Contains(args, flag) {
			t.Errorf("no %s in %q", flag, args)
		}
	}
	sid := argAfter(args, "--session-id")
	for flag, want := range map[string]string{
		"--permission-mode": "dontAsk", "--setting-sources": "", "--tools": "Read",
		"--allowedTools": "mcp__poimo_agent,mcp__playwright,mcp__poimo_screenshots,Read(/" + work + "/**)," + claudeToolResultsRule(sid),
	} {
		if v := argAfter(args, flag); v != want {
			t.Errorf("%s %q, want %q", flag, v, want)
		}
	}
	for _, denied := range []string{"Bash", "Write", "Edit", "mcp__playwright__browser_evaluate", "mcp__playwright__browser_run_code_unsafe"} {
		if !slices.Contains(strings.Split(argAfter(args, "--disallowedTools"), ","), denied) {
			t.Errorf("%s is not denied", denied)
		}
	}
	joined := strings.Join(args, "\n")
	for _, want := range []string{"You are poimo's QA agent", "QA_USERNAME and QA_PASSWORD as the whole value", "https://web.example.com", "pass_task", "verify #5"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}

	b := m.QA.Browser
	var mcp struct {
		Servers map[string]struct {
			Command string
			Args    []string
		} `json:"mcpServers"`
	}
	config := read(t, filepath.Join(got, "mcp.json"))
	_ = json.Unmarshal([]byte(config), &mcp)
	if len(mcp.Servers) != 3 || mcp.Servers["playwright"].Command != "/opt/poimo-agent" {
		t.Errorf("MCP servers: %s", config)
	}
	if want := []string{"qa-mcp", "browser", "--node", mcp.Servers["playwright"].Args[3], "--server", b.MCPServer(), "--executable", b.Executable(), "--dir", work, "--files", filepath.Join(dir, "browser-files"),
		"--account-dir", filepath.Join(filepath.Dir(m.Dir), "profile"), "--account-profile", "default", "--project", "shop", "--codebase", "web"}; !slices.Equal(mcp.Servers["playwright"].Args, want) {
		t.Errorf("playwright %q\nwant %q", mcp.Servers["playwright"].Args, want)
	}
	if want := []string{"qa-mcp", "upload", "--dir", work, "--origin", "https://collies.test", "--alias", "https://poimo.test"}; !slices.Equal(mcp.Servers["poimo_screenshots"].Args, want) {
		t.Errorf("upload %q\nwant %q", mcp.Servers["poimo_screenshots"].Args, want)
	}

	if left := read(t, filepath.Join(got, "session-dir")); strings.Contains(left, "secrets") {
		t.Errorf("the session dir has %q", left)
	}
	environ := read(t, filepath.Join(got, "env"))
	if strings.Contains(environ, "=inherited") || !strings.Contains(environ, "QA_APP_URL=https://web.example.com") {
		t.Errorf("environment:\n%s", environ)
	}
	for what, text := range map[string]string{"arguments": joined, "MCP config": config, "environment": environ, "log": logs.String()} {
		if strings.Contains(text, qaPassword) || strings.Contains(text, qaUser) {
			t.Errorf("the %s has the account", what)
		}
	}
	if _, finished := api.snapshot(); len(finished) != 1 || finished[0] != 0 {
		t.Errorf("finished %v", finished)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("the session dir was left")
	}
}

// The accounts a task names win over the machine's; without them, each session signs in as before.
func TestTheAccountsATaskNamesWinOverTheMachines(t *testing.T) {
	// Word for word in poimo's Runner::QA_PROMPT too, in the same place.
	if want := "compare with verify_expected. If claim_task returns test_accounts, sign in with those accounts as runner_rules say, " +
		"not with the test account from this machine. Take the screenshots"; !strings.Contains(qaPrompt, want) {
		t.Errorf("the QA prompt lacks %q", want)
	}
	const named, none = "- If claim_task returns test_accounts, ", "- If claim_task returns no test_accounts: "
	const machine, without = "type the literal words QA_USERNAME and QA_PASSWORD", "this machine has no test account for this project. If the check needs one to sign in, call pass_task and say so."
	own := []string{"sign in with those accounts as runner_rules say", "Do not use QA_USERNAME or QA_PASSWORD", "do not pass the task because this machine has no test account"}
	for _, c := range []struct {
		name      string
		launch    QALaunch
		withNamed []string
		withNone  string
		neverSaid string
	}{
		{"with a machine account", QALaunch{AppURL: "https://web.example.com", Account: &QAProfileAccount{}}, own, machine, without},
		{"without one", QALaunch{}, own, without, machine},
		{"in the owner's Chrome", QALaunch{Chrome: true}, []string{"do not sign in with them here", "call pass_task and say that the task names test accounts"},
			"use the app as Chrome is already signed in to it", machine},
	} {
		t.Run(c.name, func(t *testing.T) {
			note := c.launch.note()
			line := func(prefix string) string {
				for _, l := range strings.Split(note, "\n") {
					if strings.HasPrefix(l, prefix) {
						return l
					}
				}
				t.Fatalf("no line starts with %q in:\n%s", prefix, note)
				return ""
			}
			for _, want := range c.withNamed {
				if l := line(named); !strings.Contains(l, want) {
					t.Errorf("%q lacks %q", l, want)
				}
			}
			if l := line(none); !strings.Contains(l, c.withNone) {
				t.Errorf("%q lacks %q", l, c.withNone)
			}
			if strings.Contains(note, c.neverSaid) {
				t.Errorf("it says %q", c.neverSaid)
			}
		})
	}
}

// Three checks of a whole-project binding at once, each in its own folder with its own account, or none.
func TestThreeQASessionsAtOnce(t *testing.T) {
	m, _, out, _ := qaEnv(t)
	m.MaxConcurrency = 3
	t.Setenv("FAKE_STAY", "1")
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); m.Wait() }()
	for _, s := range []dispatch.Session{qaSession(1, "shop", "web", ""), qaSession(2, "shop", "api", ""), qaSession(3, "blog", "web", "")} {
		if err := m.Start(ctx, s, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Start(ctx, qaSession(4, "shop", "web", ""), nil); err == nil {
		t.Error("a fourth session started on a machine for three")
	}
	waitUntil(t, "the three sessions", func() bool {
		found, _ := filepath.Glob(filepath.Join(out, "*", "browser"))
		return len(found) == 3
	})
	for id, want := range map[string]string{"1": `"--codebase","web"`, "2": `"--codebase",""`} {
		if text := strings.Join(strings.Fields(read(t, filepath.Join(out, id, "mcp.json"))), ""); !strings.Contains(text, want) || !strings.Contains(text, `"--project","shop"`) {
			t.Errorf("session %s got %q", id, text)
		}
		if pwd := read(t, filepath.Join(out, id, "pwd")); pwd != ScratchPath(filepath.Join(m.Dir, id)) {
			t.Errorf("session %s ran in %s", id, pwd)
		}
	}
	if args := read(t, filepath.Join(out, "3", "args")); !strings.Contains(args, "no test account for this project") || strings.Contains(read(t, filepath.Join(out, "3", "mcp.json")), "--account-dir") {
		t.Error("the session with no account was not told so")
	}
}

func fakeBrowserPid(t *testing.T, out, id string) int {
	t.Helper()
	pid := 0
	waitUntil(t, "the browser of session "+id, func() bool {
		b, _ := os.ReadFile(filepath.Join(out, id, "browser"))
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return pid > 0
	})
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// A stop asked for by collie, and a shutdown of poimo-agent, leave no browser, no account and no session behind.
func TestStoppingAQASession(t *testing.T) {
	for _, how := range []string{"stop", "shutdown"} {
		t.Run(how, func(t *testing.T) {
			m, api, out, _ := qaEnv(t)
			t.Setenv("FAKE_STAY", "1")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := m.Start(ctx, qaSession(1, "shop", "web", "web"), nil); err != nil {
				t.Fatal(err)
			}
			browser := fakeBrowserPid(t, out, "1")
			want := "stopped by poimo: its task was cancelled"
			if how == "stop" {
				m.Stop(1, "its task was cancelled")
			} else {
				want = qaInterrupted
				if ids := m.NonResumable(); !slices.Equal(ids, []int64{1}) {
					t.Errorf("NonResumable = %v: an update would restart over it", ids)
				}
				cancel()
			}
			m.Wait()
			waitUntil(t, "the browser to end", func() bool { return gone(browser) })
			if len(api.suspended) != 0 || len(api.reasons) != 1 || api.reasons[0] != want {
				t.Errorf("suspended %v, reasons %q, want %q", api.suspended, api.reasons, want)
			}
			if _, err := os.Stat(filepath.Join(m.Dir, "1")); !os.IsNotExist(err) {
				t.Error("the session dir, with the account, was left")
			}
		})
	}
}

// What a crash left: the browser is stopped, the account removed, and collie told why the check did not go on.
func TestAQASessionLeftByACrashIsNotResumed(t *testing.T) {
	m, api, _, _ := qaEnv(t)
	dir := filepath.Join(m.Dir, "1")
	_ = os.MkdirAll(ScratchPath(dir), 0o700)
	_ = os.MkdirAll(filepath.Join(dir, browserFiles), 0o700)
	s := qaSession(1, "shop", "web", "web")
	_ = updateMeta(dir, func(r *worktreeMeta) {
		r.SessionID, r.Dispatch, r.Agent, r.AgentSession = 1, &s.Dispatch, "claude", "u-1"
	})
	browser := started(t, ScratchPath(dir), "exec sleep 60")
	waitUntil(t, "the browser to show up", func() bool { return len(processesIn(context.Background(), ScratchPath(dir))) > 0 })
	_, ad, _ := restart(t, m, api)
	if len(ad.adopted) != 0 || len(api.resumeFailed) != 1 || api.resumeFailed[0] != "could not resume: "+qaInterrupted {
		t.Errorf("adopted %v, resume_failed %q", ad.adopted, api.resumeFailed)
	}
	if !exited(browser, 5*time.Second) {
		t.Error("the browser still runs")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("the session dir was left")
	}
}

func TestQARunsOnlyWithClaudeCode(t *testing.T) {
	m, _, _, _ := qaEnv(t)
	if err := m.CanRun("claude", "qa-browser", "auto"); err != nil {
		t.Errorf("claude: %v", err)
	}
	for _, purpose := range []string{"code", "coordinator"} {
		if err := m.CanRun("codex", purpose, "auto"); err != nil {
			t.Errorf("codex, %s: %v", purpose, err)
		}
	}
	if err := m.CanRun("codex", "qa-browser", "auto"); err == nil || !strings.Contains(err.Error(), "only with Claude Code") {
		t.Errorf("codex: %v", err)
	}
	claudeModes = func(string) []string { return []string{"acceptEdits"} }
	if err := m.CanRun("claude", "qa-browser", "auto"); err == nil || !strings.Contains(err.Error(), "too old") {
		t.Errorf("an old claude: %v", err)
	}
	m.QA = nil
	if err := m.CanRun("claude", "qa-browser", "auto"); err == nil {
		t.Error("no browser: accepted")
	}
}

// A session that cannot have its browser or its account ends with why, which never quotes the account.
func TestAQASessionThatCannotStartSaysWhy(t *testing.T) {
	account := func(password string) func() ([]config.QAAccount, error) {
		return func() ([]config.QAAccount, error) {
			return []config.QAAccount{{Project: "shop", AppURL: "https://x.example.com", Username: "ana", Password: password}}, nil
		}
	}
	for name, c := range map[string]struct {
		change func(m *Manager)
		want   string
	}{
		"browser removed": {func(m *Manager) { m.QA.Browser.Dir += "-gone" }, "the QA browser does not work: not installed"},
		"accounts broken": {func(m *Manager) {
			m.QA.Accounts = func() ([]config.QAAccount, error) { return nil, errors.New("/home/ana/qa.json") }
		}, "the test accounts of this machine cannot be read"},
		"edited by hand": {func(m *Manager) { m.QA.Accounts = account("two\nlines") }, "must be one line each"},
		"playwright fails": {func(*Manager) {
			t.Setenv("FAKE_LINE", `{"type":"system","subtype":"init","mcp_servers":[{"name":"poimo_agent","status":"connected"},{"name":"playwright","status":"failed"}]}`)
			t.Setenv("FAKE_STAY", "1")
		}, "the QA session's browser did not start: failed"},
	} {
		t.Run(name, func(t *testing.T) {
			m, api, _, logs := qaEnv(t)
			c.change(m)
			run(t, m, qaSession(1, "shop", "api", ""))
			m.Wait()
			if len(api.reasons) != 1 || !strings.Contains(api.reasons[0], c.want) || api.finished[0] == 0 {
				t.Errorf("reasons %q, codes %v, want %q", api.reasons, api.finished, c.want)
			}
			for _, private := range []string{"two\nlines", "a'b", "/home/ana"} {
				if strings.Contains(fmt.Sprint(api.reasons)+logs.String(), private) {
					t.Errorf("%q was told", private)
				}
			}
		})
	}
}

// The reason a QA session ends with is redacted; so is its account in what the agent prints.
func TestAQASessionsReasonIsRedacted(t *testing.T) {
	m, api, _, logs := qaEnv(t)
	t.Setenv("FAKE_STAY", "1")
	if err := m.Start(context.Background(), qaSession(1, "shop", "web", "web"), nil); err != nil {
		t.Fatal(err)
	}
	fakeBrowserPid(t, os.Getenv("FAKE_OUT"), "1")
	m.Stop(1, "it said "+qaPassword)
	m.Wait()
	if len(api.reasons) != 1 || api.reasons[0] != "stopped by poimo: it said [REDACTED]" {
		t.Errorf("reasons %q; log:\n%s", api.reasons, logs.String())
	}
}

// A setup command runs before the agent and what it prints is logged and told to poimo: it never sees an account somebody
// put in poimo-agent's environment.
func TestAQASetupDoesNotSeeAnInheritedAccount(t *testing.T) {
	m, api, _, logs := qaEnv(t)
	t.Setenv("QA_USERNAME", "inherited-user")
	t.Setenv("QA_PASSWORD", "inherited-pass")
	m.Setup = map[string]string{"qa-browser": `echo "setup saw [$QA_USERNAME$QA_PASSWORD] for $POIMO_PURPOSE"; exit 3`}
	run(t, m, qaSession(1, "shop", "web", "web"))
	if len(api.reasons) != 1 || !strings.Contains(api.reasons[0], "setup saw [] for qa-browser") {
		t.Errorf("reasons %q", api.reasons)
	}
	if strings.Contains(fmt.Sprint(api.reasons)+logs.String(), "inherited-") {
		t.Errorf("the account was told: %q\n%s", api.reasons, logs.String())
	}
}

func TestOriginOf(t *testing.T) {
	for in, want := range map[string]string{
		"https://Poimo.ai/p/x/mcp": "https://poimo.ai", "https://poimo.ai:443": "https://poimo.ai", "http://localhost:3000/mcp": "http://localhost:3000",
		"https://poimo.ai:8443/": "https://poimo.ai:8443", "ftp://poimo.ai": "", "poimo.ai": "", "": "",
	} {
		if got := originOf(in); got != want {
			t.Errorf("originOf(%q) = %q, want %q", in, got, want)
		}
	}
}

var pngBytes = []byte("\x89PNG\r\n\x1a\n0000")

func TestTheUploadToolSendsOnlyThisSessionsImagesToPoimo(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	dir := filepath.Join(base, "work")
	_ = os.MkdirAll(filepath.Join(dir, "sub"), 0o700)
	for path, b := range map[string][]byte{
		"work/shot.png": pngBytes, "work/sub/deep.png": pngBytes, "work/text.png": []byte("QA_PASSWORD=x"), "secret.png": pngBytes,
		"work/big.png": append(slices.Clone(pngBytes), make([]byte, maxScreenshot)...),
	} {
		if err := os.WriteFile(filepath.Join(base, path), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"out.png": filepath.Join(base, "secret.png"), "in.png": "shot.png"} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var got []string
	handler := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			f, h, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			b, _ := io.ReadAll(f)
			got = append(got, fmt.Sprintf("%s %s %s %d", name, r.URL.Path, h.Filename, len(b)))
			switch r.URL.Path {
			case "/uploads/used":
				w.WriteHeader(http.StatusGone)
				fmt.Fprint(w, "already used")
			case "/uploads/moved":
				http.Redirect(w, r, os.Getenv("OTHER")+"/uploads/x", http.StatusTemporaryRedirect)
			default:
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{"attachment_id":7}`)
			}
		}
	}
	poimo, other := httptest.NewServer(handler("poimo")), httptest.NewServer(handler("other"))
	defer poimo.Close()
	defer other.Close()
	// Another domain of the same server: links may name it, and nothing is ever sent to it.
	alias := httptest.NewServer(handler("alias"))
	defer alias.Close()
	t.Setenv("OTHER", other.URL)
	q := QAUploadServer{Dir: dir, Origin: originOf(poimo.URL), Alias: originOf(alias.URL)}
	good := poimo.URL + "/uploads/Hk3_-"
	host := strings.TrimPrefix(poimo.URL, "http://")
	for _, c := range []struct{ name, to, want string }{
		{"shot.png", good, `{"attachment_id":7}`},
		{"./shot.png", good, `{"attachment_id":7}`},
		{filepath.Join(dir, "shot.png"), good, `{"attachment_id":7}`},
		{"shot.png", alias.URL + "/uploads/named-by-alias", `{"attachment_id":7}`},
		{"../secret.png", good, "only a screenshot"},
		{filepath.Join(base, "secret.png"), good, "only a screenshot"},
		{"sub/deep.png", good, "only a screenshot"},
		{"out.png", good, "only a screenshot"},
		{"in.png", good, "only a screenshot"},
		{"sub", good, "only a screenshot"},
		{"", good, "only a screenshot"},
		{"..", good, "only a screenshot"},
		{"none.png", good, "no screenshot named none.png"},
		{"text.png", good, "not an image"},
		{"big.png", good, "larger than 5 MB"},
		{"shot.png", other.URL + "/uploads/x", "nothing was sent"},
		{"shot.png", "http://" + host + "@" + strings.TrimPrefix(other.URL, "http://") + "/uploads/x", "nothing was sent"},
		{"shot.png", "http://user:x@" + host + "/uploads/x", "nothing was sent"},
		{"shot.png", "https://" + host + "/uploads/x", "nothing was sent"},
		{"shot.png", poimo.URL + "/machine/v1/heartbeat", "nothing was sent"},
		{"shot.png", poimo.URL + "/uploads/../login", "nothing was sent"},
		{"shot.png", good + "?to=x", "nothing was sent"},
		{"shot.png", "", "nothing was sent"},
		{"shot.png", poimo.URL + "/uploads/used", "HTTP 410): already used"},
		{"shot.png", poimo.URL + "/uploads/moved", "HTTP 307"},
	} {
		text, err := q.upload(context.Background(), c.name, c.to)
		if err != nil {
			text = err.Error()
		}
		if !strings.Contains(text, c.want) || (err == nil) != strings.Contains(c.want, "attachment_id") {
			t.Errorf("%q to %q: %q, %v, want %q", c.name, c.to, text, err, c.want)
		}
	}
	want := []string{"poimo /uploads/Hk3_- screenshot.png 12", "poimo /uploads/Hk3_- screenshot.png 12", "poimo /uploads/Hk3_- screenshot.png 12", "poimo /uploads/named-by-alias screenshot.png 12", "poimo /uploads/used screenshot.png 12", "poimo /uploads/moved screenshot.png 12"}
	if !slices.Equal(got, want) {
		t.Errorf("requests %q", got)
	}

	var out bytes.Buffer
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"upload_screenshot","arguments":{"filename":"../secret.png","upload_url":"` + good + `"}}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"other","arguments":{}}}
`
	if err := q.Serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("answers:\n%s", out.String())
	}
	for i, want := range []string{`"protocolVersion":"2025-06-18"`, `"name":"upload_screenshot"`, `"isError":true`, `"code":-32601`} {
		if !strings.Contains(lines[i], want) {
			t.Errorf("answer %d lacks %s: %s", i+1, want, lines[i])
		}
	}
}
