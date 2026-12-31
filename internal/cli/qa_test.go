package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/agent"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/machine"
)

const (
	qaUser = "qa-user-7f3a@example.com"
	qaPass = "pw-91c4e2d8b7"
)

func (h *harness) wantNoAccount(t *testing.T, what, text string) {
	t.Helper()
	for _, secret := range []string{qaUser, "qa-user-7f3a", qaPass} {
		if strings.Contains(text, secret) {
			t.Errorf("%s has %q:\n%s", what, secret, text)
		}
	}
}

func TestQASetListRemove(t *testing.T) {
	h := newHarness(t, "linux")
	h.app.Stdin = strings.NewReader(qaPass + "\n")
	if code := h.run("qa", "set", "--project", "shop", "--url", "https://shop.example.com", "--user", qaUser); code != exitOK {
		t.Fatalf("qa set = %d: %s", code, h.err)
	}
	h.wantNoAccount(t, "qa set", h.out.String()+h.err.String())
	p, _ := config.Resolve("")
	if all, err := p.LoadQAAccounts(); err != nil || len(all) != 1 || all[0].Password != qaPass || all[0].Username != qaUser {
		t.Fatalf("stored %d accounts, %v", len(all), err)
	}

	// On a terminal: what is stored already is kept, the rest is asked, and the password with the echo off.
	hidden, restored := 0, 0
	h.app.IsTerminal = func() bool { return true }
	h.app.HideInput = func() (func(), error) { hidden++; return func() { restored++ }, nil }
	h.app.Stdin = strings.NewReader("http://localhost:3000\nother-user\nother-pass\n")
	if code := h.run("qa", "set", "--project", "shop", "--codebase", "web"); code != exitOK {
		t.Fatalf("qa set on a terminal = %d: %s", code, h.err)
	}
	h.app.Stdin = strings.NewReader("newer-pass\n")
	if code := h.run("qa", "set", "--project", "shop", "--codebase", "web"); code != exitOK || hidden != 2 || restored != 2 {
		t.Fatalf("changing the password = %d (hidden %d, restored %d): %s", code, hidden, restored, h.err)
	}
	all, _ := p.LoadQAAccounts()
	if len(all) != 2 || all[1].Username != "other-user" || all[1].AppURL != "http://localhost:3000" || all[1].Password != "newer-pass" {
		t.Fatalf("%d accounts after changing a password", len(all))
	}

	if code := h.run("qa", "list"); code != exitOK || !strings.Contains(h.out.String(), "shop/web: http://localhost:3000 as other-user") {
		t.Errorf("qa list = %d:\n%s", code, h.out)
	}
	if strings.Contains(h.out.String(), qaPass) || strings.Contains(h.out.String(), "newer-pass") {
		t.Errorf("qa list prints a password:\n%s", h.out)
	}
	if code := h.run("qa", "remove", "--project", "shop", "--codebase", "web"); code != exitOK {
		t.Errorf("qa remove = %d: %s", code, h.err)
	}
	if code := h.run("qa", "remove", "--project", "shop", "--codebase", "web"); code != exitError {
		t.Errorf("removing it twice = %d", code)
	}
}

func TestQAAllowSite(t *testing.T) {
	h := newHarness(t, "linux")
	allow := func(code int, want string, args ...string) {
		t.Helper()
		if got := h.run(append([]string{"qa", "allow-site"}, args...)...); got != code || !strings.Contains(h.out.String()+h.err.String(), want) {
			t.Errorf("%v = %d: %s%s", args, got, h.out, h.err)
		}
	}
	allow(exitError, "there is no test account for", "--project", "shop", "--site", "example.net")
	h.app.Stdin = strings.NewReader(qaPass + "\n")
	if code := h.run("qa", "set", "--project", "shop", "--url", "https://shop.example.com", "--user", qaUser); code != exitOK || !strings.Contains(h.out.String(), "type it only on example.com") {
		t.Fatalf("qa set = %d: %s%s", code, h.out, h.err)
	}
	allow(exitUsage, "--site", "--project", "shop")
	allow(exitUsage, "--site", "--project", "shop", "--site", "not a site")
	allow(exitOK, "Nothing to do", "--project", "shop", "--site", "login.example.com")
	allow(exitError, "own address", "--project", "shop", "--site", "example.com", "--remove")
	allow(exitError, "there is no test account for", "--project", "shop", "--codebase", "web", "--site", "example.net")
	allow(exitOK, "on example.net too", "--project", "shop", "--site", "https://Login.Example.net/in?x=1")
	if h.run("qa", "list"); !strings.Contains(h.out.String(), "also on example.net") {
		t.Errorf("qa list:\n%s", h.out)
	}
	allow(exitOK, "no longer", "--project", "shop", "--site", "example.net", "--remove")
	if h.run("qa", "list"); strings.Contains(h.out.String(), "example.net") {
		t.Errorf("qa list after it:\n%s", h.out)
	}
	allow(exitOK, "example.net", "--project", "shop", "--site", "example.net")
	h.run("qa", "remove", "--project", "shop")
	h.app.Stdin = strings.NewReader(qaPass + "\n")
	if h.run("qa", "set", "--project", "shop", "--url", "http://shop.example.com", "--user", qaUser); !strings.Contains(h.err.String(), "only in https pages") {
		t.Errorf("an http address: %s", h.err)
	}
	if h.run("qa", "list"); strings.Contains(h.out.String(), "example.net") {
		t.Errorf("a new account has the sites of the removed one:\n%s", h.out)
	}
}

func TestQASetRefusesAPasswordAsAnArgument(t *testing.T) {
	h := newHarness(t, "linux")
	base := []string{"qa", "set", "--project", "shop", "--url", "https://a.b", "--user", "u"}
	for _, args := range [][]string{append(base, qaPass), append(base, "--password", qaPass), append(base, "--password="+qaPass)} {
		h.app.Stdin = strings.NewReader("x\n")
		if code := h.run(args...); code != exitUsage {
			t.Errorf("%v = %d", args, code)
		}
		h.wantNoAccount(t, "the error", h.out.String()+h.err.String())
	}
	h.app.Stdin = strings.NewReader("x\n")
	if code := h.run("qa", "set", "--project", "shop"); code != exitError || !strings.Contains(h.err.String(), "--url and --user") {
		t.Errorf("without a terminal nor flags = %d: %s", code, h.err)
	}
	// A password too long to read whole is refused, not cut.
	h.app.Stdin = strings.NewReader(strings.Repeat("x", 64<<10+1))
	if code := h.run(base...); code != exitError || !strings.Contains(h.err.String(), "longer than 64 KB") {
		t.Errorf("a password over the limit = %d: %s", code, h.err)
	}
	p, _ := config.Resolve("")
	if all, err := p.LoadQAAccounts(); err != nil || len(all) != 0 {
		t.Errorf("%d accounts stored, %v", len(all), err)
	}
}

func TestCtrlCAtThePasswordRestoresTheTerminal(t *testing.T) {
	h := newHarness(t, "linux")
	ctx, cancel := context.WithCancel(context.Background())
	h.app.Context = ctx
	h.app.IsTerminal = func() bool { return true }
	restored := false
	h.app.HideInput = func() (func(), error) { cancel(); return func() { restored = true }, nil }
	r, w := io.Pipe()
	defer w.Close()
	h.app.Stdin = r
	if code := h.run("qa", "set", "--project", "shop", "--url", "https://a.b", "--user", "u"); code != exitError || !restored {
		t.Errorf("qa set = %d, terminal restored %v", code, restored)
	}
}

func TestBrowserCommands(t *testing.T) {
	h := newHarness(t, "linux")
	check := discovery.BrowserCheck{Reason: discovery.BrowserNotInstalled}
	installs := 0
	h.app.CheckBrowser = func(context.Context) discovery.BrowserCheck { return check }
	h.app.InstallBrowser = func(context.Context, io.Writer) error {
		installs++
		check = discovery.BrowserCheck{Version: "160.0", Node: "/usr/bin/node"}
		return nil
	}
	if code := h.run("browser", "check", "--profile", "work"); code != exitError || installs != 0 ||
		!strings.Contains(h.err.String(), "not_installed") || !strings.Contains(h.err.String(), "poimo-agent browser --profile work install") {
		t.Errorf("check = %d (%d installs): %s", code, installs, h.err)
	}
	if code := h.run("status"); code != exitOK || !strings.Contains(h.out.String(), "QA browser:  not installed") || installs != 0 {
		t.Errorf("status:\n%s", h.out)
	}
	if code := h.run("browser", "install"); code != exitOK || installs != 1 || !strings.Contains(h.out.String(), "The QA browser works") {
		t.Errorf("install = %d: %s%s", code, h.out, h.err)
	}
	if code := h.run("browser", "install"); code != exitOK || installs != 1 {
		t.Errorf("installing again = %d, %d installs", code, installs)
	}
	// Downloading it again does not help one the system blocks.
	check = discovery.BrowserCheck{Reason: discovery.BrowserSandboxBlocked, Message: "No usable sandbox!"}
	if code := h.run("browser", "install"); code != exitError || installs != 1 || !strings.Contains(h.err.String(), "apparmor_parser") {
		t.Errorf("install with the sandbox blocked = %d: %s", code, h.err)
	}
	if code := h.run("status"); code != exitOK || !strings.Contains(h.out.String(), "QA browser:  not working") {
		t.Errorf("status:\n%s", h.out)
	}
	check = discovery.BrowserCheck{Reason: discovery.BrowserLaunchFailed}
	h.app.InstallBrowser = func(context.Context, io.Writer) error { return errors.New("no network") }
	if code := h.run("browser", "install"); code != exitError || !strings.Contains(h.err.String(), "no network") {
		t.Errorf("a failed install = %d: %s", code, h.err)
	}
}

// recordingCollie answers the machine API and keeps every request as it arrived.
type recordingCollie struct {
	*httptest.Server
	mu    sync.Mutex
	seen  map[string]int // by method and path
	bytes strings.Builder
}

func (c *recordingCollie) count(call string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen[call]
}

// sent is every request so far: one can still be arriving when the agent has stopped.
func (c *recordingCollie) sent() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes.String()
}

func newRecordingCollie(t *testing.T, repo string) *recordingCollie {
	c := &recordingCollie{seen: map[string]int{}}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		call := r.Method + " " + r.URL.Path
		c.mu.Lock()
		c.seen[call]++
		first := c.seen[call] == 1
		fmt.Fprintf(&c.bytes, "%s?%s %v\n%s\n", call, r.URL.RawQuery, r.Header, body)
		c.mu.Unlock()
		var answer any = map[string]any{}
		switch call {
		case "POST /machine/v1/heartbeat":
			answer = map[string]any{"bindings_version": 1}
		case "GET /machine/v1/codebases":
			answer = []machine.Codebase{{CodebaseID: 1, Codebase: "web", Project: "shop", RepoFullName: "acme/web"}}
		case "GET /machine/v1/bindings":
			answer = []machine.Binding{
				{RunnerID: 1, Project: "shop", Codebase: "web", Purpose: "code", Folder: repo, Agents: map[string]string{"code": "claude"}, MaxConcurrency: 1},
				{RunnerID: 2, Project: "shop", Purpose: "qa-browser", Agents: map[string]string{"qa-browser": "claude"}, MaxConcurrency: 1},
			}
		case "GET /machine/v1/dispatches":
			offers := []machine.Dispatch{}
			if first {
				offers = append(offers, machine.Dispatch{DispatchID: 7, SessionID: 8, RunnerID: 2, Purpose: "qa-browser"})
			} else {
				time.Sleep(20 * time.Millisecond)
			}
			answer = map[string]any{"dispatches": offers}
		case "POST /machine/v1/dispatches/7/ack":
			answer = map[string]any{"declined": true}
		case "GET /cable":
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(c.Close)
	return c
}

// A stored test account is in no request `run` makes, nor in the log, the state file or status.
func TestTheTestAccountNeverLeavesTheMachine(t *testing.T) {
	h := newHarness(t, "linux")
	root, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(root, "web")
	_ = os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\n\turl = git@github.com:acme/web.git\n"), 0o644)
	srv := newRecordingCollie(t, repo)
	p, _ := config.Resolve("")
	if err := p.SaveCredentials(&config.Credentials{Server: srv.URL, MachineID: "42", MachineToken: "machine-secret", Name: "ana-mbp"}); err != nil {
		t.Fatal(err)
	}
	h.run("roots", "add", root)
	for _, codebase := range []string{"", "web"} {
		h.app.Stdin = strings.NewReader(qaPass + "\n")
		if code := h.run("qa", "set", "--project", "shop", "--codebase", codebase, "--url", "https://shop.example.com", "--user", qaUser); code != exitOK {
			t.Fatalf("qa set = %d: %s", code, h.err)
		}
	}
	h.app.CheckBrowser = func(context.Context) discovery.BrowserCheck {
		return discovery.BrowserCheck{Reason: discovery.BrowserLaunchFailed, Message: "local detail"}
	}
	h.app.RunSleep = func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(d, 20*time.Millisecond)):
			return nil
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.app.Context = ctx
	h.out.Reset()
	h.err.Reset()
	done := make(chan int, 1)
	go func() { done <- h.app.Run([]string{"run"}) }()
	calls := []string{"GET /machine/v1/codebases", "GET /machine/v1/bindings", "PUT /machine/v1/inventory", "POST /machine/v1/dispatches/7/ack", "GET /cable"}
	arrived := func() bool {
		for _, call := range calls {
			if srv.count(call) == 0 {
				return false
			}
		}
		st, _ := p.LoadState()
		return srv.count("POST /machine/v1/heartbeat") >= 3 && st.Browser != nil && len(st.Bindings) == 2
	}
	deadline := time.Now().Add(20 * time.Second)
	for !arrived() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	ok := arrived()
	// status --json while it runs, from another App so the two do not share a buffer.
	app := *h.app
	other := &harness{app: &app, out: &bytes.Buffer{}, err: &bytes.Buffer{}}
	app.Stdout, app.Stderr = other.out, other.err
	got := other.statusJSON(t)
	other.wantNoAccount(t, "status --json", other.out.String())
	other.run("status")
	other.wantNoAccount(t, "status", other.out.String())
	cancel()
	<-done
	if !ok {
		t.Fatalf("not every request arrived:\n%s\n%s", srv.sent(), h.err)
	}
	h.wantNoAccount(t, "a request", srv.sent())
	h.wantNoAccount(t, "the log", h.err.String()+h.out.String())
	state, _ := os.ReadFile(p.StatePath())
	h.wantNoAccount(t, "the state file", string(state))
	// The heartbeat has the browser's reason, and neither what the check said nor the app's address.
	sent := srv.sent()
	if !strings.Contains(sent, `"browser":{"status":"failed","reason":"launch_failed","engine":"playwright"`) {
		t.Error("no heartbeat with the browser's failure")
	}
	for _, private := range []string{"local detail", "shop.example.com", "qa_accounts"} {
		if strings.Contains(sent, private) {
			t.Errorf("a request has %q", private)
		}
	}
	if fmt.Sprint(got["qa_accounts"]) != "[map[account:<nil> codebase:<nil> hosts:<nil> project:shop readable:true reason:<nil> site:<nil>] map[account:<nil> codebase:web hosts:<nil> project:shop readable:true reason:<nil> site:<nil>]]" {
		t.Errorf("qa_accounts = %v", got["qa_accounts"])
	}
	if b := got["browser"].(map[string]any); b["status"] != "failed" || b["reason"] != "launch_failed" || b["message"] != "local detail" {
		t.Errorf("browser = %v", b)
	}
}

func TestStatusSaysTheBrowserIsBeingChecked(t *testing.T) {
	h := newHarness(t, "linux")
	p, _ := config.Resolve("")
	_ = p.SaveState(&config.State{Browser: &config.BrowserState{Engine: "playwright", CheckedAt: time.Now().Add(-46 * time.Minute)}})
	unlock, err := agent.Lock(p)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if b := h.statusJSON(t)["browser"].(map[string]any); b["status"] != "checking" || b["reason"] != nil {
		t.Errorf("browser = %v", b)
	}
	if h.run("status"); !strings.Contains(h.out.String(), "QA browser:  being checked") {
		t.Errorf("status:\n%s", h.out)
	}
}

// The servers a QA session starts are this same program: the upload tool answers over stdio, and neither says anything
// useful to a person who runs it by hand.
func TestQAMCPCommand(t *testing.T) {
	h := newHarness(t, "linux")
	h.app.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n")
	if code := h.run("qa-mcp", "upload", "--dir", t.TempDir(), "--origin", "https://poimo.test"); code != exitOK || !strings.Contains(h.out.String(), `"name":"upload_screenshot"`) {
		t.Errorf("upload = %d: %s%s", code, h.out, h.err)
	}
	for _, args := range [][]string{{}, {"upload"}, {"other", "--dir", "/x"}, {"browser", "--dir", "/x", "extra"}, {"browser", "--dir", "/x", "--files", "/y"}, {"browser", "--dir", "/x", "--files", "/y", "--socket", "/z", "--node", "/bin/sh"}} {
		if code := h.run(append([]string{"qa-mcp"}, args...)...); code != exitUsage {
			t.Errorf("qa-mcp %q = %d", args, code)
		}
	}
}
