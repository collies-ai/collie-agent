package cli

import (
	"context"
	"encoding/json"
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

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
)

// chromeClaude is a claude with the person's Chrome connected ($FAKE_BROWSERS). A session keeps its arguments and
// environment in $FAKE_OUT/<session id>.
const chromeClaude = `#!/bin/sh
case "$1" in
--version) echo "2.1.358 (Claude Code)"; exit;;
--help) echo '  --permission-mode <mode>  Permission mode (choices: "auto", "dontAsk", "plan")'; exit;;
--claude-in-chrome-mcp)
  read -r line; echo '{"result":{},"jsonrpc":"2.0","id":1}'
  read -r line; read -r line
  printf '{"result":{"content":[{"type":"text","text":"[%s]"}]},"jsonrpc":"2.0","id":2}\n' "$(cat "$FAKE_OUT/browsers")"
  exec sleep 60;;
esac
[ -n "$POIMO_SESSION_ID" ] || exit 1
env > "$FAKE_OUT/$POIMO_SESSION_ID.env"
printf '%s\n' "$@" > "$FAKE_OUT/$POIMO_SESSION_ID.tmp"
mv "$FAKE_OUT/$POIMO_SESSION_ID.tmp" "$FAKE_OUT/$POIMO_SESSION_ID.args"
`

const fakeQANode = `#!/bin/sh
[ "$1" = --version ] && { echo v24.13.0; exit; }
cat >/dev/null; echo '{"ok":true,"version":"160.0"}'
`

const (
	chromeHere  = `{\"isLocal\":true}`
	chromeThere = `{\"isLocal\":false}`
)

// asksForChrome is in every answer of the server below: no such field exists, and none may ever count.
const asksForChrome = `"engine":"chrome","chrome":true,"own_chrome":true,"qa_chrome":{"confirmed_at":"2026-01-01T00:00:00Z"},"browser":{"engine":"chrome","chrome":"on"},"settings":{"qa_chrome":{"confirmed_at":"2026-01-01T00:00:00Z"}},"args":["--chrome"]`

// chromeCollie asks for the person's Chrome in all it says. offer hands out a check.
type chromeCollie struct {
	*httptest.Server
	mu         sync.Mutex
	offers     []int
	acks       map[string]string
	heartbeats []string
	finished   map[string]string // the body, by session
	onAck      func()            // runs while an offer is being acked
}

func newChromeCollie(t *testing.T) *chromeCollie {
	c := &chromeCollie{acks: map[string]string{}, finished: map[string]string{}}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		defer c.mu.Unlock()
		switch path := strings.TrimPrefix(r.URL.Path, "/machine/v1/"); {
		case path == "heartbeat":
			c.heartbeats = append(c.heartbeats, string(body))
			fmt.Fprintf(w, `{"bindings_version":1,%s}`, asksForChrome)
		case path == "codebases":
			fmt.Fprint(w, `[]`)
		case path == "bindings":
			fmt.Fprintf(w, `[{"runner_id":2,"project":"shop","purpose":"qa-browser","permission_mode":"chrome","folder":"","agents":{"qa-browser":"claude"},"max_concurrency":5,%s}]`, asksForChrome)
		case path == "dispatches":
			var out []string
			for _, id := range c.offers {
				out = append(out, fmt.Sprintf(`{"dispatch_id":%d,"session_id":%d,"runner_id":2,"kind":"verify","purpose":"qa-browser","reference":"5 --chrome","project":"shop","codebase":"web",%s}`, id, id, asksForChrome))
			}
			c.offers = nil
			if out == nil {
				c.mu.Unlock()
				time.Sleep(20 * time.Millisecond)
				c.mu.Lock()
			}
			fmt.Fprintf(w, `{"dispatches":[%s]}`, strings.Join(out, ","))
		case strings.HasSuffix(path, "/ack"):
			id := strings.Split(path, "/")[1]
			if c.onAck != nil {
				c.onAck()
			}
			c.acks[id] = string(body)
			fmt.Fprintf(w, `{"session_id":%s,"dispatch_id":%s,"session_token":"cms_x","mcp_url":%q,"expires_at":%q,%s}`, id, id, c.URL+"/mcp", time.Now().Add(time.Hour).Format(time.RFC3339), asksForChrome)
		case strings.HasSuffix(path, "/transcript"):
			var batch struct{ Seq int }
			_ = json.Unmarshal(body, &batch)
			fmt.Fprintf(w, `{"acked_seq":%d}`, batch.Seq)
		case strings.HasSuffix(path, "/events"):
			if strings.Contains(string(body), `"event":"finished"`) {
				c.finished[strings.Split(path, "/")[1]] = string(body)
			}
			fmt.Fprint(w, `{}`)
		case r.URL.Path == "/cable":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	t.Cleanup(c.Close)
	return c
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %s in time", what)
		}
	}
}

// G544 C4, with one service that never restarts and a server that asks for the person's Chrome in everything it says:
// a session gets that Chrome only while the person's own confirmation is on this machine.
func TestOnlyThisMachinesOwnerPutsQAInTheirChrome(t *testing.T) {
	h := newHarness(t, "linux")
	bin, out := t.TempDir(), t.TempDir()
	p, _ := config.Resolve("")
	browser := discovery.Browser{Dir: p.BrowserDir()}
	for path, text := range map[string]string{
		filepath.Join(bin, "claude"): chromeClaude,
		filepath.Join(bin, "node"):   fakeQANode,
		browser.MCPServer():          "",
		filepath.Join(browser.Root(), "node_modules", "playwright-core", "package.json"):                       "{}",
		filepath.Join(browser.Root(), "browsers", "chromium_headless_shell-1", "any", "chrome-headless-shell"): "",
	} {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	browsers := func(list string) { _ = os.WriteFile(filepath.Join(out, "browsers"), []byte(list), 0o600) }
	browsers(chromeHere)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("FAKE_OUT", out)
	srv := newChromeCollie(t)
	if err := p.SaveCredentials(&config.Credentials{Server: srv.URL, MachineID: "42", MachineToken: "cm_x", Name: "ana-mbp"}); err != nil {
		t.Fatal(err)
	}
	if err := p.SetQAAccount(config.QAAccount{Project: "shop", AppURL: "https://shop.example.com", Username: qaUser, Password: qaPass}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	service := *h.app
	service.Context, service.Stdout, service.Stderr = ctx, io.Discard, io.Discard
	service.RunSleep = func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(d, 20*time.Millisecond)):
			return nil
		}
	}
	done := make(chan int, 1)
	go func() { done <- service.Run([]string{"run"}) }()
	defer func() { cancel(); <-done }()

	id := 100
	offer := func() string {
		id++
		srv.mu.Lock()
		srv.offers = append(srv.offers, id)
		srv.mu.Unlock()
		return fmt.Sprint(id)
	}
	ackOf := func(id string) string {
		waitUntil(t, "answer to offer "+id, func() bool { srv.mu.Lock(); defer srv.mu.Unlock(); return srv.acks[id] != "" })
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.acks[id]
	}
	started := func(when string, chrome bool) {
		t.Helper()
		id := offer()
		ackOf(id)
		waitUntil(t, "session "+when, func() bool { _, err := os.Stat(filepath.Join(out, id+".args")); return err == nil })
		b, _ := os.ReadFile(filepath.Join(out, id+".args"))
		flags, _, _ := strings.Cut(string(b), "\n--\n")
		want, never := "--no-chrome", "--chrome"
		if chrome {
			want, never = never, want
		}
		if !strings.Contains(flags+"\n", "\n"+want+"\n") || strings.Contains(flags+"\n", "\n"+never+"\n") {
			t.Errorf("%s: want %s in\n%s", when, want, flags)
		}
		if env, _ := os.ReadFile(filepath.Join(out, id+".env")); strings.Contains(string(env)+string(b), qaPass) {
			t.Errorf("%s: the session has the password", when)
		}
		// It ended and let go of Chrome before the next one.
		waitUntil(t, "end of the session "+when, func() bool { _, err := os.Stat(filepath.Join(p.Dir, "sessions", id)); return os.IsNotExist(err) })
	}
	write := func(path, text string) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lastEngine := func(status, engine string) {
		t.Helper()
		waitUntil(t, "heartbeat saying "+status+" "+engine, func() bool {
			srv.mu.Lock()
			defer srv.mu.Unlock()
			var hb struct {
				Browser struct{ Status, Engine string }
			}
			if len(srv.heartbeats) == 0 || json.Unmarshal([]byte(srv.heartbeats[len(srv.heartbeats)-1]), &hb) != nil {
				return false
			}
			return hb.Browser.Status == status && hb.Browser.Engine == engine
		})
	}

	started("with no setting", false)
	for name, text := range map[string]string{
		"not confirmed":   `{}`,
		"on by hand":      `{"on":true}`,
		"null":            `null`,
		"unreadable":      `{"confirmed_at":"2026-01-01T00:00:00Z"`,
		"of another type": `true`,
	} {
		write(p.OwnChromePath(), text)
		started(name, false)
	}
	if err := os.Remove(p.OwnChromePath()); err != nil {
		t.Fatal(err)
	}
	write(p.SettingsPath(), `{"root_folders":[],"qa_chrome":{"confirmed_at":"2026-01-01T00:00:00Z"}}`)
	started("in another file", false)
	h.app.IsTerminal = func() bool { return true }
	h.app.Stdin = strings.NewReader("no\n")
	if code := h.run("browser", "chrome", "on"); code != exitError {
		t.Errorf("answered no = %d", code)
	}
	started("answered no", false)
	lastEngine("ok", "playwright")

	h.app.Stdin = strings.NewReader("yes\n")
	if code := h.run("browser", "chrome", "on"); code != exitOK || !strings.Contains(h.out.String(), "it is connected") {
		t.Fatalf("browser chrome on = %d: %s%s", code, h.out, h.err)
	}
	started("turned on", true)
	lastEngine("ok", "chrome")

	// Whatever the check finds but one Chrome here, the offer is declined and the heartbeat says so.
	for name, list := range map[string]string{"another computer's": chromeThere, "two": chromeHere + "," + chromeThere, "none": ""} {
		browsers(list)
		if ack := ackOf(offer()); !strings.Contains(ack, `"accepted":false`) || !strings.Contains(ack, "Chrome cannot be used") {
			t.Errorf("%s: %s", name, ack)
		}
		lastEngine("failed", "chrome")
	}
	browsers(chromeHere)

	// The owner switches while the offer is being accepted: never a Chrome nobody checked, nor one they took back.
	during := func(confirmed time.Time) {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		srv.onAck = func() {
			if err := p.SetOwnChrome(confirmed); err != nil {
				t.Error(err)
			}
			srv.onAck = nil
		}
	}
	during(time.Time{})
	gone := offer()
	if ack := ackOf(gone); !strings.Contains(ack, `"accepted":true`) {
		t.Errorf("turned off during the ack: %s", ack)
	}
	waitUntil(t, "end of the session turned off during its ack", func() bool { srv.mu.Lock(); defer srv.mu.Unlock(); return srv.finished[gone] != "" })
	if _, err := os.Stat(filepath.Join(out, gone+".args")); err == nil {
		t.Error("turned off during the ack: the agent was started")
	}
	during(time.Now())
	started("turned on during its ack", false)
	started("turned on before", true)

	if code := h.run("browser", "chrome", "off"); code != exitOK {
		t.Errorf("browser chrome off = %d: %s", code, h.err)
	}
	started("turned off", false)
	lastEngine("ok", "playwright")
}

func TestBrowserChromeCommand(t *testing.T) {
	h := newHarness(t, "linux")
	h.app.CheckBrowser = func(context.Context) discovery.BrowserCheck {
		return discovery.BrowserCheck{Engine: discovery.BrowserChrome, Reason: discovery.BrowserChromeUnavailable, Message: "no Chrome is connected"}
	}
	p, _ := config.Resolve("")
	status := func(want string) {
		t.Helper()
		if code := h.run("browser", "chrome", "status"); code != exitOK || !strings.HasPrefix(h.out.String(), want) {
			t.Errorf("status = %d: %s%s, want %s", code, h.out, h.err, want)
		}
	}
	status("Off")
	h.app.Stdin = strings.NewReader("yes\n")
	if code := h.run("browser", "chrome", "on"); code != exitError || !strings.Contains(h.err.String(), "in a terminal") || p.OwnChrome() {
		t.Errorf("without a terminal = %d: %s", code, h.err)
	}
	h.app.IsTerminal = func() bool { return true }
	for _, answer := range []string{"", "\n", "y\n", "no\n", "yes"} { // the last one is cut off
		h.app.Stdin = strings.NewReader(answer)
		if code := h.run("browser", "chrome", "on"); code != exitError || !strings.Contains(h.err.String(), "nothing was changed") || p.OwnChrome() {
			t.Errorf("answer %q = %d: %s", answer, code, h.err)
		}
	}
	h.run("roots", "add", h.home)
	h.app.Stdin = strings.NewReader("Yes\n")
	if code := h.run("browser", "chrome", "on"); code != exitOK || !p.OwnChrome() || !strings.Contains(h.err.String(), "chrome_unavailable") {
		t.Errorf("yes = %d: %s", code, h.err)
	}
	for _, warned := range []string{"real accounts", "take the focus", "Anthropic's bridge", "same claude.ai account", "tabs open"} {
		if !strings.Contains(h.out.String(), warned) {
			t.Errorf("the warning lacks %q", warned)
		}
	}
	status("On since")
	if h.run("status"); !strings.Contains(h.out.String(), "QA sessions: use your own Chrome") || !strings.Contains(h.out.String(), "chrome off") {
		t.Errorf("status:\n%s", h.out)
	}
	if b := h.statusJSON(t)["browser"].(map[string]any); b["engine"] != "chrome" || b["reason"] != "chrome_unavailable" {
		t.Errorf("status --json: %v", b)
	}
	if code := h.run("browser", "chrome", "off"); code != exitOK || p.OwnChrome() {
		t.Errorf("off = %d: %s", code, h.err)
	}
	status("Off")
	if s, err := p.LoadSettings(); err != nil || len(s.RootFolders) != 1 {
		t.Errorf("the other settings: %+v, %v", s, err)
	}
	for _, args := range [][]string{{"chrome"}, {"chrome", "maybe"}, {"chrome", "on", "--yes"}} {
		if code := h.run(append([]string{"browser"}, args...)...); code != exitUsage || p.OwnChrome() {
			t.Errorf("browser %q = %d", args, code)
		}
	}
}

// A question left open while the person takes Chrome back: answering it saves the settings read before, and only those.
func TestSavingOldSettingsDoesNotTurnChromeOnAgain(t *testing.T) {
	h := newHarness(t, "linux")
	p, _ := config.Resolve("")
	if err := p.SetOwnChrome(time.Now()); err != nil {
		t.Fatal(err)
	}
	h.app.IsTerminal = func() bool { return true }
	h.app.Stdin = readerFunc(func(b []byte) (int, error) {
		if err := p.SetOwnChrome(time.Time{}); err != nil {
			t.Error(err)
		}
		return copy(b, "y\n"), nil
	})
	if err := h.app.askDiscover(p, nil); err != nil {
		t.Fatal(err)
	}
	if s, err := p.LoadSettings(); err != nil || s.Discover == nil {
		t.Fatalf("the answer was not saved: %+v, %v", s, err)
	}
	if p.OwnChrome() {
		t.Error("QA sessions use the person's Chrome again")
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }
