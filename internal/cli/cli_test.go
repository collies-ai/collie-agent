package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/agent"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/pairing"
)

type harness struct {
	app      *App
	out, err *bytes.Buffer
	base     string
	home     string
	commands []string
	opened   []string
}

func newHarness(t *testing.T, goos string) *harness {
	t.Helper()
	h := &harness{out: &bytes.Buffer{}, err: &bytes.Buffer{}, base: t.TempDir(), home: t.TempDir()}
	t.Setenv("COLLIE_AGENT_CONFIG_DIR", h.base)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("COLLIE_AGENT_PROFILE", "")
	h.app = &App{
		Stdout: h.out, Stderr: h.err, Getenv: os.Getenv, GOOS: goos, Home: h.home, UID: 501,
		Commander: func(name string, args ...string) (string, error) {
			h.commands = append(h.commands, strings.Join(append([]string{name}, args...), " "))
			if name == "launchctl" && len(args) > 0 && args[0] == "print" {
				// No agent is loaded: service install does not wait for one to go away.
				return "Could not find service", errors.New("exit status 113")
			}
			return "", nil
		},
		Executable:  func() (string, error) { return "/usr/local/bin/poimo-agent", nil },
		OpenBrowser: func(u string) error { h.opened = append(h.opened, u); return nil },
		Hostname:    func() (string, error) { return "ana-mbp", nil },
		Context:     context.Background(),
		PairingClient: func(server string) *pairing.Client {
			c := pairing.NewClient(server)
			c.Sleep = func(context.Context, time.Duration) error { return nil }
			return c
		},
		RunSleep: func(context.Context, time.Duration) error { return nil },
		CheckGit: func(context.Context) discovery.GitCheck {
			return discovery.GitCheck{Path: "/usr/bin/git", Version: "git version 2.50.1"}
		},
		CheckGh: func(context.Context) discovery.GhCheck {
			return discovery.GhCheck{Path: "/opt/homebrew/bin/gh", Version: "gh version 2.83.0 (2026-11-20)", Stack: true}
		},
		FindAgents: func(context.Context) []machine.Agent { return nil },
		CheckLogin: func(context.Context, string) discovery.LoginCheck {
			return discovery.LoginCheck{Status: discovery.LoginOK}
		},
	}
	return h
}

func (h *harness) run(args ...string) int {
	h.out.Reset()
	h.err.Reset()
	return h.app.Run(args)
}

// collieServer approves the device on the second poll and answers heartbeats with heartbeatStatus.
func collieServer(t *testing.T, heartbeatStatus *atomic.Int32) *httptest.Server {
	t.Helper()
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/device_authorization":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code": "dev", "user_code": "BCDF-GHJK", "verification_uri": "https://collie.test/device",
				"verification_uri_complete": "https://collie.test/device?user_code=BCDF-GHJK", "expires_in": 600, "interval": 5,
				"name": r.PostForm.Get("name"),
			})
		case "/oauth/token":
			if polls.Add(1) == 1 {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"machine_id": 42, "machine_token": "machine-secret", "token_type": "Bearer"}`))
		case "/machine/v1/heartbeat":
			if heartbeatStatus != nil && heartbeatStatus.Load() != 200 {
				w.WriteHeader(int(heartbeatStatus.Load()))
				return
			}
			_, _ = w.Write([]byte(`{"bindings_version": 1}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPairSavesCredentialsWith0600(t *testing.T) {
	h := newHarness(t, "linux")
	srv := collieServer(t, nil)
	if code := h.run("pair", "--server", srv.URL); code != 0 {
		t.Fatalf("pair = %d: %s", code, h.err)
	}
	if !strings.Contains(h.out.String(), "BCDF-GHJK") || !strings.Contains(h.out.String(), "https://collie.test/device") {
		t.Errorf("pair did not print the code and URL:\n%s", h.out)
	}
	if len(h.opened) != 1 || h.opened[0] != "https://collie.test/device?user_code=BCDF-GHJK" {
		t.Errorf("opened = %v", h.opened)
	}
	path := filepath.Join(h.base, "poimo-agent", "credentials.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("credentials mode = %o", info.Mode().Perm())
	}
	var c config.Credentials
	b, _ := os.ReadFile(path)
	_ = json.Unmarshal(b, &c)
	if c.MachineID != "42" || c.MachineToken != "machine-secret" || c.Server != srv.URL || c.Name != "ana-mbp" {
		t.Errorf("credentials = %+v", c)
	}

	// Pairing again needs --force.
	if code := h.run("pair", "--server", srv.URL); code == 0 || !strings.Contains(h.err.String(), "--force") {
		t.Errorf("second pair = %d: %s", code, h.err)
	}
}

func TestPairNoBrowser(t *testing.T) {
	h := newHarness(t, "linux")
	srv := collieServer(t, nil)
	if code := h.run("pair", "--no-browser", "--server", srv.URL); code != 0 {
		t.Fatalf("pair = %d: %s", code, h.err)
	}
	if len(h.opened) != 0 {
		t.Errorf("opened a browser: %v", h.opened)
	}
	if !strings.Contains(h.out.String(), "Or open https://collie.test/device?user_code=BCDF-GHJK") {
		t.Errorf("output:\n%s", h.out)
	}
}

func TestPairRejectsPlainHTTP(t *testing.T) {
	h := newHarness(t, "linux")
	if code := h.run("pair", "--server", "http://collies.sh"); code == 0 {
		t.Error("accepted http://collies.sh")
	}
}

func TestProfileIsolatesConfigAndService(t *testing.T) {
	h := newHarness(t, "linux")
	srv := collieServer(t, nil)
	if code := h.run("pair", "--server", srv.URL); code != 0 {
		t.Fatalf("pair default = %d: %s", code, h.err)
	}
	if code := h.run("--profile", "work", "pair", "--server", srv.URL); code != 0 {
		t.Fatalf("pair work = %d: %s", code, h.err)
	}
	for _, dir := range []string{"poimo-agent", "poimo-agent-work"} {
		if _, err := os.Stat(filepath.Join(h.base, dir, "credentials.json")); err != nil {
			t.Errorf("%s: %v", dir, err)
		}
	}
	work, _ := os.ReadFile(filepath.Join(h.base, "poimo-agent-work", "credentials.json"))
	if !strings.Contains(string(work), `"name": "ana-mbp (work)"`) {
		t.Errorf("work credentials: %s", work)
	}

	if code := h.run("service", "install"); code != 0 {
		t.Fatalf("service install = %d: %s", code, h.err)
	}
	if code := h.run("service", "install", "--profile=work"); code != 0 {
		t.Fatalf("service install work = %d: %s", code, h.err)
	}
	unitDir := filepath.Join(h.home, ".config", "systemd", "user")
	def, err := os.ReadFile(filepath.Join(unitDir, "poimo-agent.service"))
	if err != nil {
		t.Fatal(err)
	}
	wk, err := os.ReadFile(filepath.Join(unitDir, "poimo-agent-work.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(def), `ExecStart="/usr/local/bin/poimo-agent" "run" "--service"`+"\n") {
		t.Errorf("default unit:\n%s", def)
	}
	if !strings.Contains(string(wk), `ExecStart="/usr/local/bin/poimo-agent" "run" "--service" "--profile" "work"`) {
		t.Errorf("work unit:\n%s", wk)
	}
	joined := strings.Join(h.commands, "\n")
	if !strings.Contains(joined, "systemctl --user enable poimo-agent.service") || !strings.Contains(joined, "systemctl --user enable poimo-agent-work.service") {
		t.Errorf("commands:\n%s", joined)
	}

	// The env var picks the profile too.
	t.Setenv("COLLIE_AGENT_PROFILE", "work")
	h.run("status")
	if !strings.Contains(h.out.String(), "Profile:     work") {
		t.Errorf("status with COLLIE_AGENT_PROFILE:\n%s", h.out)
	}
}

func TestLaunchdServiceInstall(t *testing.T) {
	h := newHarness(t, "darwin")
	srv := collieServer(t, nil)
	h.run("pair", "--server", srv.URL) // pairs the default profile only
	plist := filepath.Join(h.home, "Library", "LaunchAgents", "ai.poimo.poimo-agent-work.plist")
	if code := h.run("--profile", "work", "service", "install"); code == 0 {
		t.Error("installed the service of an unpaired profile")
	}
	if _, err := os.Stat(plist); err == nil {
		t.Error("wrote a plist for an unpaired profile")
	}
	h.run("pair", "--profile", "work", "--server", srv.URL)
	if code := h.run("service", "install", "--profile", "work"); code != 0 {
		t.Fatalf("service install = %d: %s", code, h.err)
	}
	if _, err := os.Stat(plist); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(h.commands, "\n"), "launchctl bootstrap gui/501 "+plist) {
		t.Errorf("commands: %v", h.commands)
	}
	if code := h.run("service", "uninstall", "--profile", "work"); code != 0 {
		t.Fatalf("uninstall = %d", code)
	}
	if _, err := os.Stat(plist); !os.IsNotExist(err) {
		t.Error("plist still there")
	}
}

func TestServiceInstallNeedsPairing(t *testing.T) {
	h := newHarness(t, "linux")
	if code := h.run("service", "install"); code == 0 || !strings.Contains(h.err.String(), "not paired") {
		t.Errorf("service install = %d: %s", code, h.err)
	}
}

func TestRunStopsOnRevocation(t *testing.T) {
	var status atomic.Int32
	status.Store(401)
	h := newHarness(t, "linux")
	srv := collieServer(t, &status)
	h.run("pair", "--server", srv.URL)

	if code := h.run("run"); code != exitStopped {
		t.Errorf("run = %d, want %d", code, exitStopped)
	}
	if !strings.Contains(h.err.String(), "revoked") {
		t.Errorf("log does not say revoked:\n%s", h.err)
	}
	if code := h.run("run", "--service"); code != 0 {
		t.Errorf("run --service = %d, want 0 so the service manager does not restart it", code)
	}
	h.run("status")
	if !strings.Contains(h.out.String(), "Connection:  revoked") {
		t.Errorf("status:\n%s", h.out)
	}
}

func TestRunNotPaired(t *testing.T) {
	h := newHarness(t, "linux")
	if code := h.run("run"); code != exitStopped {
		t.Errorf("run = %d", code)
	}
	if code := h.run("run", "--service"); code != 0 {
		t.Errorf("run --service = %d", code)
	}
}

func TestRunHeartbeatsUntilStopped(t *testing.T) {
	var status atomic.Int32
	status.Store(200)
	h := newHarness(t, "linux")
	srv := collieServer(t, &status)
	h.run("pair", "--server", srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	var n atomic.Int32
	h.app.Context = ctx
	h.app.RunSleep = func(sctx context.Context, d time.Duration) error {
		// Several loops sleep concurrently (heartbeat, inventory, connection): stop after a few heartbeats' worth.
		if n.Add(1) >= 3 {
			cancel()
			return context.Canceled
		}
		time.Sleep(5 * time.Millisecond)
		return sctx.Err()
	}
	if code := h.run("run"); code != 0 {
		t.Fatalf("run = %d: %s", code, h.err)
	}
	st, _ := os.ReadFile(filepath.Join(h.base, "poimo-agent", "state.json"))
	if !strings.Contains(string(st), `"last_heartbeat_at"`) || !strings.Contains(string(st), `"machine_id": "42"`) {
		t.Errorf("state: %s", st)
	}
}

func TestUsageAndVersion(t *testing.T) {
	h := newHarness(t, "linux")
	if code := h.run(); code != exitUsage {
		t.Errorf("no args = %d", code)
	}
	if code := h.run("version"); code != 0 || !strings.HasPrefix(h.out.String(), "poimo-agent ") {
		t.Errorf("version = %d %q", code, h.out)
	}
	if code := h.run("bogus"); code != exitUsage {
		t.Errorf("bogus = %d", code)
	}
	if code := h.run("--profile", "../etc", "status"); code != exitUsage {
		t.Errorf("bad profile = %d", code)
	}
	if code := h.run("status", "--profile"); code != exitUsage {
		t.Errorf("--profile without a name = %d", code)
	}
}

func TestServiceGetsAnAbsoluteConfigDir(t *testing.T) {
	h := newHarness(t, "linux")
	srv := collieServer(t, nil)
	work := t.TempDir()
	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(work); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLLIE_AGENT_CONFIG_DIR", "./config")
	t.Setenv("XDG_CONFIG_HOME", "relative/xdg")
	if code := h.run("pair", "--server", srv.URL); code != 0 {
		t.Fatalf("pair = %d: %s", code, h.err)
	}
	if code := h.run("service", "install"); code != 0 {
		t.Fatalf("service install = %d: %s", code, h.err)
	}
	unit, err := os.ReadFile(filepath.Join(h.home, ".config", "systemd", "user", "poimo-agent.service"))
	if err != nil {
		t.Fatal(err)
	}
	abs, _ := filepath.EvalSymlinks(work)
	got := string(unit)
	if !strings.Contains(got, `Environment="POIMO_AGENT_CONFIG_DIR=`+filepath.Join(work, "config")+`"`) &&
		!strings.Contains(got, `Environment="POIMO_AGENT_CONFIG_DIR=`+filepath.Join(abs, "config")+`"`) {
		t.Errorf("unit does not pass the absolute config dir:\n%s", got)
	}
	if strings.Contains(got, "XDG_CONFIG_HOME") {
		t.Errorf("unit passes a relative XDG_CONFIG_HOME:\n%s", got)
	}
}

func TestRootsAddListRemove(t *testing.T) {
	h := newHarness(t, "linux")
	dir := t.TempDir()
	if code := h.run("roots", "list"); code != 0 || !strings.Contains(h.out.String(), "No root folders") {
		t.Errorf("empty list = %d %q", code, h.out)
	}
	if code := h.run("roots", "add", dir); code != 0 {
		t.Fatalf("add = %d: %s", code, h.err)
	}
	if code := h.run("roots", "add", dir); code != 0 || !strings.Contains(h.out.String(), "already") {
		t.Errorf("add twice = %d %q", code, h.out)
	}
	if code := h.run("roots", "add", filepath.Join(dir, "missing")); code == 0 {
		t.Error("added a missing folder")
	}
	h.run("roots")
	if strings.TrimSpace(h.out.String()) != dir {
		t.Errorf("list = %q", h.out)
	}
	cfg, _ := os.ReadFile(filepath.Join(h.base, "poimo-agent", "config.json"))
	if !strings.Contains(string(cfg), dir) {
		t.Errorf("config.json = %s", cfg)
	}
	// Profiles keep their own roots.
	h.run("--profile", "work", "roots", "list")
	if !strings.Contains(h.out.String(), "No root folders") {
		t.Errorf("work profile roots = %q", h.out)
	}
	h.run("status")
	if !strings.Contains(h.out.String(), "Roots:       "+dir) {
		t.Errorf("status:\n%s", h.out)
	}
	if code := h.run("roots", "remove", dir); code != 0 {
		t.Fatalf("remove = %d: %s", code, h.err)
	}
	if code := h.run("roots", "remove", dir); code == 0 {
		t.Error("removed a folder that is not a root")
	}
	if code := h.run("roots", "bogus"); code != exitUsage {
		t.Errorf("bogus = %d", code)
	}
}

// discoverIn reads the discover key of the default profile's config.json: (nil, false) when absent.
func discoverIn(t *testing.T, h *harness) ([]string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.base, "poimo-agent", "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	v, ok := raw["discover"]
	if !ok {
		return nil, false
	}
	var out []string
	if err := json.Unmarshal(v, &out); err != nil {
		t.Fatal(err)
	}
	return out, true
}

func TestPairAsksAboutDiscovery(t *testing.T) {
	cases := []struct {
		input string
		want  []string
	}{
		{"\n", []string{"claude", "codex"}},
		{"y\n", []string{"claude", "codex"}},
		{"Yes\n", []string{"claude", "codex"}},
		{"n\n", []string{}},
		{"no\n", []string{}},
	}
	for _, c := range cases {
		h := newHarness(t, "linux")
		srv := collieServer(t, nil)
		h.app.Stdin = strings.NewReader(c.input)
		h.app.IsTerminal = func() bool { return true }
		if code := h.run("pair", "--server", srv.URL); code != 0 {
			t.Fatalf("pair = %d: %s", code, h.err)
		}
		if !strings.Contains(h.out.String(), "Use the repos you already opened with Claude Code or Codex? [Y/n]") {
			t.Errorf("%q: not asked:\n%s", c.input, h.out)
		}
		got, ok := discoverIn(t, h)
		if !ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: discover = %v (set %v), want %v", c.input, got, ok, c.want)
		}
	}
}

func TestPairWithNoAnswerLeavesDiscoveryUnset(t *testing.T) {
	for _, in := range []io.Reader{strings.NewReader(""), strings.NewReader("   "), errReader{}} {
		h := newHarness(t, "linux")
		srv := collieServer(t, nil)
		h.app.Stdin = in
		h.app.IsTerminal = func() bool { return true }
		if code := h.run("pair", "--server", srv.URL); code != 0 {
			t.Fatalf("pair = %d: %s", code, h.err)
		}
		if got, ok := discoverIn(t, h); ok {
			t.Errorf("%T: discover written without an answer: %v", in, got)
		}
	}
	// "y" right before the end of input (no newline) is still an answer.
	h := newHarness(t, "linux")
	srv := collieServer(t, nil)
	h.app.Stdin = strings.NewReader("y")
	h.app.IsTerminal = func() bool { return true }
	if code := h.run("pair", "--server", srv.URL); code != 0 {
		t.Fatalf("pair = %d: %s", code, h.err)
	}
	if got, _ := discoverIn(t, h); !reflect.DeepEqual(got, []string{"claude", "codex"}) {
		t.Errorf("discover = %v", got)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("input/output error") }

func TestDevNullIsNotATerminal(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = old }()
	if stdinIsTerminal() {
		t.Error("/dev/null counted as a terminal")
	}
}

func TestPairWithoutATerminalAsksNothing(t *testing.T) {
	h := newHarness(t, "linux")
	srv := collieServer(t, nil)
	h.app.Stdin = strings.NewReader("y\n")
	h.app.IsTerminal = func() bool { return false }
	if code := h.run("pair", "--server", srv.URL); code != 0 {
		t.Fatalf("pair = %d: %s", code, h.err)
	}
	if strings.Contains(h.out.String(), "[Y/n]") {
		t.Errorf("asked without a terminal:\n%s", h.out)
	}
	if got, ok := discoverIn(t, h); ok {
		t.Errorf("discover written without a terminal: %v", got)
	}
}

func TestPairDiscoverFlagAndForceKeepsTheAnswer(t *testing.T) {
	h := newHarness(t, "linux")
	srv := collieServer(t, nil)
	h.app.IsTerminal = func() bool { return true }
	h.app.Stdin = strings.NewReader("y\n")
	if code := h.run("pair", "--server", srv.URL, "--discover", "claude"); code != 0 {
		t.Fatalf("pair = %d: %s", code, h.err)
	}
	if strings.Contains(h.out.String(), "[Y/n]") {
		t.Errorf("asked although --discover was given:\n%s", h.out)
	}
	if got, _ := discoverIn(t, h); !reflect.DeepEqual(got, []string{"claude"}) {
		t.Errorf("discover = %v", got)
	}

	// pair --force does not ask again and keeps the earlier answer.
	h.app.Stdin = strings.NewReader("n\n")
	if code := h.run("pair", "--server", srv.URL, "--force"); code != 0 {
		t.Fatalf("pair --force = %d: %s", code, h.err)
	}
	if strings.Contains(h.out.String(), "[Y/n]") {
		t.Errorf("asked again on --force:\n%s", h.out)
	}
	if got, _ := discoverIn(t, h); !reflect.DeepEqual(got, []string{"claude"}) {
		t.Errorf("discover after --force = %v", got)
	}

	// An explicit --discover changes it.
	if code := h.run("pair", "--server", srv.URL, "--force", "--discover=none"); code != 0 {
		t.Fatalf("pair --discover=none = %d: %s", code, h.err)
	}
	if got, ok := discoverIn(t, h); !ok || len(got) != 0 {
		t.Errorf("discover after none = %v (set %v)", got, ok)
	}
	if code := h.run("status"); code != 0 || !strings.Contains(h.out.String(), "Discovery:   off") {
		t.Errorf("status = %d:\n%s", code, h.out)
	}

	if code := h.run("pair", "--server", srv.URL, "--force", "--discover", "gitlab"); code != exitUsage {
		t.Errorf("--discover gitlab = %d", code)
	}
}

func TestStatusShowsTheRestoredSessions(t *testing.T) {
	h := newHarness(t, "linux")
	p, err := config.Resolve("")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	_ = p.SaveState(&config.State{Connection: "cable", Running: []string{"42"}, Resumed: []config.ResumedSession{
		{SessionID: 42, Status: "resumed"},
		{SessionID: 43, Status: "failed", Reason: "could not resume: its worktree is gone"},
	}, Bindings: []config.BindingState{
		{RunnerID: 1, Project: "p", Codebase: "a", PermissionMode: "auto", PermissionFrom: "collie", FullLowered: true},
		{RunnerID: 2, Project: "p", Codebase: "b", PermissionMode: "auto", PermissionFrom: "collie"},
		{RunnerID: 3, Project: "p", Codebase: "c", PermissionMode: "full", PermissionFrom: "pin", Pinned: true},
	}})
	unlock, err := agent.Lock(p) // a run holds the profile
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	h.run("status")
	for _, want := range []string{"Restored:    session #42 resumed", "Restored:    session #43 failed: could not resume: its worktree is gone",
		"#1 p/a, permissions auto (poimo asked for full; only this machine's config.json can set it)\n",
		"#2 p/b, permissions auto\n", "#3 p/c (pinned), permissions full from the pin\n"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, h.out)
		}
	}
}

func TestServiceStartStopRestart(t *testing.T) {
	h := newHarness(t, "linux")
	if code := h.run("restart"); code == 0 || !strings.Contains(h.err.String(), "not paired") {
		t.Errorf("restart of an unpaired profile = %d: %s", code, h.err)
	}
	srv := collieServer(t, nil)
	h.run("pair", "--server", srv.URL)
	if code := h.run("service", "restart"); code == 0 || !strings.Contains(h.err.String(), "service install") {
		t.Errorf("restart before install = %d: %s", code, h.err)
	}
	if code := h.run("service", "install"); code != 0 {
		t.Fatalf("service install = %d: %s", code, h.err)
	}
	h.commands = nil
	for _, args := range [][]string{{"service", "stop"}, {"service", "start"}, {"restart"}, {"stop"}, {"start"}} {
		if code := h.run(args...); code != 0 {
			t.Fatalf("%v = %d: %s", args, code, h.err)
		}
	}
	want := []string{
		"systemctl --user stop poimo-agent.service",
		"systemctl --user start poimo-agent.service",
		"systemctl --user restart poimo-agent.service",
		"systemctl --user stop poimo-agent.service",
		"systemctl --user start poimo-agent.service",
	}
	if strings.Join(h.commands, "\n") != strings.Join(want, "\n") {
		t.Errorf("commands:\n%s", strings.Join(h.commands, "\n"))
	}
	if code := h.run("service", "bogus"); code != exitUsage {
		t.Errorf("service bogus = %d", code)
	}
}

// lingerHarness is a paired linux harness whose loginctl reports lingering as linger and answers enable-linger with
// enableOut, failing when enableFails.
func lingerHarness(t *testing.T, linger, enableOut string, enableFails bool) *harness {
	t.Helper()
	h := newHarness(t, "linux")
	srv := collieServer(t, nil)
	if code := h.run("pair", "--server", srv.URL); code != 0 {
		t.Fatalf("pair = %d: %s", code, h.err)
	}
	h.app.Commander = func(name string, args ...string) (string, error) {
		line := strings.Join(append([]string{name}, args...), " ")
		h.commands = append(h.commands, line)
		switch line {
		case "loginctl show-user 501 --property=Linger --value":
			return linger, nil
		case "loginctl enable-linger 501":
			if enableFails {
				return enableOut, errors.New("exit status 1")
			}
			return enableOut, nil
		}
		return "", nil
	}
	h.commands = nil
	h.out.Reset()
	h.err.Reset()
	return h
}

func TestSystemdInstallTurnsOnLinger(t *testing.T) {
	h := lingerHarness(t, "no", "", false)
	if code := h.run("service", "install"); code != 0 {
		t.Fatalf("service install = %d: %s", code, h.err)
	}
	if !strings.Contains(strings.Join(h.commands, "\n"), "loginctl enable-linger 501") {
		t.Errorf("commands:\n%s", strings.Join(h.commands, "\n"))
	}
	if !strings.Contains(h.out.String(), "Turned on lingering") {
		t.Errorf("out:\n%s", h.out)
	}
}

func TestSystemdInstallLeavesLingerAloneWhenOn(t *testing.T) {
	h := lingerHarness(t, "yes", "", false)
	if code := h.run("service", "install"); code != 0 {
		t.Fatalf("service install = %d: %s", code, h.err)
	}
	if strings.Contains(strings.Join(h.commands, "\n"), "enable-linger") {
		t.Errorf("commands:\n%s", strings.Join(h.commands, "\n"))
	}
	if strings.Contains(h.out.String()+h.err.String(), "linger") {
		t.Errorf("said something about lingering:\n%s%s", h.out, h.err)
	}
}

func TestSystemdInstallWarnsWhenLingerCannotBeTurnedOn(t *testing.T) {
	h := lingerHarness(t, "no", "Could not enable linger: Access denied", true)
	t.Setenv("USER", "ana")
	if code := h.run("service", "install"); code != 0 {
		t.Fatalf("service install = %d (the install itself worked): %s", code, h.err)
	}
	for _, want := range []string{"could not turn on lingering", "Access denied", "sudo loginctl enable-linger ana"} {
		if !strings.Contains(h.err.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, h.err)
		}
	}
}

func TestSystemdInstallNoLinger(t *testing.T) {
	h := lingerHarness(t, "no", "", false)
	if code := h.run("service", "install", "--no-linger"); code != 0 {
		t.Fatalf("service install --no-linger = %d: %s", code, h.err)
	}
	if strings.Contains(strings.Join(h.commands, "\n"), "enable-linger") {
		t.Errorf("commands:\n%s", strings.Join(h.commands, "\n"))
	}
	if !strings.Contains(h.out.String(), "Lingering left off") {
		t.Errorf("out:\n%s", h.out)
	}
}

func TestServiceStatusWarnsWhenLingerIsOff(t *testing.T) {
	h := lingerHarness(t, "no", "", false)
	if code := h.run("service", "install", "--no-linger"); code != 0 {
		t.Fatalf("service install = %d: %s", code, h.err)
	}
	h.out.Reset()
	h.run("service", "status")
	if !strings.Contains(h.out.String(), "Warning: lingering is off") {
		t.Errorf("service status:\n%s", h.out)
	}
	h.out.Reset()
	h.run("status")
	if !strings.Contains(h.out.String(), "warning: lingering is off") {
		t.Errorf("status:\n%s", h.out)
	}
}

func TestStatusShowsWhyTheRunningAgentCannotUseGitOrReadAFolder(t *testing.T) {
	h := newHarness(t, "darwin")
	p, err := config.Resolve("")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	_ = p.SaveState(&config.State{
		Connection: "cable",
		Git: &config.GitState{Path: "/usr/bin/git", CheckedAt: time.Now(),
			Error: "`git --version` failed: fatal: unable to access '/Volumes/Ext/gitconfig': Operation not permitted"},
		Skipped: []config.SkippedFolder{{Path: "/Users/m/.openclaw/workspace", Source: "claude", Reason: "blocked: reading it did not finish in 10s"}},
	})
	unlock, err := agent.Lock(p) // a run holds the profile
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	// The terminal's own check would pass: what counts is the running agent's.
	h.run("status")
	for _, want := range []string{
		"Repos:       none matching a codebase",
		"Skipped:     /Users/m/.openclaw/workspace (claude): blocked: reading it did not finish in 10s",
		"Git:         not working: `git --version` failed: fatal: unable to access '/Volumes/Ext/gitconfig': Operation not permitted (checked by the running agent",
		"fix: macOS is probably keeping poimo-agent from reading it: add /usr/local/bin/poimo-agent in System Settings > Privacy & Security > Full Disk Access",
	} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, h.out)
		}
	}
}

func TestStatusChecksGitFromTheTerminalWhenNoAgentRuns(t *testing.T) {
	h := newHarness(t, "linux")
	h.run("status")
	if want := "Git:         git version 2.50.1 at /usr/bin/git (checked from this terminal; the service runs with its own PATH and permissions)"; !strings.Contains(h.out.String(), want) {
		t.Errorf("status lacks %q:\n%s", want, h.out)
	}
	h.app.CheckGit = func(context.Context) discovery.GitCheck {
		return discovery.GitCheck{Error: "git is not installed, or not in poimo-agent's PATH"}
	}
	h.run("status")
	for _, want := range []string{"Git:         not working: git is not installed", "fix: install git, then run `poimo-agent service install`"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, h.out)
		}
	}
}

func TestStatusShowsWhetherGhHasTheStackExtension(t *testing.T) {
	h := newHarness(t, "linux")
	h.run("status")
	if want := "GitHub CLI:  gh version 2.83.0 (2026-11-20) at /opt/homebrew/bin/gh, with gh-stack (checked from this terminal"; !strings.Contains(h.out.String(), want) {
		t.Errorf("status lacks %q:\n%s", want, h.out)
	}
	h.app.CheckGh = func(context.Context) discovery.GhCheck {
		return discovery.GhCheck{Path: "/opt/homebrew/bin/gh", Version: "gh version 2.83.0 (2026-11-20)"}
	}
	h.run("status")
	for _, want := range []string{"GitHub CLI:  gh version 2.83.0 (2026-11-20) at /opt/homebrew/bin/gh, without the gh-stack extension", "fix: gh extension install github/gh-stack"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, h.out)
		}
	}
}

func TestStatusShowsTheRunningAgentsGhCheck(t *testing.T) {
	h := newHarness(t, "darwin")
	p, err := config.Resolve("")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	_ = p.SaveState(&config.State{Connection: "cable", Gh: &config.GhState{Error: "gh is not installed, or not in poimo-agent's PATH", CheckedAt: time.Now()}})
	unlock, err := agent.Lock(p)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	// The terminal's own check would pass: what counts is the running agent's.
	h.run("status")
	for _, want := range []string{"GitHub CLI:  not working: gh is not installed, or not in poimo-agent's PATH (checked by the running agent", "fix: install the GitHub CLI"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, h.out)
		}
	}
}

func TestStatusShowsEachAgent(t *testing.T) {
	h := newHarness(t, "linux")
	status := func(want ...string) {
		t.Helper()
		h.run("status")
		for _, w := range want {
			if !strings.Contains(h.out.String(), w) {
				t.Errorf("status lacks %q:\n%s", w, h.out)
			}
		}
	}
	const grok = "Agent:       Grok Build (formerly Cursor CLI): "
	status(grok+"not installed", "fix: curl -fsSL https://x.ai/cli/unified/install.sh | bash", "Agent:       Claude Code: not installed", "Agent:       Codex: not installed")

	h.app.FindAgents = func(context.Context) []machine.Agent {
		return []machine.Agent{{Name: "claude", Version: "2.1.0"}, {Name: "grok", Version: "grok 2.0.21"}}
	}
	status(grok+"ready, grok 2.0.21", "Agent:       Claude Code: ready, 2.1.0")

	h.app.CheckLogin = func(_ context.Context, agent string) discovery.LoginCheck {
		if agent == "grok" {
			return discovery.LoginCheck{Status: discovery.LoginFailed, Message: "grok is not signed in (grok whoami)"}
		}
		return discovery.LoginCheck{Status: discovery.LoginUnknown, Message: "no answer"}
	}
	status(grok+"not signed in", "fix: grok login\n", "Claude Code: installed, 2.1.0; its sign-in could not be checked: no answer")

	// With an agent running, what it saw counts, with why it runs no Grok session.
	p, err := config.Resolve("")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	_ = p.SaveState(&config.State{Connection: "cable", Agents: []config.AgentState{{Name: "grok", Installed: true, Version: "grok 2.0.21", Login: "ok",
		Blocked: "Grok's background process started with --hosted-mcp-routing"}}})
	unlock, err := agent.Lock(p)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	status(grok + "runs no sessions: Grok's background process started with --hosted-mcp-routing")
}
