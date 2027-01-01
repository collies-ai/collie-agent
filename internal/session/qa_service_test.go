package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/secrets"
	"github.com/collies-ai/collie-agent/internal/site"
)

// heldAccounts is what poimo says a session holds.
type heldAccounts struct {
	accounts []machine.TestAccount
	err      error
}

func (h *heldAccounts) TestAccounts(context.Context, int64) ([]machine.TestAccount, error) {
	return h.accounts, h.err
}

var trials = []machine.TestAccount{{ID: 1, Name: "trial-a", Address: "a@qa.test"}, {ID: 2, Name: "trial-b", Address: "b@qa.test"}}

const app = "https://app.example.com"

// fileStore is a profile that keeps its passwords in a file, so that no test touches the person's keychain.
func fileStore(t *testing.T) config.Profile {
	t.Helper()
	p := qaProfile(t)
	if err := secrets.Open(p).Choose(context.Background(), secrets.File); err != nil {
		t.Fatal(err)
	}
	return p
}

// qaTest is one session on a machine: another one on the same profile is the next session there.
type qaTest struct {
	t      *testing.T
	q      *qaService
	poimo  *heldAccounts
	taught []string
}

func newQATest(t *testing.T, p config.Profile) *qaTest {
	s := &qaTest{t: t, poimo: &heldAccounts{accounts: trials}}
	s.q = newQAService(s.poimo, 1, "shop", secrets.Open(p))
	s.q.teach = func(v string) { s.taught = append(s.taught, v) }
	return s
}

func (s *qaTest) create(account, origin string) error {
	r, err := s.q.Ask(context.Background(), QARequest{Op: qaCreate, Account: account, Origin: origin, Room: -1})
	if b, _ := json.Marshal(r); len(s.taught) > 0 && strings.Contains(string(b), s.taught[len(s.taught)-1]) {
		s.t.Error("the answer has the password")
	}
	return err
}

// types is what a fill hands out, or why it does not.
func (s *qaTest) types(name, origin string) string {
	r, err := s.q.Ask(context.Background(), QARequest{Op: qaFill, Name: name, Origin: origin, Room: -1})
	if err != nil {
		return "refused: " + err.Error()
	}
	if len(r.Values) != 1 || !slices.Contains(s.taught, r.Values[0].Value) && !strings.HasPrefix(name, "QA_") {
		s.t.Errorf("a value was handed out before the redactor knew it")
	}
	return r.Values[0].Value
}

func (s *qaTest) result(account string, accepted bool) string {
	r, err := s.q.Ask(context.Background(), QARequest{Op: qaResult, Account: account, Accepted: accepted})
	if err != nil {
		return "refused: " + err.Error()
	}
	return r.Said
}

func (s *qaTest) made() string { return s.taught[len(s.taught)-1] }

// save is a password a person saved with qa set.
func save(t *testing.T, p config.Profile, account, address, origin, password string) {
	t.Helper()
	here, _ := site.Of(origin)
	host, _ := site.Host(origin)
	if _, err := secrets.Open(p).Update(context.Background(), func([]secrets.Entry) (secrets.Entry, error) {
		return secrets.Entry{Project: "shop", Account: account, Email: address, Site: here}, nil
	}, func(r *secrets.Record) error { r.Confirm(secrets.NewSecret(password)); r.WorkedOn(host); return nil }); err != nil {
		t.Fatal(err)
	}
}

func expect(t *testing.T, what, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Errorf("%s: %q, want %q", what, got, want)
	}
}

// Who gets no password: check 1 of the task, but for the callers, which are in caller_test.go.
func TestWhoGetsNoPassword(t *testing.T) {
	p := fileStore(t)
	save(t, p, "trial-a", "a@qa.test", app, "saved-for-a")
	save(t, p, "trial-c", "c@qa.test", app, "saved-for-c")
	s := newQATest(t, p)
	s.q.own = shopAccount(t)
	expect(t, "one it names", s.types("TRIAL_A_PASSWORD", app), "saved-for-a")

	expect(t, "one it does not name", s.types("TRIAL_C_PASSWORD", app), "not one of this session's names. Its task names test accounts, and only their passwords are typed: TRIAL_A_PASSWORD (trial-a), TRIAL_B_PASSWORD (trial-b).")
	for _, name := range []string{"QA_PASSWORD", "QA_USERNAME"} {
		expect(t, "the machine's own", s.types(name, app), "refused: "+name+" is not one of this session's names")
	}
	if err := s.create("trial-c", app); err == nil || !strings.Contains(err.Error(), "does not name that account") {
		t.Errorf("making one for it: %v", err)
	}
	expect(t, "saying one works", s.result("trial-c", true), "refused: the task does not name that account")

	for what, c := range map[string]struct {
		err  error
		want string
	}{
		"a lost claim":         {&machine.StatusError{Status: 409, Code: "not_held"}, "does not hold its task now (not_held). Claim it, or renew its lease with report_progress, and try again"},
		"a session it forgot":  {&machine.StatusError{Status: 404, Code: "not_found"}, "try again"},
		"an unreachable poimo": {errors.New("dial tcp: refused"), "poimo did not say which test accounts this session holds. Try again"},
		"a failing one":        {&machine.StatusError{Status: 502, Body: "bad gateway"}, "poimo did not say"},
		"a revoked machine":    {machine.ErrRevoked, "poimo did not say"},
	} {
		s.poimo.err = c.err
		for _, name := range []string{"TRIAL_A_PASSWORD", "QA_PASSWORD", "QA_USERNAME"} {
			got := s.types(name, app)
			expect(t, what+", "+name, got, "refused: ")
			expect(t, what+", "+name, got, c.want)
		}
		before, _ := os.ReadFile(p.SecretsPath())
		if err := s.create("trial-a", app); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s, making one: %v", what, err)
		}
		expect(t, what+", saying it works", s.result("trial-a", true), c.want)
		if after, _ := os.ReadFile(p.SecretsPath()); string(after) != string(before) {
			t.Errorf("%s: the saved passwords changed", what)
		}
	}
}

// Check 1's last part, on which the first check of the trial relies.
func TestAnAccountWithNoPasswordForTheSiteTypesNothing(t *testing.T) {
	p := fileStore(t)
	save(t, p, "trial-a", "a@qa.test", "https://other-app.com", "saved-elsewhere")
	save(t, p, "trial-a", "a@qa.test", "https://one.vercel.app", "saved-at-a-neighbour")
	s := newQATest(t, p)
	for origin, where := range map[string]string{app: "example.com", "https://two.vercel.app": "two.vercel.app", "http://localhost:4747": "localhost:4747"} {
		got := s.types("TRIAL_A_PASSWORD", origin)
		expect(t, origin, got, "refused: this machine has no saved password for the account trial-a on the site "+where+".")
		if strings.Contains(got, "other-app") || strings.Contains(got, "one.vercel") {
			t.Errorf("it names another site: %s", got)
		}
	}
	expect(t, "in the clear", s.types("TRIAL_A_PASSWORD", "http://other-app.com"), "only in https pages")
	if len(s.taught) != 0 {
		t.Error("a password was read")
	}
	// The account was made again in poimo, with another address: what is saved is of one that is no more.
	save(t, p, "trial-b", "old-b@qa.test", app, "saved-for-old-b")
	expect(t, "another address", s.types("TRIAL_B_PASSWORD", app), "no saved password")
	// A machine that never saved one says so too.
	fresh := newQATest(t, qaProfile(t))
	expect(t, "nothing saved", fresh.types("TRIAL_A_PASSWORD", app), "no saved password")
}

// fullDisk is a store that can be read and not written.
type fullDisk struct{ passwordStore }

func (fullDisk) Update(context.Context, func([]secrets.Entry) (secrets.Entry, error), func(*secrets.Record) error) (secrets.Entry, error) {
	return secrets.Entry{}, errors.New("the disk is full")
}

// Check 2: a session that is cut off at each point, and what the next one types.
func TestWhatTheNextSessionTypesAfterACut(t *testing.T) {
	for _, had := range []string{"", "old-password"} {
		t.Run("had "+had, func(t *testing.T) {
			p := fileStore(t)
			if had != "" {
				save(t, p, "trial-a", "a@qa.test", app, had)
			}
			nextTypes := func(what, want string) *qaTest {
				t.Helper()
				if want == "" {
					want = "refused: this machine has no saved password"
				}
				s := newQATest(t, p)
				expect(t, what, s.types("TRIAL_A_PASSWORD", app), want)
				return s
			}

			// Before it is saved: the disk refuses it, and the agent gets no name to type.
			cut := newQATest(t, p)
			cut.q.store = fullDisk{cut.q.store}
			if err := cut.create("trial-a", app); err == nil || !strings.Contains(err.Error(), "the disk is full. Call pass_task") {
				t.Errorf("a password that could not be saved: %v", err)
			}
			nextTypes("before saving", had)

			// Saved and not typed: no app has it.
			s := newQATest(t, p)
			if err := s.create("trial-a", app); err != nil {
				t.Fatal(err)
			}
			nextTypes("saved, not typed", had)

			disk := s.q.store
			s.q.store = fullDisk{disk}
			expect(t, "its time could not be saved", s.types("TRIAL_A_PASSWORD", app), "refused: the disk is full")
			s.q.store = disk

			// Typed and not confirmed: the app may have it, so it goes first and the old one stays.
			typed := s.made()
			expect(t, "its own session", s.types("TRIAL_A_PASSWORD", app), typed)
			next := nextTypes("typed, not confirmed", typed)
			if had != "" {
				expect(t, "it is wrong", next.result("trial-a", false), "another saved password for trial-a: type TRIAL_A_PASSWORD again")
				expect(t, "after it", next.types("TRIAL_A_PASSWORD", app), had)
			}
			expect(t, "none is left", next.result("trial-a", false), "no other password for trial-a on this site")
			expect(t, "none is left", next.types("TRIAL_A_PASSWORD", app), "took none of the passwords")
			nextTypes("refused in another session", typed)

			// Confirming, which the disk refuses: nothing is lost, and it can be said again.
			s = nextTypes("confirming", typed)
			disk = s.q.store
			s.q.store = fullDisk{disk}
			expect(t, "a confirmation that could not be saved", s.result("trial-a", true), "refused: whether the password works was not saved: the disk is full")
			s.q.store = disk
			nextTypes("after it", typed)
			expect(t, "again", s.result("trial-a", true), "Saved: the password of trial-a works on app.example.com.")

			s = nextTypes("confirmed", typed)
			expect(t, "the old one is gone", s.result("trial-a", false), "no other password")
		})
	}
}

// A change of password in a session that is signed in: the one that works is not lost for the one to come.
func TestAPasswordMadeAfterSigningInWaitsForItsOwnResult(t *testing.T) {
	p := fileStore(t)
	save(t, p, "trial-a", "a@qa.test", app, "old-password")
	s := newQATest(t, p)
	s.types("TRIAL_A_PASSWORD", app)
	if err := s.create("trial-a", app); err != nil {
		t.Fatal(err)
	}
	expect(t, "said late", s.result("trial-a", true), "Saved")
	expect(t, "the new one", s.types("TRIAL_A_PASSWORD", app), s.made())
	// The form refuses that one for its rules: another is made, and it goes first.
	first := s.made()
	if err := s.create("trial-a", app); err != nil || s.made() == first {
		t.Fatal(err)
	}
	expect(t, "the second", s.types("TRIAL_A_PASSWORD", app), s.made())
	next := newQATest(t, p)
	expect(t, "the next session", next.types("TRIAL_A_PASSWORD", app), s.made())
	next.result("trial-a", false)
	expect(t, "then", next.types("TRIAL_A_PASSWORD", app), first)
	next.result("trial-a", false)
	expect(t, "then", next.types("TRIAL_A_PASSWORD", app), "old-password")
}

func TestTheEntryOfThisExactHostGoesFirst(t *testing.T) {
	const staging, production = "https://staging.example.com", "https://www.example.com"
	p := fileStore(t)
	save(t, p, "trial-a", "a@qa.test", production, "of-production")
	save(t, p, "trial-a", "a@qa.test", staging, "of-staging")
	s := newQATest(t, p)
	expect(t, "staging", s.types("TRIAL_A_PASSWORD", staging), "of-staging")
	expect(t, "production", s.types("TRIAL_A_PASSWORD", production), "of-production")

	// A host with no entry tries the others of its site. Once one works there, it counts for that host too.
	const preview = "https://preview.example.com"
	expect(t, "a third host", s.types("TRIAL_A_PASSWORD", preview), "of-")
	s.result("trial-a", false)
	works := s.types("TRIAL_A_PASSWORD", preview)
	s.result("trial-a", true)
	s = newQATest(t, p)
	expect(t, "the third host later", s.types("TRIAL_A_PASSWORD", preview), works)

	// A new password there is that host's alone: the host it shared one with keeps its own.
	if err := s.create("trial-a", preview); err != nil {
		t.Fatal(err)
	}
	expect(t, "the new one", s.types("TRIAL_A_PASSWORD", preview), s.made())
	expect(t, "it works", s.result("trial-a", true), "Saved")
	next := newQATest(t, p)
	expect(t, "preview", next.types("TRIAL_A_PASSWORD", preview), s.made())
	expect(t, "staging is as it was", next.types("TRIAL_A_PASSWORD", staging), "of-staging")
	expect(t, "production is as it was", next.types("TRIAL_A_PASSWORD", production), "of-production")
	entries, _ := secrets.Open(p).Entries()
	hosts := map[string]int{}
	for _, e := range entries {
		for _, h := range e.Hosts {
			hosts[h]++
		}
	}
	if len(entries) != 3 || fmt.Sprint(hosts) != "map[preview.example.com:1 staging.example.com:1 www.example.com:1]" {
		t.Errorf("%d entries, of %v", len(entries), hosts)
	}
}

func TestAStoreThatCannotBeReadIsNotAMissingPassword(t *testing.T) {
	p := fileStore(t)
	save(t, p, "trial-a", "a@qa.test", app, "saved")
	if err := os.WriteFile(p.SecretsPath(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newQATest(t, p)
	got := s.types("TRIAL_A_PASSWORD", app)
	if expect(t, "reading", got, "Call pass_task and quote this"); strings.Contains(got, "no saved password") {
		t.Errorf("it says there is none: %s", got)
	}
	if err := s.create("trial-a", app); err == nil || !strings.Contains(err.Error(), "Call pass_task") {
		t.Errorf("making one over it: %v", err)
	}
	if b, _ := os.ReadFile(p.SecretsPath()); string(b) != "{broken" {
		t.Error("it was written over")
	}
}

func TestAPasswordLongerThanTheFieldIsNotTypedNorMade(t *testing.T) {
	p := fileStore(t)
	s := newQATest(t, p)
	ask := func(r QARequest) string {
		_, err := s.q.Ask(context.Background(), r)
		return fmt.Sprint(err)
	}
	expect(t, "making", ask(QARequest{Op: qaCreate, Account: "trial-a", Origin: app, Room: 12}), "gives 20 characters and the field takes only 12")
	if err := s.create("trial-a", app); err != nil {
		t.Fatal(err)
	}
	expect(t, "typing", ask(QARequest{Op: qaFill, Name: "TRIAL_A_PASSWORD", Origin: app, Room: 12}), "longer than the field takes (its maxlength is 12)")
	// It was not typed, so the next session does not take it for one the app may have.
	expect(t, "the next session", newQATest(t, p).types("TRIAL_A_PASSWORD", app), "no saved password")
}

func TestNamesOfAccounts(t *testing.T) {
	got := namesOf([]machine.TestAccount{{ID: 1, Name: "owner"}, {ID: 2, Name: "trial-a"}, {ID: 3, Name: "trial.A"}, {ID: 4, Name: "ñandú_2"}, {ID: 5, Name: "Buyer"}})
	if want := []string{"OWNER_PASSWORD", "TRIAL_A_2_PASSWORD", "TRIAL_A_3_PASSWORD", "_AND__2_PASSWORD", "BUYER_PASSWORD"}; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
	for _, name := range got {
		if nameIn(name) != name {
			t.Errorf("%s is not seen as a name", name)
		}
	}
}

// Through the browser's server: the agent gets names, never a value, and the pinned tools.
func TestTheAgentMakesAndTypesAPasswordItNeverSees(t *testing.T) {
	p := fileStore(t)
	base, _ := filepath.EvalSymlinks(t.TempDir())
	dir := filepath.Join(base, "work")
	_ = os.MkdirAll(dir, 0o700)
	log := filepath.Join(base, "sent")
	t.Setenv(fakePlaywrightEnv, log)
	t.Setenv(fakeOriginEnv, app)
	s := newQATest(t, p)
	s.q.start.Browser.Node, s.q.start.Browser.Server = os.Args[0], "mcp"
	g := openGuarded(t, context.Background(), QABrowserServer{Dir: dir, Files: filepath.Join(base, browserFiles), Service: s.q})
	defer func() { g.in.Close(); <-g.done }()
	sent := func() string { b, _ := os.ReadFile(log); return string(b) }

	if list := g.ask("tools/list", nil); !strings.Contains(list, `"create_password"`) || !strings.Contains(list, `"password_result"`) {
		t.Errorf("tools: %s", list)
	}
	field := map[string]any{"target": "e2", "text": "TRIAL_A_PASSWORD"}
	expect(t, "with none", g.call("browser_type", field), "ERROR: Nothing was typed: this machine has no saved password for the account trial-a on the site example.com.")
	expect(t, "a text like a name", g.call("browser_find", map[string]any{"text": "WRONG_PASSWORD"}), "ran browser_find")
	expect(t, "a name in a search", g.call("browser_find", map[string]any{"text": "the TRIAL_B_PASSWORD"}), "TRIAL_B_PASSWORD stands for a test account only as the whole text")
	expect(t, "a bad must_match", g.call("create_password", map[string]any{"account": "trial-a", "target": "e2", "must_match": 3}), "ERROR: No password was made: must_match takes")

	made := g.call("create_password", map[string]any{"account": "trial-a", "target": "e2", "pattern": "[A-Za-z0-9/]{16}", "must_match": "^[^/]*/[^/]*$"})
	expect(t, "making one", made, "Made and saved a password for trial-a on app.example.com. You do not see it: type TRIAL_A_PASSWORD")
	password := s.made()
	if strings.Contains(sent(), password) {
		t.Error("the browser had it before it was typed")
	}
	expect(t, "typing it", g.call("browser_type", field), "Typed TRIAL_A_PASSWORD in the field.")
	if !strings.Contains(sent(), password) {
		t.Error("the browser never had it")
	}
	expect(t, "copying", g.call("browser_press_key", map[string]any{"key": "Meta+c"}), "does not copy")
	expect(t, "it works", g.call("password_result", map[string]any{"account": "trial-a", "accepted": true}), "Saved: the password of trial-a works")
	expect(t, "half an answer", g.call("password_result", map[string]any{"account": "trial-a"}), "ERROR: accepted must be true or false.")
	if said := strings.Join(g.said, "\n"); strings.Contains(said, password) || strings.Contains(said, strings.ReplaceAll(password, "/", `\/`)) {
		t.Error("an answer has the password")
	}
}

// With accounts only of the task's, the browser server knows of none until it asks: a clipboard action can be the first call.
func TestNothingIsCopiedBeforeTheAccountsAreKnown(t *testing.T) {
	for _, c := range []struct{ tool, args string }{
		{"browser_press_key", `{"key": "Control+v"}`},
		{"browser_press_key", `{"key": "Meta+c"}`},
		{"browser_drag", `{"startTarget": "e1", "endTarget": "e2"}`},
		{"browser_click", `{"target": "e1", "button": "middle"}`},
	} {
		base := t.TempDir()
		dir, log := filepath.Join(base, "work"), filepath.Join(base, "sent")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(fakePlaywrightEnv, log)
		t.Setenv(fakeOriginEnv, app)
		s := newQATest(t, fileStore(t))
		s.q.start.Browser.Node, s.q.start.Browser.Server = os.Args[0], "mcp"
		g := openGuarded(t, context.Background(), QABrowserServer{Dir: dir, Files: filepath.Join(base, browserFiles), Service: s.q})
		var args map[string]any
		_ = json.Unmarshal([]byte(c.args), &args)
		s.poimo.err = errors.New("no network")
		expect(t, c.tool+" when poimo does not answer", g.call(c.tool, args), "ERROR: Nothing was copied, cut, pasted or dragged: poimo did not say")
		s.poimo.err = &machine.StatusError{Status: 409, Code: "not_held"}
		expect(t, c.tool+" before the claim", g.call(c.tool, args), "does not hold its task now (not_held)")
		s.poimo.err = nil
		expect(t, c.tool+" first after the claim", g.call(c.tool, args), "does not copy, cut, paste or drag")
		if b, _ := os.ReadFile(log); strings.Contains(string(b), c.tool) {
			t.Errorf("the browser got %s", c.tool)
		}
		g.in.Close()
		<-g.done
	}
}

// The redactor of a running session learns one that is made while it runs, wherever it is used.
func TestASessionsRedactorLearnsANewPassword(t *testing.T) {
	m := &Manager{running: map[int64]bool{1: true}}
	s := qaSession(1, "shop", "", "")
	shipped, logged := m.redactor(s), m.redactor(s)
	m.learnQA(1, `aB/1"x`)
	for _, text := range []string{`it is aB/1"x`, `{"p":"aB/1\"x"}`, `?p=aB%2F1%22x`} {
		if strings.Contains(shipped.String(text), "aB") || strings.Contains(logged.String(text), "aB") {
			t.Errorf("%s was kept", text)
		}
	}
	if other := m.redactor(qaSession(2, "shop", "", "")); !strings.Contains(other.String(`aB/1"x`), "aB") {
		t.Error("another session knows it")
	}
}

// What poimo and an older one answer, as the client reads it.
func TestWhichAccountsPoimoSaysASessionHolds(t *testing.T) {
	status, body := 0, ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/machine/v1/sessions/7/test_accounts" || r.Header.Get("Authorization") != "Bearer cm_x" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	q := &qaService{api: machine.NewClient(server.URL, "cm_x", "t"), session: 7}
	for _, c := range []struct {
		status int
		body   string
		want   string
	}{
		{200, `{"task_id":1,"claim_id":2,"lease_expires_at":"2026-12-31T00:00:00Z","accounts":[{"id":3,"name":"owner","address":"o@qa.test"}]}`, "[{3 owner o@qa.test}] <nil>"},
		{200, `{"task_id":1,"claim_id":2,"accounts":[]}`, "[] <nil>"},
		{404, `<h1>Not found</h1>`, "[] <nil>"},
		{404, `{"status":404,"error":"Not Found"}`, "[] <nil>"}, // Rails, for an address it does not have
		{404, `{"error":"not_found"}`, "not hold its task now (not_found)"},
		{409, `{"error":"not_held"}`, "not hold its task now (not_held)"},
		{200, `{}`, "poimo did not say"},
		{200, `{"accounts":null}`, "poimo did not say"},
		{200, `<h1>Sign in</h1>`, "poimo did not say"},
		{500, ``, "poimo did not say"},
		{401, ``, "poimo did not say"},
	} {
		status, body = c.status, c.body
		got, err := q.accounts(context.Background())
		expect(t, fmt.Sprint(c.status, c.body), fmt.Sprint(got, err), c.want)
	}
}
