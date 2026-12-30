package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// localPage is a page with one button. It tells the server who opened it and, while a tab has it open, that it is open.
type localPage struct {
	*httptest.Server
	mu      sync.Mutex
	agent   string // the browser that opened it
	pressed bool
	alive   time.Time
}

func newLocalPage(t *testing.T) *localPage {
	p := &localPage{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch r.URL.Path {
		case "/":
			p.agent = r.UserAgent()
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<title>poimo-agent local test</title><h1>Local test page</h1><button onclick="fetch('/press').then(()=>said.textContent='Saved 1 order')">Save</button><p id="said"></p><script>setInterval(()=>fetch('/alive'),1000)</script>`)
		case "/press":
			p.pressed = true
		case "/alive":
			p.alive = time.Now()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(p.Close)
	return p
}

// G544 C4 with the real Claude Code: a session before `browser chrome on`, one while it is on and one after `off`. Only
// the middle one has Chrome, where it opens a local test page, sends a screenshot and closes its tab. It drives the
// Chrome of whoever runs it, so it needs its own variable besides the ones of TestRealQASession:
// POIMO_TEST_REAL_CHROME=1.
func TestRealQASessionInChrome(t *testing.T) {
	if os.Getenv("POIMO_TEST_REAL_CHROME") == "" || os.Getenv("POIMO_TEST_REAL_CLAUDE") == "" {
		t.Skip("set POIMO_TEST_REAL_CHROME=1 and POIMO_TEST_REAL_CLAUDE=1 to run a check in your own Chrome")
	}
	browser := realQABrowser(t)
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not installed")
	}
	keep := os.Getenv("POIMO_TEST_CHROME_OUT") // a folder for the three sessions' logs
	cleanClaudeEnv(t)
	base, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("POIMO_AGENT_CONFIG_DIR", filepath.Join(base, "config"))
	profile, err := config.Resolve("")
	if err != nil {
		t.Fatal(err)
	}
	program := qaProgram(t)
	// The person's own command, at a terminal.
	chrome := func(what string) {
		t.Helper()
		cmd := exec.Command(program, "browser", "chrome", what)
		tty, err := pty.Start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		defer tty.Close()
		_, _ = io.WriteString(tty, "yes\n")
		said, _ := io.ReadAll(tty)
		if err := cmd.Wait(); err != nil {
			t.Fatalf("browser chrome %s: %v\n%s", what, err, said)
		}
		t.Logf("browser chrome %s:\n%s", what, said)
	}

	type result struct {
		name, screen, args string
		page               *localPage
		poimo              *qaPoimo
		ended              time.Time
	}
	// start returns once the session's browser is decided. The one in Chrome needs it still on when it launches.
	start := func(name string, id int64) <-chan result {
		t.Helper()
		page, p, logs := newLocalPage(t), newQAPoimo(t), &syncBuffer{}
		p.claim = fmt.Sprintf(`{"task": {"id": 5, "title": "Saving says how many orders there are", "verify": {"verify_target": %q, "verify_expected": "After pressing Save, the page says Saved 1 order", "verify_evidence": "a screenshot of the page after pressing Save"}},
"lease_token": "lease-1", "runner_rules": ["Close with report_progress: kind done, verify_result, verify_steps, verify_observed and image_ids. Then end."]}`, page.URL+"/")
		m := &Manager{API: machine.NewClient(p.URL, "cm_machine", "test"), Dir: filepath.Join(base, name), MaxConcurrency: 1, KillGrace: 5 * time.Second,
			Log: log.New(logs, "", 0), LookPath: func(string) (string, error) { return claude, nil },
			QA: &QA{Browser: browser, Program: program, Server: p.URL, Accounts: profile.LoadQAAccounts, OwnChrome: profile.OwnChrome}}
		s := dispatch.Session{ID: id, Agent: "claude",
			Dispatch: machine.Dispatch{DispatchID: id, SessionID: id, Kind: "verify", Purpose: "qa-browser", Reference: "5", Project: "shop", Codebase: "web"},
			Accepted: machine.Accepted{SessionID: id, SessionToken: "cms_secret", MCPURL: p.URL + "/mcp", ExpiresAt: time.Now().Add(time.Hour)}}
		s.Binding.Purpose = "qa-browser"
		s.Chrome = profile.OwnChrome() // as the offer's check found it
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() { cancel(); m.Wait() })
		done := make(chan struct{})
		if err := m.Start(ctx, s, func() { close(done) }); err != nil {
			t.Fatal(err)
		}
		out := make(chan result, 1)
		go func() {
			r := result{name: name, page: page, poimo: p}
			dir := filepath.Join(m.Dir, fmt.Sprint(id))
			for end := time.Now().Add(6 * time.Minute); !finishesWithin(done, 100*time.Millisecond) && time.Now().Before(end); {
				if b, err := os.ReadFile(filepath.Join(dir, agentLog)); err == nil {
					r.screen = string(b)
				}
				if r.args == "" {
					for _, line := range strings.Split(processLines(), "\n") {
						if strings.Contains(line, dir) && strings.Contains(line, "--output-format stream-json") {
							r.args = line
						}
					}
				}
			}
			r.ended = time.Now()
			r.screen += "\n" + logs.String()
			out <- r
		}()
		return out
	}

	before := start("before", 1)
	chrome("on")
	during := <-start("during", 2)
	chrome("off")
	after := start("after", 3)

	for _, r := range []result{<-before, during, <-after} {
		var init struct {
			Tools []string `json:"tools"`
		}
		for _, line := range strings.Split(r.screen, "\n") {
			if strings.Contains(line, `"subtype":"init"`) {
				_ = json.Unmarshal([]byte(line), &init)
			}
		}
		flags, _, _ := strings.Cut(r.args, " -- ")
		t.Logf("%s:\nlaunch %s\ntools %v", r.name, flags, init.Tools)
		own := r.name == "during"
		var chromeTools []string
		for _, tool := range init.Tools {
			if name, ok := strings.CutPrefix(tool, "mcp__claude-in-chrome__"); ok {
				chromeTools = append(chromeTools, name)
			} else if tool != "Read" && !strings.HasPrefix(tool, "mcp__poimo_agent__") && tool != "mcp__poimo_screenshots__upload_screenshot" && (own || !strings.HasPrefix(tool, "mcp__playwright__")) {
				t.Errorf("%s: it has the tool %s", r.name, tool)
			}
		}
		if own != strings.Contains(flags+" ", " --chrome ") || own == strings.Contains(flags+" ", " --no-chrome ") || own != (len(chromeTools) > 0) {
			t.Errorf("%s: launched with %s, Chrome tools %v", r.name, flags, chromeTools)
		}
		for _, tool := range qaDeniedChromeTools {
			if slices.Contains(chromeTools, tool) {
				t.Errorf("%s: it has %s", r.name, tool)
			}
		}
		r.page.mu.Lock()
		if !r.page.pressed || own == strings.Contains(r.page.agent, "Headless") {
			t.Errorf("%s: pressed %v by %q", r.name, r.page.pressed, r.page.agent)
		}
		r.page.mu.Unlock()
		want := "image/png"
		if own {
			want = "image/jpeg"
			time.Sleep(time.Until(r.ended.Add(4 * time.Second)))
			r.page.mu.Lock()
			if r.page.alive.After(r.ended.Add(2 * time.Second)) {
				t.Error("a tab still has the page open")
			}
			r.page.mu.Unlock()
		}
		r.poimo.mu.Lock()
		if len(r.poimo.uploads) == 0 || http.DetectContentType(r.poimo.uploads[0]) != want {
			t.Errorf("%s: %d uploads, want one %s", r.name, len(r.poimo.uploads), want)
		}
		var last map[string]any
		if n := len(r.poimo.reports); n > 0 {
			last = r.poimo.reports[n-1]
		}
		if last["verify_result"] != "passed" {
			t.Errorf("%s: the last report is %v\n%s", r.name, last, r.screen)
		}
		r.poimo.mu.Unlock()
		if keep != "" {
			_ = os.WriteFile(filepath.Join(keep, r.name+".log"), []byte(r.args+"\n"+r.screen), 0o600)
		}
	}
}
