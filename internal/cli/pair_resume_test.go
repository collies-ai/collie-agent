package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/collies-ai/collie-agent/internal/pairing"
)

// deviceServer answers the device flow as collie does: every request gets its own code, the person's answer to it is
// kept in answers, and the first poll after an approval creates the machine, once.
type deviceServer struct {
	*httptest.Server
	mu       sync.Mutex
	issued   int
	answers  map[string]string // device code → "", approved, denied, expired or redeemed
	machines int
	polls    int
}

func newDeviceServer(t *testing.T) *deviceServer {
	t.Helper()
	d := &deviceServer{answers: map[string]string{}}
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		d.mu.Lock()
		defer d.mu.Unlock()
		if r.URL.Path == "/oauth/device_authorization" {
			d.issued++
			d.answers[deviceCode(d.issued)] = ""
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code": deviceCode(d.issued), "user_code": fmt.Sprintf("CODE-%d", d.issued),
				"verification_uri": "https://collie.test/device", "verification_uri_complete": completeLink(d.issued),
				"expires_in": 600, "interval": 5,
			})
			return
		}
		d.polls++
		code := r.PostForm.Get("device_code")
		answer, known := d.answers[code]
		fail := func(e string) {
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": e})
		}
		switch {
		case !known || answer == "redeemed":
			fail("invalid_grant")
		case answer == "denied":
			fail("access_denied")
		case answer == "expired":
			fail("expired_token")
		case answer == "approved":
			d.answers[code] = "redeemed"
			d.machines++
			_ = json.NewEncoder(w).Encode(map[string]any{"machine_id": d.machines, "machine_token": "machine-secret"})
		default:
			fail("authorization_pending")
		}
	}))
	t.Cleanup(d.Close)
	return d
}

func deviceCode(n int) string { return fmt.Sprintf("device-secret-%d", n) }
func completeLink(n int) string {
	return fmt.Sprintf("https://collie.test/device?user_code=CODE-%d", n)
}

func (d *deviceServer) answer(n int, a string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.answers[deviceCode(n)] = a
}

func (d *deviceServer) counts() (issued, machines int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.issued, d.machines
}

func (h *harness) pendingPath() string { return filepath.Join(h.base, "poimo-agent", "pairing.json") }

func (h *harness) wantNoPending(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(h.pendingPath()); !os.IsNotExist(err) {
		t.Errorf("the saved request is still there (%v)", err)
	}
}

// interruptedPair runs pair and stops it, as a signal does, at its nth wait.
func (h *harness) interruptedPair(t *testing.T, n int, args ...string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := h.app.PairingClient
	defer func() { h.app.Context, h.app.PairingClient = context.Background(), client }()
	h.app.Context = ctx
	h.app.PairingClient = func(server string) *pairing.Client {
		c := pairing.NewClient(server)
		c.Sleep = func(ctx context.Context, _ time.Duration) error {
			if n--; n <= 0 {
				cancel()
			}
			return ctx.Err()
		}
		return c
	}
	if code := h.run(append([]string{"pair"}, args...)...); code != exitError || !strings.Contains(h.err.String(), "pairing cancelled") {
		t.Fatalf("interrupted pair = %d: %s", code, h.err)
	}
}

func TestPairGoesOnWithTheSameLinkAfterItWasStopped(t *testing.T) {
	h := newHarness(t, "linux")
	d := newDeviceServer(t)
	h.interruptedPair(t, 3, "--no-browser", "--server", d.URL)
	if !strings.Contains(h.out.String(), "Or open "+completeLink(1)+"\n") {
		t.Fatalf("no link:\n%s", h.out)
	}
	info, err := os.Stat(h.pendingPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("saved request mode = %o", info.Mode().Perm())
	}

	// The person approves while no pair is running.
	d.answer(1, "approved")
	if code := h.run("pair", "--no-browser", "--server", d.URL); code != exitOK {
		t.Fatalf("pair = %d: %s", code, h.err)
	}
	if out := h.out.String(); !strings.Contains(out, "Or open "+completeLink(1)+"\n") || !strings.Contains(out, "CODE-1") || !strings.Contains(out, "Paired as machine #1.") {
		t.Errorf("second pair:\n%s", out)
	}
	if issued, machines := d.counts(); issued != 1 || machines != 1 {
		t.Errorf("%d requests and %d machines, want 1 and 1", issued, machines)
	}
	h.wantNoPending(t)

	// Paired: refused as before, with no new request.
	if code := h.run("pair", "--server", d.URL); code != exitError || !strings.Contains(h.err.String(), "--force") {
		t.Errorf("pair when paired = %d: %s", code, h.err)
	}
	// --force asks for a new one, since the first was used.
	h.interruptedPair(t, 1, "--force", "--server", d.URL)
	d.answer(2, "approved")
	if code := h.run("pair", "--force", "--server", d.URL); code != exitOK || !strings.Contains(h.out.String(), completeLink(2)) {
		t.Errorf("pair --force = %d:\n%s%s", code, h.out, h.err)
	}
	if issued, machines := d.counts(); issued != 2 || machines != 2 {
		t.Errorf("%d requests and %d machines, want 2 and 2", issued, machines)
	}
}

func TestPairStartsANewRequestWhenTheSavedOneIsOver(t *testing.T) {
	for _, answer := range []string{"denied", "expired", "redeemed"} {
		t.Run(answer, func(t *testing.T) {
			h := newHarness(t, "linux")
			d := newDeviceServer(t)
			h.interruptedPair(t, 1, "--server", d.URL)
			d.answer(1, answer)
			// The pair that finds out says so and forgets the request.
			if code := h.run("pair", "--server", d.URL); code != exitError {
				t.Fatalf("pair = %d:\n%s", code, h.out)
			}
			h.wantNoPending(t)
			d.answer(2, "approved")
			h.wantNewRequest(t, d)
		})
	}

	t.Run("expired by the clock", func(t *testing.T) {
		h := newHarness(t, "linux")
		d := newDeviceServer(t)
		h.interruptedPair(t, 1, "--server", d.URL)
		p, _ := config.Resolve("")
		r, err := p.LoadPendingPairing()
		if err != nil {
			t.Fatal(err)
		}
		r.ExpiresAt = time.Now().Add(-time.Second)
		if err := p.SavePendingPairing(r); err != nil {
			t.Fatal(err)
		}
		h.wantNewRequest(t, d)
	})

	t.Run("unreadable", func(t *testing.T) {
		h := newHarness(t, "linux")
		d := newDeviceServer(t)
		h.interruptedPair(t, 1, "--server", d.URL)
		if err := os.WriteFile(h.pendingPath(), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.wantNewRequest(t, d)
	})
}

// wantNewRequest approves the second request and checks that pair makes it and pairs with it.
func (h *harness) wantNewRequest(t *testing.T, d *deviceServer) {
	t.Helper()
	h.interruptedPair(t, 1, "--server", d.URL)
	if out := h.out.String(); !strings.Contains(out, completeLink(2)) || strings.Contains(out, "CODE-1") {
		t.Fatalf("not a new request:\n%s", out)
	}
	d.answer(2, "approved")
	if code := h.run("pair", "--server", d.URL); code != exitOK {
		t.Fatalf("pair = %d: %s", code, h.err)
	}
	if issued, machines := d.counts(); issued != 2 || machines != 1 {
		t.Errorf("%d requests and %d machines, want 2 and 1", issued, machines)
	}
	h.wantNoPending(t)
}

func TestPairNeverUsesASavedRequestOfAnotherServer(t *testing.T) {
	h := newHarness(t, "linux")
	one, two := newDeviceServer(t), newDeviceServer(t)
	h.interruptedPair(t, 1, "--server", one.URL)
	two.mu.Lock()
	two.issued = 6 // so its codes differ from the first server's
	two.mu.Unlock()
	h.interruptedPair(t, 2, "--server", two.URL)
	if out := h.out.String(); !strings.Contains(out, completeLink(7)) || strings.Contains(out, "CODE-1") {
		t.Fatalf("pair with another server:\n%s", out)
	}
	two.mu.Lock()
	_, leaked := two.answers[deviceCode(1)]
	two.mu.Unlock()
	if leaked {
		t.Error("the first server's code reached the second")
	}
	two.answer(7, "approved")
	if code := h.run("pair", "--server", two.URL); code != exitOK {
		t.Fatalf("pair = %d: %s", code, h.err)
	}
	p, _ := config.Resolve("")
	if c, err := p.LoadCredentials(); err != nil || c.Server != two.URL {
		t.Errorf("credentials = %+v, %v", c, err)
	}
	h.wantNoPending(t)
}

func TestPairTimeout(t *testing.T) {
	h := newHarness(t, "linux")
	d := newDeviceServer(t)
	for range 3 {
		if code := h.run("pair", "--no-browser", "--discover", "none", "--timeout", "10ms", "--server", d.URL); code != exitWaiting {
			t.Fatalf("pair --timeout = %d, want %d: %s", code, exitWaiting, h.err)
		}
		if !strings.Contains(h.out.String(), completeLink(1)) || !strings.Contains(h.err.String(), "still waiting") {
			t.Errorf("output:\n%s%s", h.out, h.err)
		}
	}
	if exitWaiting != 3 {
		t.Errorf("exitWaiting = %d: poimo's setup guide relies on 3", exitWaiting)
	}
	// Once the next poll is due, even a wait shorter than the interval gets the answer.
	p, _ := config.Resolve("")
	r, err := p.LoadPendingPairing()
	if err != nil || r == nil {
		t.Fatalf("saved request = %v, %v", r, err)
	}
	r.NextPollAt = time.Now().Add(-time.Second)
	_ = p.SavePendingPairing(r)
	d.answer(1, "approved")
	if code := h.run("pair", "--no-browser", "--discover", "none", "--timeout", "10ms", "--server", d.URL); code != exitOK {
		t.Fatalf("pair --timeout after the approval = %d: %s", code, h.err)
	}
	h.wantNoPending(t)

	for _, bad := range []string{"0", "-1s", "soon"} {
		if code := h.run("pair", "--force", "--timeout", bad, "--server", d.URL); code != exitUsage {
			t.Errorf("--timeout %s = %d, want %d", bad, code, exitUsage)
		}
	}
}

func TestPairPrintsTheCompleteLinkAlsoWithABrowser(t *testing.T) {
	h := newHarness(t, "linux")
	d := newDeviceServer(t)
	h.interruptedPair(t, 1, "--server", d.URL)
	if len(h.opened) != 1 || !strings.Contains(h.out.String(), "Or open "+completeLink(1)+"\n") || !strings.Contains(h.out.String(), "Opened your browser") {
		t.Errorf("opened %v:\n%s", h.opened, h.out)
	}
}

func TestTwoPairsAtOnceMakeOnePairing(t *testing.T) {
	h := newHarness(t, "linux")
	d := newDeviceServer(t)
	waiting, goOn := make(chan struct{}), make(chan struct{})
	first := *h.app
	var firstOut bytes.Buffer
	first.Stdout, first.Stderr = &firstOut, &firstOut
	first.PairingClient = func(server string) *pairing.Client {
		c := pairing.NewClient(server)
		c.Sleep = func(context.Context, time.Duration) error { close(waiting); <-goOn; return nil }
		return c
	}
	firstCode := make(chan int)
	go func() { firstCode <- first.Run([]string{"pair", "--no-browser", "--server", d.URL}) }()
	<-waiting

	// A second one shows the same link and does not poll.
	if code := h.run("pair", "--no-browser", "--timeout", "10ms", "--server", d.URL); code != exitWaiting || !strings.Contains(h.out.String(), completeLink(1)) {
		t.Errorf("second pair = %d:\n%s%s", code, h.out, h.err)
	}
	if code := h.run("pair", "--no-browser", "--server", "https://other.test"); code != exitError || !strings.Contains(h.err.String(), "another `poimo-agent pair`") {
		t.Errorf("pair with another server = %d: %s", code, h.err)
	}

	// Left waiting, it ends well when the first one pairs.
	d.answer(1, "approved")
	var once sync.Once
	h.app.RunSleep = func(context.Context, time.Duration) error {
		once.Do(func() { close(goOn) })
		time.Sleep(time.Millisecond)
		return nil
	}
	if code := h.run("pair", "--no-browser", "--server", d.URL); code != exitOK || !strings.Contains(h.out.String(), "Paired as machine #1.") {
		t.Errorf("second pair = %d:\n%s%s", code, h.out, h.err)
	}
	if code := <-firstCode; code != exitOK {
		t.Errorf("first pair = %d:\n%s", code, &firstOut)
	}
	if issued, machines := d.counts(); issued != 1 || machines != 1 {
		t.Errorf("%d requests and %d machines, want 1 and 1", issued, machines)
	}
}

func TestUnpairForgetsTheSavedRequest(t *testing.T) {
	h := newHarness(t, "linux")
	d := newDeviceServer(t)
	h.interruptedPair(t, 1, "--server", d.URL)
	if code := h.run("unpair"); code != exitOK {
		t.Fatalf("unpair = %d: %s", code, h.err)
	}
	h.wantNoPending(t)
}

// statusJSON runs status --json and checks what holds for every state: exit 0, one JSON object with exactly the
// documented fields, and no secret.
func (h *harness) statusJSON(t *testing.T) map[string]any {
	t.Helper()
	if code := h.run("status", "--json"); code != exitOK {
		t.Fatalf("status --json = %d: %s", code, h.err)
	}
	for _, secret := range []string{"machine-secret", "device-secret", "CODE-"} {
		if strings.Contains(h.out.String()+h.err.String(), secret) {
			t.Errorf("status --json prints %q:\n%s", secret, h.out)
		}
	}
	var got map[string]any
	if err := json.Unmarshal(h.out.Bytes(), &got); err != nil {
		t.Fatalf("%v:\n%s", err, h.out)
	}
	fields := []string{"version", "paired", "server", "machine", "running", "revoked", "last_heartbeat", "roots", "repos", "cloning", "clones", "agents", "browser", "qa_accounts", "qa_passkeys", "qa_store", "service"}
	for _, k := range fields {
		if _, ok := got[k]; !ok {
			t.Errorf("no %q:\n%s", k, h.out)
		}
	}
	if len(got) != len(fields) {
		t.Errorf("%d fields, want %d:\n%s", len(got), len(fields), h.out)
	}
	return got
}

func TestStatusJSON(t *testing.T) {
	h := newHarness(t, "linux")
	d := newDeviceServer(t)
	h.app.FindAgents = func(context.Context) []machine.Agent { return []machine.Agent{{Name: "claude", Version: "2.1.0"}} }
	h.app.CheckLogin = func(context.Context, string) discovery.LoginCheck {
		return discovery.LoginCheck{Status: discovery.LoginOK}
	}

	// Never paired, and then with a request waiting.
	check := func(want map[string]any) map[string]any {
		t.Helper()
		got := h.statusJSON(t)
		for k, v := range want {
			if fmt.Sprint(got[k]) != fmt.Sprint(v) {
				t.Errorf("%s = %v, want %v", k, got[k], v)
			}
		}
		return got
	}
	unpaired := map[string]any{"paired": false, "server": nil, "machine": nil, "running": false, "revoked": false, "last_heartbeat": nil, "roots": []any{}, "repos": 0}
	got := check(unpaired)
	if s := got["service"].(map[string]any); s["installed"] != false || s["name"] != "poimo-agent.service" {
		t.Errorf("service = %v", s)
	}
	if a := got["agents"].([]any); len(a) != len(discovery.KnownAgents) || fmt.Sprint(a[0]) != "map[installed:true login:ok name:claude version:2.1.0]" {
		t.Errorf("agents = %v", a)
	}
	h.interruptedPair(t, 1, "--server", d.URL)
	check(unpaired)

	// Paired, with the service's run holding the profile.
	d.answer(1, "approved")
	if code := h.run("pair", "--server", d.URL); code != exitOK {
		t.Fatalf("pair = %d: %s", code, h.err)
	}
	root := t.TempDir()
	h.run("roots", "add", root)
	p, _ := config.Resolve("")
	at := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	paired := map[string]any{"paired": true, "server": d.URL, "machine": map[string]any{"id": 1, "name": "ana-mbp"}, "roots": []any{root}}
	check(paired)
	if err := p.SaveState(&config.State{MachineID: "1", LastHeartbeatAt: at, Repos: 2}); err != nil {
		t.Fatal(err)
	}
	unlock, err := agent.Lock(p)
	if err != nil {
		t.Fatal(err)
	}
	check(paired)
	check(map[string]any{"running": true, "revoked": false, "last_heartbeat": "2026-12-27T10:00:00Z", "repos": 2})
	unlock()

	// Revoked, and the same state file once another machine is paired.
	_ = p.SaveState(&config.State{MachineID: "1", LastHeartbeatAt: at, Repos: 2, Revoked: true})
	check(map[string]any{"paired": true, "running": false, "revoked": true})
	_ = p.SaveState(&config.State{MachineID: "9", LastHeartbeatAt: at, Repos: 2, Revoked: true})
	check(map[string]any{"paired": true, "revoked": false, "last_heartbeat": nil, "repos": 0})

	// A state that cannot be read is an error, not an answer.
	if err := os.WriteFile(p.SettingsPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := h.run("status", "--json"); code != exitError || h.out.Len() != 0 {
		t.Errorf("status --json with a broken config.json = %d:\n%s", code, h.out)
	}
}

// What --clone said counts for the link, whichever `pair` ends the pairing.
func TestAResumedPairKeepsWhatCloneSaid(t *testing.T) {
	const on, off = "clones the repositories", "will not clone"
	for name, tc := range map[string]struct {
		before string   // config.json, "" for none
		first  []string // of the pair that is stopped
		then   []string // a command in between
		second []string // of the pair that ends it
		says   string
		want   string
	}{
		"off":                     {"", []string{"--clone", "off"}, nil, nil, off, "false"},
		"owners":                  {"", []string{"--clone", "acme,you"}, nil, nil, on + " of acme, you", `["acme","you"]`},
		"on, over config.json":    {`{"clone_repos":false}`, []string{"--clone", "on"}, nil, nil, on, "true"},
		"nothing":                 {"", nil, nil, nil, on, "true"},
		"said again":              {"", []string{"--clone", "off"}, nil, []string{"--clone", "acme"}, on + " of acme", `["acme"]`},
		"said the second time":    {"", nil, nil, []string{"--clone", "off"}, off, "false"},
		"clones on in between":    {"", []string{"--clone", "off"}, []string{"clones", "on"}, nil, on, "true"},
		"clones off in between":   {"", []string{"--clone", "on"}, []string{"clones", "off"}, nil, off, "false"},
		"stopped a second time":   {"", []string{"--clone", "off"}, []string{"pair"}, nil, off, "false"},
		"said again, and stopped": {"", []string{"--clone", "on"}, []string{"pair", "--clone", "off"}, nil, off, "false"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, "linux")
			d := newDeviceServer(t)
			p, err := config.Resolve("")
			if err != nil {
				t.Fatal(err)
			}
			if tc.before != "" {
				if err := p.EnsureDir(); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p.SettingsPath(), []byte(tc.before), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			common := []string{"--no-browser", "--server", d.URL}
			h.interruptedPair(t, 2, append(tc.first, common...)...)
			switch {
			case len(tc.then) > 0 && tc.then[0] == "pair":
				h.interruptedPair(t, 2, append(tc.then[1:], common...)...)
			case len(tc.then) > 0:
				if code := h.run(tc.then...); code != exitOK {
					t.Fatalf("%v = %d: %s", tc.then, code, h.err)
				}
			}
			d.answer(1, "approved")
			if code := h.run(append(append([]string{"pair"}, tc.second...), common...)...); code != exitOK {
				t.Fatalf("pair = %d: %s", code, h.err)
			}
			if issued, _ := d.counts(); issued != 1 {
				t.Errorf("%d requests, want the first one only", issued)
			}
			out := h.out.String()
			if told, link := strings.Index(out, tc.says), strings.Index(out, "To pair "); told < 0 || told > link {
				t.Errorf("%q is not said before the link:\n%s", tc.says, out)
			}
			b, _ := os.ReadFile(p.SettingsPath())
			var got struct {
				CloneRepos json.RawMessage `json:"clone_repos"`
			}
			var flat bytes.Buffer
			if err := json.Unmarshal(b, &got); err != nil || json.Compact(&flat, got.CloneRepos) != nil || flat.String() != tc.want {
				t.Errorf("clone_repos = %s, want %s", got.CloneRepos, tc.want)
			}
		})
	}
}
