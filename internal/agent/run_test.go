package agent

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/session"
)

func testProfile(t *testing.T, name string) config.Profile {
	t.Helper()
	t.Setenv("COLLIE_AGENT_CONFIG_DIR", t.TempDir())
	p, err := config.Resolve(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeSleep records the waits and cancels the loop after max of them.
func fakeSleep(waits *[]time.Duration, max int, cancel func()) func(context.Context, time.Duration) error {
	return func(ctx context.Context, d time.Duration) error {
		*waits = append(*waits, d)
		if len(*waits) >= max {
			cancel()
			return context.Canceled
		}
		return nil
	}
}

func TestLoopSendsHeartbeatsAndStopsOn401(t *testing.T) {
	p := testProfile(t, "")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.URL.Path != "/machine/v1/heartbeat" || r.Method != http.MethodPost {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization = %q", got)
		}
		var hb map[string]any
		_ = json.NewDecoder(r.Body).Decode(&hb)
		for _, k := range []string{"version", "os", "max_concurrency", "agents", "running"} {
			if _, ok := hb[k]; !ok {
				t.Errorf("heartbeat lacks %q: %v", k, hb)
			}
		}
		switch n {
		case 1:
			_, _ = w.Write([]byte(`{"bindings_version": 3}`))
		case 2:
			w.WriteHeader(503)
		default:
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
		}
	}))
	defer srv.Close()

	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Runner{Profile: p, MachineID: "42", API: machine.NewClient(srv.URL, "tok", "test"), Sleep: fakeSleep(&waits, 100, cancel)}
	err := r.Loop(ctx)
	if !errors.Is(err, machine.ErrRevoked) {
		t.Fatalf("Loop = %v, want ErrRevoked", err)
	}
	if calls.Load() != 3 {
		t.Errorf("heartbeats = %d, want 3 (no retry after 401)", calls.Load())
	}
	if len(waits) != 2 || waits[0] != HeartbeatInterval || waits[1] != 5*time.Second {
		t.Errorf("waits = %v, want [30s 5s]", waits)
	}
	st, _ := p.LoadState()
	if !st.Revoked || st.MachineID != "42" || st.BindingsVersion != "3" || st.LastHeartbeatAt.IsZero() {
		t.Errorf("state = %+v", st)
	}
}

type scripted struct {
	errs []error
	n    int
	done []int64 // done_session_ids of every answer
	stop []machine.SessionStop
}

func (s *scripted) Heartbeat(context.Context, machine.Heartbeat) (*machine.HeartbeatResponse, error) {
	i := s.n
	s.n++
	if i < len(s.errs) && s.errs[i] != nil {
		return nil, s.errs[i]
	}
	return &machine.HeartbeatResponse{BindingsVersion: "1", DoneSessionIDs: s.done, StopSessions: s.stop}, nil
}

// doneSessions is a dispatch.Sessions that records the sessions collie marked done.
type doneSessions struct {
	dispatch.Unsupported
	mu   sync.Mutex
	done []int64
}

// stopSessions is a dispatch.Sessions that records the sessions collie asked to stop.
type stopSessions struct {
	dispatch.Unsupported
	mu      sync.Mutex
	stopped []string
}

func (s *stopSessions) Stop(id int64, reason string) {
	s.mu.Lock()
	s.stopped = append(s.stopped, fmt.Sprintf("%d %s", id, reason))
	s.mu.Unlock()
}

func TestTheHeartbeatPassesStopSessionsOn(t *testing.T) {
	p := testProfile(t, "")
	sessions := &stopSessions{}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	api := &scripted{stop: []machine.SessionStop{{SessionID: 2321, TaskID: 2390, Reason: "CI failed on 14c9e34"}}}
	r := &Runner{Profile: p, MachineID: "1", API: api, Sessions: sessions, Sleep: fakeSleep(&waits, 1, cancel)}
	if err := r.Loop(ctx); err != nil {
		t.Fatalf("Loop = %v", err)
	}
	sessions.mu.Lock()
	defer sessions.mu.Unlock()
	if len(sessions.stopped) < 1 || sessions.stopped[0] != "2321 CI failed on 14c9e34" {
		t.Errorf("stopped = %q, want session 2321 with its reason", sessions.stopped)
	}
}

func (d *doneSessions) MarkDone(id int64) {
	d.mu.Lock()
	d.done = append(d.done, id)
	d.mu.Unlock()
}

func TestTheHeartbeatPassesDoneSessionsOn(t *testing.T) {
	p := testProfile(t, "")
	sessions := &doneSessions{}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Runner{Profile: p, MachineID: "1", API: &scripted{done: []int64{7, 9}}, Sessions: sessions, Sleep: fakeSleep(&waits, 1, cancel)}
	if err := r.Loop(ctx); err != nil {
		t.Fatalf("Loop = %v", err)
	}
	sessions.mu.Lock()
	defer sessions.mu.Unlock()
	if len(sessions.done) < 2 || sessions.done[0] != 7 || sessions.done[1] != 9 {
		t.Errorf("marked done = %v, want [7 9]", sessions.done)
	}
}

func TestLoopBacksOffAndRecovers(t *testing.T) {
	p := testProfile(t, "")
	boom := errors.New("connection refused")
	api := &scripted{errs: []error{boom, boom, boom, nil}}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Runner{Profile: p, MachineID: "1", API: api, Sleep: fakeSleep(&waits, 5, cancel)}
	if err := r.Loop(ctx); err != nil {
		t.Fatalf("Loop = %v", err)
	}
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, HeartbeatInterval, HeartbeatInterval}
	if len(waits) != len(want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
	for i := range want {
		if waits[i] != want[i] {
			t.Errorf("waits = %v, want %v", waits, want)
			break
		}
	}
	st, _ := p.LoadState()
	if st.LastError != "" || st.Revoked {
		t.Errorf("state after recovery = %+v", st)
	}
}

func TestBackoffIsCapped(t *testing.T) {
	d := time.Duration(0)
	for range 20 {
		d = nextBackoff(d)
	}
	if d != MaxBackoff {
		t.Errorf("backoff = %s", d)
	}
}

func TestOneInstancePerProfile(t *testing.T) {
	p := testProfile(t, "")
	unlock, err := Lock(p)
	if err != nil {
		t.Fatal(err)
	}
	if !IsLocked(p) {
		t.Error("IsLocked = false while locked")
	}
	if _, err := Lock(p); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("second Lock = %v, want ErrAlreadyRunning", err)
	}
	// Another profile is another instance.
	other, _ := config.Resolve("work")
	unlockOther, err := Lock(other)
	if err != nil {
		t.Fatalf("Lock(work) = %v", err)
	}
	unlockOther()
	unlock()
	if IsLocked(p) {
		t.Error("IsLocked = true after unlock")
	}
	again, err := Lock(p)
	if err != nil {
		t.Fatalf("Lock after unlock = %v", err)
	}
	again()
}

// busySessions is a dispatch.Sessions whose Busy answers, heartbeat after heartbeat, from a script.
type busySessions struct {
	dispatch.Unsupported
	mu    sync.Mutex
	busy  [][]machine.BusySession
	calls int
}

func (b *busySessions) Busy() []machine.BusySession {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := min(b.calls, len(b.busy)-1)
	b.calls++
	return b.busy[i]
}

type recordingHeartbeats struct {
	mu   sync.Mutex
	sent []machine.Heartbeat
}

func (r *recordingHeartbeats) Heartbeat(_ context.Context, hb machine.Heartbeat) (*machine.HeartbeatResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, hb)
	return &machine.HeartbeatResponse{BindingsVersion: "1"}, nil
}

// The heartbeat carries the sessions kept alive by a background command, and drops one once its command ended.
func TestTheHeartbeatCarriesBusySessions(t *testing.T) {
	p := testProfile(t, "")
	since := time.Now().Add(-time.Minute)
	sessions := &busySessions{busy: [][]machine.BusySession{{{SessionID: 7, Since: since}}, {}}}
	api := &recordingHeartbeats{}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Runner{Profile: p, MachineID: "1", API: api, Sessions: sessions, Sleep: fakeSleep(&waits, 2, cancel)}
	if err := r.Loop(ctx); err != nil {
		t.Fatalf("Loop = %v", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.sent) != 2 {
		t.Fatalf("heartbeats = %d, want 2", len(api.sent))
	}
	if b := api.sent[0].BusySessions; len(b) != 1 || b[0].SessionID != 7 || !b[0].Since.Equal(since) {
		t.Errorf("first heartbeat busy_sessions = %+v, want session 7", b)
	}
	if b := api.sent[1].BusySessions; len(b) != 0 {
		t.Errorf("second heartbeat busy_sessions = %+v, want none once the command ended", b)
	}
	if !api.sent[0].Capabilities.DispatchAgent {
		t.Errorf("heartbeat capabilities = %+v, want dispatch_agent", api.sent[0].Capabilities)
	}
}

const testAccountSalt = "5f2c0e7a9b1d4c3e8f6a2b0d1c9e7f5a3b2c1d0e9f8a7b6c5d4e3f2a1b0c9d8e"

func accountKey(input string) string {
	m := hmac.New(sha256.New, []byte(testAccountSalt))
	m.Write([]byte(input))
	return hex.EncodeToString(m.Sum(nil))[:32]
}

func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Through the real machine client: no agent_accounts before collie sends a salt; once it does, each agent signed in
// to an account gets its HMAC key, read from .claude.json in $CLAUDE_CONFIG_DIR and $CODEX_HOME/auth.json, and no
// body ever holds the email, the raw ids or a token. account_usage for the reported key lands as a peer state.
func TestTheHeartbeatSendsHashedAccountKeys(t *testing.T) {
	p := testProfile(t, "")
	cfg, codex := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("CODEX_HOME", codex)
	writeTestFile(t, filepath.Join(cfg, ".claude.json"), `{"oauthAccount":{"accountUuid":"7d1f2c3a-acc","organizationUuid":"9e8d7c6b-org","emailAddress":"person@example.com","hasExtraUsageEnabled":true,"billingType":"stripe_subscription"}}`)
	writeTestFile(t, filepath.Join(codex, "auth.json"), `{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"id_token":"eyJidtoken","access_token":"eyJaccesstoken","refresh_token":"rt_refreshtoken","account_id":"acct-codex-42"}}`)
	claudeKey, codexKey := accountKey("claude:7d1f2c3a-acc:9e8d7c6b-org"), accountKey("codex:acct-codex-42")
	peerAt := time.Now().UTC().Truncate(time.Second)

	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		n := len(bodies)
		mu.Unlock()
		switch n {
		case 1:
			_, _ = w.Write([]byte(`{"bindings_version": 1}`)) // an older collie: no salt
		case 2:
			_, _ = w.Write([]byte(`{"bindings_version": 1, "account_key_salt": "` + testAccountSalt + `"}`))
		default:
			_, _ = w.Write([]byte(`{"bindings_version": 1, "account_key_salt": "` + testAccountSalt + `", "account_usage": [` +
				`{"agent":"claude","account_key":"` + claudeKey + `","state":"on_credit","billing":"api","windows":[],"until":null,"at":"` + peerAt.Format(time.RFC3339) + `"},` +
				`{"agent":"codex","account_key":"00000000000000000000000000000000","state":"on_credit","billing":"api","windows":[],"until":null,"at":"` + peerAt.Format(time.RFC3339) + `"}]}`))
		}
	}))
	defer srv.Close()

	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Runner{Profile: p, MachineID: "1", API: machine.NewClient(srv.URL, "tok", "test"), Sleep: fakeSleep(&waits, 4, cancel),
		agents: []machine.Agent{{Name: "claude"}, {Name: "codex"}}}
	if err := r.Loop(ctx); err != nil {
		t.Fatalf("Loop = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) < 3 {
		t.Fatalf("heartbeats = %d, want at least 3", len(bodies))
	}
	for i, b := range bodies {
		for _, secret := range []string{"person@example.com", "example.com", "7d1f2c3a-acc", "9e8d7c6b-org", "acct-codex-42", "eyJidtoken", "eyJaccesstoken", "rt_refreshtoken", testAccountSalt} {
			if strings.Contains(b, secret) {
				t.Errorf("heartbeat %d holds %q: %s", i+1, secret, b)
			}
		}
	}
	var first map[string]json.RawMessage
	_ = json.Unmarshal([]byte(bodies[0]), &first)
	if _, ok := first["agent_accounts"]; ok {
		t.Errorf("heartbeat before any salt sends agent_accounts: %s", first["agent_accounts"])
	}
	var second struct {
		AgentAccounts []machine.AgentAccount `json:"agent_accounts"`
	}
	_ = json.Unmarshal([]byte(bodies[2]), &second)
	got := second.AgentAccounts
	if len(got) != 2 || got[0].Agent != "claude" || got[0].AccountKey != claudeKey || got[1].Agent != "codex" || got[1].AccountKey != codexKey {
		t.Fatalf("agent_accounts = %+v, want claude %s and codex %s", got, claudeKey, codexKey)
	}
	if e := got[0].ExtraUsageEnabled; e == nil || !*e || got[0].BillingType != "stripe_subscription" || got[1].ExtraUsageEnabled != nil || got[1].BillingType != "" {
		t.Errorf("agent_accounts hints = %+v", got)
	}
	for _, a := range got {
		if len(a.AccountKey) != 32 || strings.Trim(a.AccountKey, "0123456789abcdef") != "" {
			t.Errorf("account key %q is not 32 lowercase hex", a.AccountKey)
		}
	}
	if u, ok := r.usageOf("claude"); !ok || u.State != machine.UsageOnCredit || u.Source != machine.UsageFromPeer || !u.At.Equal(peerAt) {
		t.Errorf("claude after a peer's account_usage = %+v", u)
	}
	if u, ok := r.usageOf("codex"); ok {
		t.Errorf("codex took another account's usage: %+v", u)
	}
}

// An API-key login, a missing file or no salt yet: no entry for that agent (with a salt, the field is still sent so
// collie clears a key that went away).
func TestNoAccountKeyForAPIKeysMissingFilesOrNoSalt(t *testing.T) {
	cfg, codex := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("CODEX_HOME", codex)
	writeTestFile(t, filepath.Join(cfg, ".claude.json"), `{"oauthAccount":{"accountUuid":"a","organizationUuid":"o"}}`)
	writeTestFile(t, filepath.Join(codex, "auth.json"), `{"auth_mode":"chatgpt","tokens":{"account_id":"c"}}`)
	r := &Runner{agents: []machine.Agent{{Name: "claude"}, {Name: "codex"}}}
	if got := r.agentAccounts(r.readAccounts()); got != nil {
		t.Errorf("no salt: %+v, want the field left out", got)
	}
	r.accountsAnswered(&machine.HeartbeatResponse{AccountKeySalt: testAccountSalt})
	if got := r.agentAccounts(r.readAccounts()); len(got) != 2 {
		t.Fatalf("with a salt: %+v", got)
	}

	writeTestFile(t, filepath.Join(codex, "auth.json"), `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-test","tokens":{"account_id":"c"}}`)
	writeTestFile(t, filepath.Join(cfg, ".claude.json"), `{"projects":{}}`)
	if got := r.agentAccounts(r.readAccounts()); got == nil || len(got) != 0 {
		t.Errorf("API-key logins: %#v, want []", got)
	}
	_ = os.Remove(filepath.Join(codex, "auth.json"))
	_ = os.Remove(filepath.Join(cfg, ".claude.json"))
	if got := r.agentAccounts(r.readAccounts()); got == nil || len(got) != 0 {
		t.Errorf("missing files: %#v, want []", got)
	}
	// A salt that goes away (collie rolled back) stops the keys again.
	r.accountsAnswered(&machine.HeartbeatResponse{})
	if got := r.agentAccounts(r.readAccounts()); got != nil {
		t.Errorf("salt gone: %+v", got)
	}
}

// After the agent switches accounts, the usage state and the usage limit seen on the old account are not reported for
// the new one: the heartbeat resolves the account before its snapshots. A state cached on disk for another account
// is dropped after a restart too, while one cached before accounts were tracked is kept the first time.
func TestAnAccountSwitchDropsTheOldAccountsUsageAndLimit(t *testing.T) {
	p := testProfile(t, "")
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("CODEX_HOME", t.TempDir())
	signIn := func(acct string) {
		writeTestFile(t, filepath.Join(cfg, ".claude.json"), `{"oauthAccount":{"accountUuid":"`+acct+`","organizationUuid":"org"}}`)
	}
	now := time.Now().UTC()
	beat := func(r *Runner) ([]machine.AgentUsage, []machine.AgentLimit) {
		r.resolveAccounts(r.readAccounts())
		return r.usageSnapshot(now), r.limits.snapshot(now)
	}
	newRunner := func() *Runner {
		return &Runner{Profile: p, agents: []machine.Agent{{Name: "claude"}}, beat: make(chan struct{}, 1)}
	}

	signIn("account-a")
	r := newRunner()
	beat(r)
	r.usageSeen("claude", machine.AgentUsage{State: machine.UsageOnCredit, Billing: machine.BillingAPI, Source: machine.UsageFromSession, At: now})
	r.limitHit("claude", session.UsageLimit{ResetsAt: now.Add(2 * time.Hour), Message: "limit"})
	if u, l := beat(r); len(u) != 1 || len(l) != 1 {
		t.Fatalf("same account: usage %+v limits %+v, want both kept", u, l)
	}

	signIn("account-b")
	if u, l := beat(r); len(u) != 0 || len(l) != 0 {
		t.Errorf("after switching to account B: usage %+v limits %+v, want none", u, l)
	}
	// B's own state is kept, and survives a restart while still on B.
	r.usageSeen("claude", machine.AgentUsage{State: machine.UsagePlan, Billing: machine.BillingSubscription, Source: machine.UsageFromProbe, At: now})
	if u, _ := beat(newRunner()); len(u) != 1 || u[0].State != machine.UsagePlan {
		t.Errorf("restart on the same account: %+v", u)
	}
	// Signed back in to A while poimo-agent was stopped: B's cached state is dropped at the first heartbeat.
	signIn("account-a")
	if u, _ := beat(newRunner()); len(u) != 0 {
		t.Errorf("restart on another account: %+v, want none", u)
	}
	// An API-key login (no account) does not keep A's state either.
	r = newRunner()
	beat(r)
	r.usageSeen("claude", machine.AgentUsage{State: machine.UsageOnCredit, Source: machine.UsageFromSession, At: now})
	writeTestFile(t, filepath.Join(cfg, ".claude.json"), `{"projects":{}}`)
	if u, _ := beat(r); len(u) != 0 {
		t.Errorf("after switching to an API key: %+v, want none", u)
	}

	// A state seen on an API-key login, then a restart signed in to a subscription: not adopted by the subscription.
	r = newRunner()
	beat(r)
	r.usageSeen("claude", machine.AgentUsage{State: machine.UsageOnCredit, Billing: machine.BillingAPI, Source: machine.UsageFromSession, At: now})
	if u, _ := beat(r); len(u) != 1 {
		t.Fatalf("API-key login keeps its own state: %+v", u)
	}
	signIn("account-a")
	if u, _ := beat(newRunner()); len(u) != 0 {
		t.Errorf("restart from an API key onto a subscription: %+v, want none", u)
	}

	// A cache written before accounts were tracked (no account on the entry) is taken as the current account's.
	signIn("account-a")
	writeTestFile(t, filepath.Join(p.Dir, UsageFile), `[{"agent":"claude","state":"near_limit","billing":"subscription","windows":[],"until":null,"source":"session","at":"`+now.Format(time.RFC3339)+`"}]`)
	if u, _ := beat(newRunner()); len(u) != 1 || u[0].State != machine.UsageNearLimit {
		t.Errorf("legacy cache: %+v, want it kept", u)
	}
}

// The probe is decided after the heartbeat's answer: with a stale local state, the salt handshake and the keyed
// heartbeat run first, and a peer's fresh state for the same account in that answer means no probe. Against an older
// collie (no salt) the stale state still gets its probe.
func TestThePeerStateFromTheHeartbeatPreventsTheProbe(t *testing.T) {
	for _, withSalt := range []bool{true, false} {
		t.Run(fmt.Sprintf("salt=%v", withSalt), func(t *testing.T) {
			p := testProfile(t, "")
			repo, _ := filepath.EvalSymlinks(t.TempDir())
			cfg := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", cfg)
			writeTestFile(t, filepath.Join(cfg, ".claude.json"), `{"oauthAccount":{"accountUuid":"acc","organizationUuid":"org"}}`)
			key := accountKey("claude:acc:org")
			peerAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
			var mu sync.Mutex
			n := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				n++
				mu.Unlock()
				if !withSalt {
					_, _ = w.Write([]byte(`{"bindings_version": 1}`))
					return
				}
				var hb struct {
					AgentAccounts []machine.AgentAccount `json:"agent_accounts"`
				}
				_ = json.NewDecoder(r.Body).Decode(&hb)
				body := `{"bindings_version": 1, "account_key_salt": "` + testAccountSalt + `"`
				if len(hb.AgentAccounts) == 1 && hb.AgentAccounts[0].AccountKey == key { // collie answers for the keys it got
					body += `, "account_usage": [{"agent":"claude","account_key":"` + key + `","state":"on_credit","billing":"api","windows":[],"until":null,"at":"` + peerAt.Format(time.RFC3339) + `"}]`
				}
				_, _ = w.Write([]byte(body + `}`))
			}))
			defer srv.Close()

			var probes atomic.Int32
			var waits []time.Duration
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := &Runner{Profile: p, MachineID: "1", API: machine.NewClient(srv.URL, "tok", "test"), Sleep: fakeSleep(&waits, 3, cancel),
				agents: []machine.Agent{{Name: "claude"}},
				ProbeUsage: func(context.Context) (machine.AgentUsage, error) {
					probes.Add(1)
					return machine.AgentUsage{State: machine.UsagePlan, Source: machine.UsageFromProbe, At: time.Now()}, nil
				}}
			r.dispatcher = &dispatch.Dispatcher{API: &flakyRemote{}, Sessions: &recSessions{}, MaxConcurrency: 5}
			r.dispatcher.SetBindings([]bindings.Binding{{Binding: machine.Binding{RunnerID: 1, Purpose: "code", Folder: repo,
				Agents: map[string]string{"code": "claude"}, MaxConcurrency: 5}}}, bindings.Allowed{Exact: []string{repo}})
			r.beat, r.state = make(chan struct{}, 1), &config.State{}
			r.usageSeen("claude", machine.AgentUsage{State: machine.UsagePlan, Source: machine.UsageFromSession, At: time.Now().Add(-time.Hour)})
			<-r.beat // the cached state's own kick
			// The heartbeat loop itself (Loop would replace the dispatcher, whose binding runs claude here).
			if err := r.heartbeatLoop(ctx, make(chan struct{})); err != nil {
				t.Fatalf("heartbeatLoop = %v", err)
			}
			r.usage.wg.Wait()
			mu.Lock()
			beats := n
			mu.Unlock()
			if beats < 2 {
				t.Fatalf("heartbeats = %d", beats)
			}
			u, _ := r.usageOf("claude")
			if withSalt {
				if got := probes.Load(); got != 0 {
					t.Errorf("probes = %d, want 0: the peer's fresh state came in the keyed heartbeat's answer", got)
				}
				if u.Source != machine.UsageFromPeer || u.State != machine.UsageOnCredit {
					t.Errorf("claude = %+v, want the peer's state", u)
				}
			} else if got := probes.Load(); got != 1 {
				t.Errorf("probes against an older collie = %d, want 1", got)
			}
		})
	}
}
