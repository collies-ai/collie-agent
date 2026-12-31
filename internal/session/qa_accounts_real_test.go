package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/secrets"
	"github.com/collies-ai/collie-agent/internal/transcript"
)

// Signing up in the pinned browser: the form's two fields get a password made for its rule, which then signs in. CI runs
// it.
func TestRealQABrowserMakesAPassword(t *testing.T) {
	b := realQABrowser(t)
	node, bad := b.FindNode(context.Background())
	if bad != nil {
		t.Fatal(bad.Message)
	}
	var mu sync.Mutex
	saved := map[string]string{}
	form := func(action, fields string) string {
		return `<form method="post" action="` + action + `"><label>Email <input name="email"></label>` + fields + `<button>Go</button></form>`
	}
	const password = `<label>Password <input type="password" name="password" maxlength="16"></label>`
	shop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		email, value := r.FormValue("email"), r.FormValue("password")
		switch {
		case r.URL.Path == "/up" && r.Method == http.MethodPost && len(value) == 16 && strings.Count(value, "/") == 1 && value == r.FormValue("again"):
			saved[email] = value
			fmt.Fprint(w, "<h1>Welcome, now sign in</h1>")
		case r.URL.Path == "/up" && r.Method == http.MethodPost:
			fmt.Fprint(w, "<h1>Not a good password</h1>")
		case r.URL.Path == "/up":
			fmt.Fprint(w, form("/up", password+`<label>Again <input type="password" name="again"></label>`))
		case r.Method == http.MethodPost && value != "" && saved[email] == value:
			fmt.Fprintf(w, "<h1>You are in</h1><p>Your password is %s</p>", value) // a bad app
		case r.Method == http.MethodPost:
			fmt.Fprint(w, "<h1>Wrong password</h1>")
		default:
			fmt.Fprint(w, form("/", password))
		}
	}))
	defer shop.Close()

	p := fileStore(t)
	base, _ := filepath.EvalSymlinks(t.TempDir())
	open := func() (*guarded, *qaTest) {
		s := newQATest(t, p)
		s.q.start.Browser.Node, s.q.start.Browser.Server, s.q.start.Browser.Executable = node, b.MCPServer(), b.Executable()
		dir, err := os.MkdirTemp(base, "work-")
		if err != nil {
			t.Fatal(err)
		}
		g := openGuarded(t, context.Background(), QABrowserServer{Dir: dir, Files: dir + "-files", Service: s.q})
		t.Cleanup(func() { g.in.Close(); <-g.done })
		return g, s
	}
	fields := func(names ...string) map[string]any {
		all := []any{map[string]any{"name": "Email", "type": "textbox", "target": "input[name=email]", "value": "a@qa.test"}}
		for _, n := range names {
			all = append(all, map[string]any{"name": n, "type": "textbox", "target": "input[name=" + n + "]", "value": "TRIAL_A_PASSWORD"})
		}
		return map[string]any{"fields": all}
	}
	g, s := open()
	g.call("browser_navigate", map[string]any{"url": shop.URL})
	expect(t, "with none saved", g.call("browser_fill_form", fields("password")), "this machine has no saved password for the account trial-a on the site 127.0.0.1:")
	g.call("browser_navigate", map[string]any{"url": shop.URL + "/up"})
	expect(t, "in the wrong field", g.call("create_password", map[string]any{"account": "trial-a", "target": "input[name=email]"}), "No password was made: The password goes only in a password field")
	expect(t, "too long", g.call("create_password", map[string]any{"account": "trial-a", "target": "input[name=password]"}), "gives 20 characters and the field takes only 16")
	expect(t, "making one", g.call("create_password", map[string]any{"account": "trial-a", "target": "input[name=password]", "pattern": "[A-Za-z0-9/]{16}", "must_match": []string{"^[^/]*/[^/]*$"}}), "Made and saved")
	expect(t, "the form", g.call("browser_fill_form", fields("password", "again")), "Typed TRIAL_A_PASSWORD in the field.\nTyped TRIAL_A_PASSWORD in the field.")
	expect(t, "signing up", g.call("browser_click", map[string]any{"target": "button"}), "")
	expect(t, "signed up", g.call("browser_snapshot", map[string]any{}), "Welcome")

	in := func(g *guarded) {
		t.Helper()
		g.call("browser_navigate", map[string]any{"url": shop.URL})
		g.call("browser_fill_form", fields("password"))
		g.call("browser_click", map[string]any{"target": "button"})
		expect(t, "signed in", g.call("browser_snapshot", map[string]any{}), "Your password is TRIAL_A_PASSWORD")
		expect(t, "a picture of it", g.call("browser_take_screenshot", map[string]any{"filename": "in.png"}), "The screenshot was not taken")
		expect(t, "it works", g.call("password_result", map[string]any{"account": "trial-a", "accepted": true}), "Saved")
	}
	in(g)
	next, _ := open() // the next session, with nothing of this one but what is saved
	in(next)
	for _, said := range append(g.said, next.said...) {
		if strings.Contains(said, s.made()) || strings.Contains(said, strings.ReplaceAll(s.made(), "/", "%2F")) {
			t.Errorf("an answer has the password")
		}
	}
}

// qaSite builds and starts the test site (cmd/qa-test-site), with no accounts in it: POIMO_TEST_QA_SITE names the program
// when it is not in this checkout. It sends no email here.
func qaSite(t *testing.T) (address string) {
	t.Helper()
	program := os.Getenv("POIMO_TEST_QA_SITE")
	if program == "" {
		if _, err := os.Stat("../../cmd/qa-test-site"); err != nil {
			t.Skip("set POIMO_TEST_QA_SITE to the test site's program, which is not in this checkout")
		}
		program = filepath.Join(t.TempDir(), "qa-test-site")
		if out, err := exec.Command("go", "build", "-o", program, "../../cmd/qa-test-site").CombinedOutput(); err != nil {
			t.Fatalf("building the test site: %v: %s", err, out)
		}
	}
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(settings, []byte(`{"send_with": "smtp", "token": "none", "sender": "qa@example.com", "recipients": ["a@example.com"]}`), 0o600)
	const port = "4757" // next to a site a person may have running
	site := exec.Command(program, "-settings", settings, "-data", filepath.Join(dir, "accounts.json"), "-port", port, "-other-port", "4758")
	out := &syncBuffer{}
	site.Stdout, site.Stderr = out, out
	if err := site.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = site.Process.Kill(); _ = site.Wait() })
	address = "http://localhost:" + port
	waitUntil(t, "the test site", func() bool {
		res, err := http.Get(address)
		if err == nil {
			res.Body.Close()
		}
		return err == nil
	})
	return address
}

// Check 0 of T5821, and G550's C1, C2, C3 and C5: Claude Code signs up at the test site with 16 characters and exactly one
// slash, signs out and signs in again; the next session signs in with what this machine kept. Nobody wrote the password,
// which is then looked for wherever a session leaves something.
func TestRealQASessionWithANamedAccount(t *testing.T) {
	browser := realQABrowser(t)
	if os.Getenv("POIMO_TEST_REAL_CLAUDE") == "" {
		t.Skip("set POIMO_TEST_REAL_CLAUDE=1 to run the real Claude Code CLI")
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not installed")
	}
	site := qaSite(t) // before the environment is cleaned of what names it
	cleanClaudeEnv(t)
	profile := fileStore(t)
	p := newQAPoimo(t)
	p.accounts = `{"task_id": 5, "claim_id": 2, "lease_expires_at": "2099-01-01T00:00:00Z", "accounts": [{"id": 3, "name": "trial-a", "address": "trial-a@qa.example"}]}`
	base, _ := filepath.EvalSymlinks(t.TempDir())
	logs := &syncBuffer{}
	m := &Manager{API: machine.NewClient(p.URL, "cm_machine", "test"), Dir: filepath.Join(base, "sessions"), MaxConcurrency: 1, KillGrace: 5 * time.Second,
		Log: log.New(logs, "", 0), LookPath: func(string) (string, error) { return claude, nil },
		QA: &QA{Browser: browser, Program: qaProgram(t), Server: p.URL, Accounts: profile.LoadQAAccounts, Profile: profile}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); m.Wait() })

	left := map[string]string{} // all that was seen, by where
	check := func(id int64, target, expected string) map[string]any {
		p.mu.Lock()
		p.reports = nil
		task, _ := json.Marshal(map[string]any{"task": map[string]any{"id": 5, "title": "A test account gets in", "verify": map[string]any{"verify_target": site + target, "verify_expected": expected, "verify_evidence": "a screenshot of the signed-in page"}},
			"lease_token": "lease-1", "test_accounts": []any{map[string]any{"name": "trial-a", "address": "trial-a@qa.example"}},
			"runner_rules": []string{"Sign in only with the accounts in test_accounts.", "Close with report_progress: kind done, verify_result, verify_steps, verify_observed and image_ids. Then end."}})
		p.claim = string(task)
		p.mu.Unlock()
		s := dispatch.Session{ID: id, Agent: "claude",
			Dispatch: machine.Dispatch{DispatchID: id, SessionID: id, Kind: "verify", Purpose: "qa-browser", Reference: "5", Project: "shop", Codebase: "web"},
			Accepted: machine.Accepted{SessionID: id, SessionToken: "cms_secret", MCPURL: p.URL + "/mcp", ExpiresAt: time.Now().Add(time.Hour)}}
		s.Binding.Purpose = "qa-browser"
		done := make(chan struct{})
		if err := m.Start(ctx, s, func() { close(done) }); err != nil {
			t.Fatal(err)
		}
		dir, transcriptPath := filepath.Join(m.Dir, fmt.Sprint(id)), ""
		for deadline := time.Now().Add(8 * time.Minute); !finishesWithin(done, 100*time.Millisecond); {
			if time.Now().After(deadline) {
				t.Fatalf("session %d does not end; log:\n%s\n%s", id, logs.String(), left[filepath.Join(dir, agentLog)])
			}
			_ = filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
				if err == nil && e.Type().IsRegular() {
					if b, err := os.ReadFile(path); err == nil && !strings.HasSuffix(left[path], string(b)) {
						left[path] += "\n" + string(b)
					}
				}
				return nil
			})
			if r, err := readMeta(dir); err == nil && r.AgentSession != "" {
				transcriptPath = Claude{}.TranscriptPath(r.AgentSession)
			}
			if ps := processLines(); strings.Contains(ps, dir) && !strings.Contains(left["the processes"], ps) {
				left["the processes"] += ps
			}
		}
		b, err := os.ReadFile(transcriptPath)
		if err != nil {
			t.Fatalf("no transcript: %v; log:\n%s", err, logs.String())
		}
		left[transcriptPath] = string(b)
		// Claude Code keeps long tool results next to its transcript.
		_ = filepath.WalkDir(strings.TrimSuffix(transcriptPath, ".jsonl"), func(path string, e fs.DirEntry, err error) error {
			if err == nil && e.Type().IsRegular() {
				b, _ := os.ReadFile(path)
				left[path] = string(b)
			}
			return nil
		})
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.reports) == 0 {
			t.Fatalf("session %d reported nothing; log:\n%s", id, logs.String())
		}
		return p.reports[len(p.reports)-1]
	}

	first := check(7, "/sign-up?rule=one-slash", "The account trial-a does not exist in the app yet. It signs up with a password of exactly 16 letters and digits with one slash among them, signs out, signs in again with the same password, and its page says who is signed in")
	second := check(8, "/sign-in", "The account trial-a signs in with the password this machine already has, and its page says who is signed in. It is not created again nor reset")
	m.Wait()
	for i, r := range []map[string]any{first, second} {
		if r["verify_result"] != "passed" {
			t.Errorf("session %d reported %v; log:\n%s", 7+i, r, logs.String())
		}
	}

	store := secrets.Open(profile)
	entries, err := store.Entries()
	if err != nil || len(entries) != 1 {
		t.Fatalf("%d saved entries, %v", len(entries), err)
	}
	r, err := store.Get(context.Background(), entries[0].ID)
	password := r.Confirmed.Reveal()
	if err != nil || len(r.Pending) != 0 || len(password) != 16 || strings.Count(password, "/") != 1 {
		t.Fatalf("the confirmed password has %d characters and there are %d pending, %v", len(password), len(r.Pending), err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	left["the requests to poimo"], left["poimo-agent's log"] = p.all.String(), logs.String()
	if !strings.Contains(left["the requests to poimo"], "/transcript") || !strings.Contains(left["the requests to poimo"], "TRIAL_A_PASSWORD") {
		t.Error("the transcript was not shipped")
	}
	hider, err := transcript.NewHider(transcript.Hidden{Value: password, As: "x"})
	if err != nil {
		t.Fatal(err)
	}
	size := 0
	for where, text := range left {
		if size += len(text); hider.Found(text) || strings.Contains(text, password) {
			t.Errorf("%s has the password", where)
		}
	}
	if !hider.Found(`{"p":"` + strings.ReplaceAll(password, "/", `\/`) + `"}`) {
		t.Error("the search does not find it where it is")
	}
	t.Logf("looked in %d places, %d bytes\nfirst %v\nsecond %v\nlog:\n%s", len(left), size, first, second, logs.String())
}
