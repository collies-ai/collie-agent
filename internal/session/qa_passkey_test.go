package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/secrets"
	"github.com/collies-ai/collie-agent/internal/transcript"
)

// The service's choice of a passkey. The browser's side is in qa_passkey_real_test.go.

func (s *qaTest) passkey(r QARequest) (QAReply, string) {
	reply, err := s.q.Ask(context.Background(), r)
	if err != nil {
		return reply, "refused: " + err.Error()
	}
	return reply, reply.Said
}

func (s *qaTest) makesPasskey(account, id, rpID string, origins ...string) string {
	_, said := s.passkey(QARequest{Op: qaPasskeySave, Account: account, Origins: origins,
		Passkey: &QAPasskey{Credential: id, RPID: rpID, Key: "key+of/" + id, Origin: origins[0]}})
	return said
}

// signs is what sign_in loads, which a page then uses.
func (s *qaTest) signs(account string, origins ...string) string {
	s.t.Helper()
	r, said := s.passkey(QARequest{Op: qaPasskeyLoad, Account: account, Origins: origins})
	if r.Passkey == nil {
		return said
	}
	if got := fmt.Sprintf("%v %+v %#v", r.Passkey, *r.Passkey, r.Passkey); strings.Contains(got, "key+of") {
		s.t.Errorf("a key is printed: %s", got)
	}
	if _, said := s.passkey(QARequest{Op: qaPasskeyUsed, Passkey: &QAPasskey{Credential: r.Passkey.Credential, Counter: r.Passkey.Counter + 3}}); !strings.Contains(said, "The page used") {
		s.t.Errorf("used: %s", said)
	}
	return r.Passkey.Credential
}

func (s *qaTest) passkeyResult(account string, worked bool) string {
	_, said := s.passkey(QARequest{Op: qaPasskeyResult, Account: account, Accepted: worked})
	return said
}

func TestWhichPasskeyAPageGets(t *testing.T) {
	p := fileStore(t)
	s := newQATest(t, p)
	const staging, prod, admin = "https://staging.example.com", "https://example.com", "https://admin.example.com:8443"
	for _, made := range [][2]string{{"old", staging}, {"new", staging}, {"prod", prod}, {"prod2", prod}, {"admin", admin}} {
		s.makesPasskey("trial-a", made[0], "example.com", made[1])
		time.Sleep(time.Millisecond)
	}
	s.makesPasskey("trial-a", "narrow", "admin.example.com", admin)
	s.makesPasskey("trial-b", "other", "example.com", staging)

	// A later session: this address first, the newest first, then the others the rpId allows, and each only once refused.
	s = newQATest(t, p)
	expect(t, "before any", s.passkeyResult("trial-a", true), "no page has signed in")
	for _, want := range []string{"new", "old", "admin", "prod2", "prod"} {
		for range 2 {
			if got := s.signs("trial-a", staging); got != want {
				t.Errorf("signs in with %s, want %s", got, want)
			}
		}
		expect(t, "another account's", s.passkeyResult("trial-b", false), "not one of trial-b")
		expect(t, want, s.passkeyResult("trial-a", false), "It stays saved")
	}
	expect(t, "none left", s.signs("trial-a", staging), "no saved passkey is left for the account trial-a on this page")
	expect(t, "none left", s.signs("trial-a", staging), "action create. That is not an error of the app")
	for origins, want := range map[[2]string]string{{prod, prod}: "prod2", {"https://x.example.net", admin}: "narrow", {admin, staging}: "narrow"} {
		if got := s.signs("trial-a", origins[0], origins[1]); got != want {
			t.Errorf("%v: %s, want %s", origins, got, want)
		}
	}
	if got := s.signs("trial-b", staging); got != "other" {
		t.Errorf("trial-b: %s", got)
	}
	for _, page := range []string{"https://notexample.com", "https://example.com.evil.test"} {
		expect(t, page, s.signs("trial-a", page), "this machine has no saved passkey for the account trial-a")
	}
	expect(t, "http", s.signs("trial-a", "http://example.com"), "only in https pages")
	expect(t, "an IP", s.signs("trial-a", "http://127.0.0.1:3000"), "open it there")
	expect(t, "no page", s.signs("trial-a", ""), "no web page open")

	// worked drops older ones of that address, and only when it was used where it was made.
	s = newQATest(t, p)
	s.signs("trial-a", "https://new.example.com")
	expect(t, "somewhere else", s.passkeyResult("trial-a", true), "works")
	if n := len(passkeysOf(t, p)); n != 7 {
		t.Errorf("%d are left", n)
	}
	s.signs("trial-a", staging)
	expect(t, "worked", s.passkeyResult("", true), "dropped: 1.")
	var left []string
	for _, e := range passkeysOf(t, p) {
		left = append(left, e.CredentialID)
	}
	if got := strings.Join(left, " "); got != "new prod prod2 admin narrow other" {
		t.Errorf("left: %s", got)
	}
	s.makesPasskey("trial-a", "fresh", "example.com", staging)
	s.signs("trial-a", staging)
	expect(t, "one of this session", s.passkeyResult("trial-a", false), "worth reporting")

	// Another project on this machine has none of them.
	other := newQATest(t, p)
	other.q.project = "blog"
	expect(t, "another project", other.signs("trial-a", staging), "no saved passkey for")
}

func TestPasskeysNeedAHeldTask(t *testing.T) {
	const page = "http://localhost:3000"
	lost := &machine.StatusError{Status: 409, Code: "not_held"}
	p := fileStore(t)
	s := newQATest(t, p)
	expect(t, "an account of no task", s.makesPasskey("trial-c", "x", "localhost", page), "the task does not name that account")
	s.makesPasskey("trial-a", "a", "localhost", page)
	s.makesPasskey("", "own", "localhost", page)
	if got := s.signs("", page); got != "own" {
		t.Errorf("of no account: %s", got)
	}
	counter := func() uint32 {
		r, err := secrets.Open(p).UpdatePasskey(context.Background(), passkeysOf(t, p)[0].ID, func(*secrets.PasskeyRecord) {})
		if err != nil {
			t.Fatal(err)
		}
		return r.Counter
	}
	before := counter()
	s.poimo.err = lost
	for _, account := range []string{"trial-a", ""} {
		for what, said := range map[string]string{"load": s.signs(account, page), "save": s.makesPasskey(account, "late", "localhost", page), "result": s.passkeyResult(account, true)} {
			expect(t, what+" for "+account, said, "does not hold its task now")
		}
		if _, said := s.passkey(QARequest{Op: qaPasskeyReady, Account: account, Origins: []string{page}}); !strings.Contains(said, "does not hold its task now") {
			t.Errorf("create for %q: %s", account, said)
		}
	}
	if all := passkeysOf(t, p); len(all) != 1 || len(s.q.passkeys.own) != 1 || counter() != before {
		t.Errorf("something was saved: %+v", all)
	}
	s.poimo.err = nil

	// One the page uses after the task is lost: nothing is saved, and its counter was already ahead.
	r, _ := s.passkey(QARequest{Op: qaPasskeyLoad, Account: "trial-a", Origins: []string{page}})
	s.poimo.err = lost
	_, said := s.passkey(QARequest{Op: qaPasskeyUsed, Passkey: &QAPasskey{Credential: "a", Counter: r.Passkey.Counter + 9}})
	expect(t, "used", said, "The page used")
	if e := passkeysOf(t, p)[0]; !e.LastUsedAt.IsZero() || counter() != before+counterMargin {
		t.Errorf("used with the task lost: %+v, %d", e, counter())
	}
	// An account the task stops naming goes with it, and one with no id is not taken for none.
	s.poimo.err, s.poimo.accounts = nil, trials[1:]
	expect(t, "no longer named", s.passkeyResult("", true), "no longer names the account trial-a")
	s.poimo.accounts = []machine.TestAccount{{Name: "trial-a"}}
	expect(t, "with no id", s.signs("trial-a", page), "did not say which account")
}

// A poimo that does not know of named accounts says nothing of the task either. A list with none in it does.
func TestPasskeysNeedPoimosWord(t *testing.T) {
	const page = "http://localhost:3000"
	s := newQATest(t, fileStore(t))
	s.poimo.accounts = nil
	expect(t, "a held task with no accounts", s.makesPasskey("", "own", "localhost", page), "kept for this session only")
	if got := s.signs("", page); got != "own" {
		t.Errorf("a held task with no accounts: %s", got)
	}
	before := s.q.passkeys.own[0].Counter
	r, _ := s.passkey(QARequest{Op: qaPasskeyLoad, Origins: []string{page}})
	s.poimo.err = machine.ErrNoTestAccounts
	_, ready := s.passkey(QARequest{Op: qaPasskeyReady, Origins: []string{page}})
	for what, said := range map[string]string{"create": ready, "load": s.signs("", page), "save": s.makesPasskey("", "late", "localhost", page), "result": s.passkeyResult("", true)} {
		expect(t, what, said, "did not confirm that this session holds its task")
	}
	s.passkey(QARequest{Op: qaPasskeyUsed, Passkey: &QAPasskey{Credential: "own", Counter: r.Passkey.Counter + 5000}})
	if own := s.q.passkeys.own; len(own) != 1 || own[0].Counter != before+counterMargin {
		t.Errorf("something was kept: %+v", own)
	}
	if reply, err := s.q.Ask(context.Background(), QARequest{Op: qaNames}); err != nil || len(reply.Names) != 0 {
		t.Errorf("the password of the session's own account: %v, %v", reply.Names, err)
	}
}

// A call ends the request there is, also one no page used. A browser that does not confirm that the key is gone is closed,
// whether it says so or does not run the end at all.
func TestACallEndsThePasskeyRequestThereIs(t *testing.T) {
	for _, dialog := range []string{"", "open"} {
		for action, want := range map[string]string{"worked": "no page has signed in", "refused": "no page has signed in", "sign_in": "try again", "create": "try again", "cancel": "try again"} {
			t.Run(action+dialog, func(t *testing.T) {
				base := t.TempDir()
				log, dir := filepath.Join(base, "sent"), filepath.Join(base, "work")
				t.Setenv(fakePlaywrightEnv, log)
				t.Setenv(fakeOriginEnv, "http://localhost:3000")
				t.Setenv(fakeDialogEnv, dialog)
				service := ownService(shopAccount(t), os.Args[0], "mcp", "")
				service.api = &heldAccounts{}
				_ = os.MkdirAll(dir, 0o700)
				g := openGuarded(t, context.Background(), QABrowserServer{Dir: dir, Files: filepath.Join(base, browserFiles), Service: service})
				expect(t, "create", g.call(qaPasskeyTool, map[string]any{"action": "create"}), "Ready")
				said := g.call(qaPasskeyTool, map[string]any{"action": action})
				if dialog != "" {
					want = "browser_handle_dialog"
				}
				expect(t, action, said, want)
				expect(t, action, said, "The browser was closed")
				expect(t, action, said, "open the app and sign in again. That is not an error of the app.")
				if sent, _ := os.ReadFile(log); strings.Count(string(sent), `"browser_close"`) != 1 {
					t.Errorf("closed %d times", strings.Count(string(sent), `"browser_close"`))
				}
				g.in.Close()
				<-g.done
			})
		}
	}
}

// Each word is about one sign-in: said again, or the other one after it, it changes nothing.
func TestAPasskeyResultCountsOnce(t *testing.T) {
	const page = "http://localhost:3000"
	p := fileStore(t)
	s := newQATest(t, p)
	for _, id := range []string{"old", "new"} {
		s.makesPasskey("trial-a", id, "localhost", page)
		time.Sleep(time.Millisecond)
	}
	s.signs("trial-a", page)
	expect(t, "refused", s.passkeyResult("trial-a", false), "There is another one")
	for _, worked := range []bool{true, false} {
		expect(t, fmt.Sprint("again, ", worked), s.passkeyResult("trial-a", worked), "since you last said")
	}
	if got := s.signs("trial-a", page); got != "old" || len(passkeysOf(t, p)) != 2 {
		t.Errorf("after a stale worked: %s, %d saved", got, len(passkeysOf(t, p)))
	}
	expect(t, "worked", s.passkeyResult("trial-a", true), "works")
	expect(t, "refused after worked", s.passkeyResult("trial-a", false), "since you last said")
	if got := s.signs("trial-a", page); got != "old" {
		t.Errorf("after a stale refused: %s", got)
	}
	// One that could not be recorded can be said again.
	s.poimo.err = errors.New("no network")
	expect(t, "with poimo away", s.passkeyResult("trial-a", false), "refused: ")
	s.poimo.err = nil
	expect(t, "once it is back", s.passkeyResult("trial-a", false), "No saved passkey is left")
}

// One whose address the browser did not tell goes after the ones made here, and is no reason to drop another.
func TestAPasskeyOfAnUnknownAddress(t *testing.T) {
	const page = "http://localhost:3000"
	p := fileStore(t)
	s := newQATest(t, p)
	expect(t, "made", s.makesPasskey("trial-a", "one", "localhost", "", page), "the browser did not say which")
	time.Sleep(time.Millisecond)
	s.makesPasskey("trial-a", "here", "localhost", page)
	time.Sleep(time.Millisecond)
	s.makesPasskey("trial-a", "two", "localhost", "", page)
	for _, want := range []string{"here", "two"} {
		if got := s.signs("trial-a", page); got != want {
			t.Errorf("signs in with %s, want %s", got, want)
		}
		if want == "here" {
			s.passkeyResult("trial-a", false)
		}
	}
	expect(t, "worked", s.passkeyResult("trial-a", true), "made at an unknown address works")
	if n := len(passkeysOf(t, p)); n != 3 {
		t.Errorf("%d are left", n)
	}
}

func TestPasskeyCountersStayAhead(t *testing.T) {
	const page = "http://localhost:3000"
	p := fileStore(t)
	one, two := newQATest(t, p), newQATest(t, p)
	one.makesPasskey("trial-a", "a", "localhost", page)
	seen := uint32(0) // the highest an app saw
	for i := range 6 {
		s := []*qaTest{one, two}[i%2]
		r, said := s.passkey(QARequest{Op: qaPasskeyLoad, Account: "trial-a", Origins: []string{page}})
		if r.Passkey == nil || r.Passkey.Counter < seen {
			t.Fatalf("load %d: %s, %+v after %d", i, said, r.Passkey, seen)
		}
		seen = r.Passkey.Counter + 3
		if i%3 > 0 { // or the session dies before it says so
			s.passkey(QARequest{Op: qaPasskeyUsed, Passkey: &QAPasskey{Credential: "a", Counter: seen}})
		}
	}
}

func TestPasskeysWithAStoreThatFails(t *testing.T) {
	const page = "http://localhost:3000"
	p := fileStore(t)
	s := newQATest(t, p)
	var keys []string
	s.q.teachKey = func(k string) { keys = append(keys, k) }
	s.makesPasskey("trial-a", "a", "localhost", page)
	s.q.store = noPasskeys{s.q.store}
	r, said := s.passkey(QARequest{Op: qaPasskeyLoad, Account: "trial-a", Origins: []string{page}})
	if r.Passkey != nil {
		t.Error("a key left with its counter not saved")
	}
	expect(t, "load", said, "the disk is full")
	expect(t, "save", s.makesPasskey("trial-a", "b", "localhost", page), "the disk is full")
	// Its key is known all the same.
	if got := strings.Join(keys, " "); got != "key+of/a key+of/b" {
		t.Errorf("taught: %s", got)
	}
	// Somebody deleted the first one's key outside poimo-agent.
	s = newQATest(t, p)
	s.makesPasskey("trial-a", "c", "localhost", page)
	s.q.store = keyGone{s.q.store, passkeysOf(t, p)[1].ID}
	if got := s.signs("trial-a", page); got != "a" {
		t.Errorf("with the newest one's key gone: %s", got)
	}
}

type noPasskeys struct{ qaStore }

func (noPasskeys) UpdatePasskey(context.Context, string, func(*secrets.PasskeyRecord)) (secrets.PasskeyRecord, error) {
	return secrets.PasskeyRecord{}, errors.New("the disk is full")
}
func (noPasskeys) AddPasskey(context.Context, secrets.PasskeyRecord) (secrets.Passkey, error) {
	return secrets.Passkey{}, errors.New("the disk is full")
}

type keyGone struct {
	qaStore
	id string
}

func (k keyGone) UpdatePasskey(ctx context.Context, id string, change func(*secrets.PasskeyRecord)) (secrets.PasskeyRecord, error) {
	if id == k.id {
		return secrets.PasskeyRecord{}, secrets.ErrNotFound
	}
	return k.qaStore.UpdatePasskey(ctx, id, change)
}

// A session's redactor knows a key from before the browser has it, whichever of the two is there first.
func TestASessionsPasskeyKeysAreRedacted(t *testing.T) {
	m := &Manager{qaRedactors: map[int64]*transcript.Redactor{}}
	r := transcript.NewRedactor()
	m.qaRedactors[7] = r
	const key = "MIGHAgEAMBMGByqGSM49+/AwEHBG0wawIBAQ=="
	m.learnQAKey(7, key)
	m.learnQAKey(7, key)
	if len(m.qaKeys[7]) != 1 {
		t.Errorf("%d keys", len(m.qaKeys[7]))
	}
	for _, form := range []string{key, strings.NewReplacer("+", "-", "/", "_", "=", "").Replace(key)} {
		b, _ := json.Marshal(r.Prepare(transcript.NewEvent(transcript.ToolResult, time.Now(), map[string]any{"output": "a " + form})))
		if strings.Contains(string(b), strings.TrimRight(form, "=")) {
			t.Errorf("shipped: %s", b)
		}
	}
}

// What the agent is told of the tool, and what it is not.
func TestThePasskeyToolIsOffered(t *testing.T) {
	said := fmt.Sprint(passkeyTool)
	for _, limit := range []string{"Reload the page after the call", "pop-up", "new domain needs a new passkey", "until one works or none is left", "worth reporting", "pass_task"} {
		if !strings.Contains(said, limit) {
			t.Errorf("the tool does not say %q", limit)
		}
		if b, _ := os.ReadFile("prompts/qa_machine.txt"); !strings.Contains(strings.ToLower(string(b)), strings.ToLower(limit)) {
			t.Errorf("the prompt does not say %q", limit)
		}
	}
}
