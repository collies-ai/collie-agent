package session

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/secrets"
	"github.com/collies-ai/collie-agent/internal/transcript"
)

// The tests here use passkeys in the pinned browser, as qa_browser_real_test.go does passwords. CI runs them.

// passkeyApp is an app that signs in with passkeys and as strict as they come: each challenge is good once, signatures are
// verified, a counter has to go up, and a request never lists the credentials it takes.
type passkeyApp struct {
	URL string

	mu         sync.Mutex
	challenges map[string]bool
	keys       map[string]*appKey // by credential id
	said       []string           // what came of each request, in order
}

type appKey struct {
	user    string
	public  *ecdsa.PublicKey
	counter uint32
}

const passkeyPageHTML = `<title>Passkeys</title>
<input id="user" aria-label="User" autocomplete="username webauthn" value="a@qa.test">
<button id="up">Sign up</button><button id="in">Sign in</button><button id="loose">Sign up with no account</button><button id="dialog" onclick="alert(1)">Open a dialog</button><p id="out">nothing yet</p>
<script>
const b64 = (b) => btoa(String.fromCharCode(...new Uint8Array(b)));
const from = (s) => Uint8Array.from(atob(s), (c) => c.charCodeAt(0));
const challenge = async () => from(await (await fetch('/challenge')).text());
let n = 0;
const has = (x) => location.search.includes(x), kept = navigator.credentials.create.bind(navigator.credentials);
// The page around a frame takes the focus when the frame asks it to.
addEventListener('message', (e) => { if (e.data === 'take the focus') { window.focus(); user.focus(); e.source.postMessage('taken', '*'); } });
const giveFocus = () => new Promise((ok) => { addEventListener('message', ok, {once: true}); parent.postMessage('take the focus', '*'); });
const tell = async (what, body) => { const r = await fetch('/' + what, {method: 'POST', body: JSON.stringify(body)}); out.textContent = ++n + ' ' + await r.text(); if (location.search === '?alert=1') alert(out.textContent); };
const signUp = async (residentKey, userVerification) => {
  try {
    const c0 = await challenge();
    if (has('unfocused')) await giveFocus();
    const c = await (has('kept') ? kept : (o) => navigator.credentials.create(o))({publicKey: {challenge: c0, rp: {name: 'App'}, timeout: 60000,
      user: {id: new TextEncoder().encode(user.value), name: user.value, displayName: user.value},
      pubKeyCredParams: [{type: 'public-key', alg: -7}], authenticatorSelection: {residentKey, userVerification}}});
    await tell('up', {user: user.value, id: b64(c.rawId), client: b64(c.response.clientDataJSON), data: b64(c.response.getAuthenticatorData()), key: b64(c.response.getPublicKey())});
  } catch (e) { await tell('failed', 'up ' + e.name); }
};
const signIn = async (more) => {
  try {
    const c = await navigator.credentials.get({publicKey: {challenge: await challenge(), timeout: 60000, userVerification: 'required'}, ...more});
    await tell('in', {id: b64(c.rawId), client: b64(c.response.clientDataJSON), data: b64(c.response.authenticatorData), signature: b64(c.response.signature)});
  } catch (e) { await tell('failed', 'in ' + e.name); }
};
up.onclick = () => signUp('required', 'required');
loose.onclick = () => signUp('discouraged', 'discouraged');
document.getElementById('in').onclick = () => signIn();
if (location.pathname === '/load') signIn();
if (location.pathname === '/autofill') signIn({mediation: 'conditional'});
const inner = new URLSearchParams(location.search).get('frame');
if (inner) { const f = document.createElement('iframe'); f.allow = 'publickey-credentials-get *; publickey-credentials-create *'; f.src = inner; document.body.append(f); }
</script>`

func newPasskeyApp(t *testing.T) *passkeyApp {
	a := &passkeyApp{challenges: map[string]bool{}, keys: map[string]*appKey{}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/challenge":
			c := make([]byte, 32)
			_, _ = rand.Read(c)
			a.challenges[base64.RawURLEncoding.EncodeToString(c)] = true
			fmt.Fprint(w, base64.StdEncoding.EncodeToString(c))
		case "/up", "/in", "/failed":
			var said string
			if r.URL.Path == "/failed" {
				_ = json.Unmarshal(body, &said)
			} else if user, err := a.check(r.URL.Path == "/up", body); err != nil {
				said = r.URL.Path[1:] + " refused: " + err.Error()
			} else {
				said = r.URL.Path[1:] + " as " + user
			}
			a.said = append(a.said, said)
			fmt.Fprint(w, said)
		default:
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, passkeyPageHTML)
		}
	}))
	t.Cleanup(s.Close)
	a.URL = strings.Replace(s.URL, "127.0.0.1", "localhost", 1) // no passkey is for an IP address
	return a
}

// check is what the app's server does with a new passkey or with a signature of one.
func (a *passkeyApp) check(isNew bool, body []byte) (user string, err error) {
	var m struct {
		User, ID                     string
		Client, Data, Key, Signature []byte
	}
	var client struct{ Type, Challenge, Origin string }
	if json.Unmarshal(body, &m) != nil || json.Unmarshal(m.Client, &client) != nil || len(m.Data) < 37 {
		return "", errors.New("not understood")
	}
	rp := sha256.Sum256([]byte("localhost"))
	switch {
	case client.Type != map[bool]string{true: "webauthn.create", false: "webauthn.get"}[isNew]:
		return "", errors.New("wrong type")
	case !a.challenges[client.Challenge]:
		return "", errors.New("unknown challenge")
	case client.Origin != a.URL:
		return "", errors.New("wrong origin")
	case !bytes.Equal(m.Data[:32], rp[:]) || m.Data[32]&1 == 0:
		return "", errors.New("wrong authenticator data")
	}
	delete(a.challenges, client.Challenge)
	counter := binary.BigEndian.Uint32(m.Data[33:37])
	if isNew {
		public, err := x509.ParsePKIXPublicKey(m.Key)
		key, ok := public.(*ecdsa.PublicKey)
		if err != nil || !ok {
			return "", errors.New("wrong key")
		}
		a.keys[m.ID] = &appKey{user: m.User, public: key, counter: counter}
		return m.User, nil
	}
	key := a.keys[m.ID]
	if key == nil {
		return "", errors.New("unknown passkey")
	}
	hash := sha256.Sum256(m.Client)
	signed := sha256.Sum256(append(append([]byte(nil), m.Data...), hash[:]...))
	if !ecdsa.VerifyASN1(key.public, signed[:], m.Signature) {
		return "", errors.New("wrong signature")
	}
	if counter <= key.counter {
		return "", fmt.Errorf("the counter went from %d to %d", key.counter, counter)
	}
	key.counter = counter
	return key.user, nil
}

// results are what came of all the requests so far.
func (a *passkeyApp) results() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.said...)
}

func (a *passkeyApp) forget() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.keys = map[string]*appKey{}
}

// passkeySession is one QA session in the real browser; another on the same profile is a later one there.
type passkeySession struct {
	*guarded
	*qaTest
	dir string
	log *lockedBuffer // what goes to stderr
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func openPasskeySession(t *testing.T, p config.Profile) *passkeySession {
	t.Helper()
	return openPasskeySessionFor(t, p, 0)
}

func openPasskeySessionFor(t *testing.T, p config.Profile, limit time.Duration) *passkeySession {
	t.Helper()
	b := realQABrowser(t)
	node, bad := b.FindNode(context.Background())
	if bad != nil {
		t.Fatal(bad.Message)
	}
	s := &passkeySession{qaTest: newQATest(t, p), log: &lockedBuffer{}}
	s.q.start.Browser.Node, s.q.start.Browser.Server, s.q.start.Browser.Executable = node, b.MCPServer(), b.Executable()
	s.q.teachKey = func(key string) { s.taught = append(s.taught, key) }
	s.q.logf = func(format string, args ...any) { fmt.Fprintf(s.log, format+"\n", args...) }
	base, _ := filepath.EvalSymlinks(t.TempDir())
	s.dir = filepath.Join(base, "work")
	_ = os.Mkdir(s.dir, 0o700)
	s.guarded = openGuardedTo(t, context.Background(), QABrowserServer{Dir: s.dir, Files: filepath.Join(base, browserFiles), Service: s.q, passkeyLimit: limit}, s.log)
	t.Cleanup(s.end)
	return s
}

func (s *passkeySession) end() {
	s.in.Close()
	select {
	case err := <-s.done:
		s.done <- err
	case <-time.After(15 * time.Second):
		s.qaTest.t.Error("the server did not end")
	}
}

func (s *passkeySession) open(address string) string {
	return s.call("browser_navigate", map[string]any{"url": address})
}

// asks calls use_passkey.
func (s *passkeySession) asks(action, account string) string {
	args := map[string]any{"action": action}
	if account != "" {
		args["account"] = account
	}
	return s.call(qaPasskeyTool, args)
}

// press clicks a button as a session does and gives what came of it at the app, with all that the browser's answers said
// until then.
func (s *passkeySession) press(a *passkeyApp, target string) (result, said string) {
	s.qaTest.t.Helper()
	before := len(a.results())
	said = s.call("browser_click", map[string]any{"target": target})
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); {
		if all := a.results(); len(all) > before {
			return all[before], said + s.call("browser_snapshot", map[string]any{})
		}
		said += s.call("browser_snapshot", map[string]any{})
	}
	s.qaTest.t.Errorf("nothing came of %s: %s", target, said)
	return "", said
}

// signs is sign_in and a click on the app's button.
func (s *passkeySession) signs(a *passkeyApp, account string) string {
	s.qaTest.t.Helper()
	expect(s.qaTest.t, "sign_in", s.asks("sign_in", account), "Ready: a saved passkey")
	result, said := s.press(a, "#in")
	expect(s.qaTest.t, "the browser after it", said, "call use_passkey with action worked")
	return result
}

func (s *passkeySession) makes(a *passkeyApp, account string) {
	s.qaTest.t.Helper()
	expect(s.qaTest.t, "create", s.asks("create", account), "Ready: the next passkey")
	result, said := s.press(a, "#up")
	expect(s.qaTest.t, "the app", result, "up as a@qa.test")
	expect(s.qaTest.t, "the browser after it", said, "made a passkey")
}

func passkeysOf(t *testing.T, p config.Profile) []secrets.Passkey {
	t.Helper()
	all, err := secrets.Open(p).Passkeys()
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func TestRealQABrowserPasskeys(t *testing.T) {
	realQABrowser(t)
	t.Parallel()
	p, a := fileStore(t), newPasskeyApp(t)
	s := openPasskeySession(t, p)
	s.open(a.URL)
	expect(t, "with none saved", s.asks("sign_in", "trial-a"), "no saved passkey for the account trial-a on this page. Get in another way")
	s.makes(a, "trial-a")
	saved := passkeysOf(t, p)
	if len(saved) != 1 || saved[0].Origin != a.URL || saved[0].RPID != "localhost" || saved[0].AccountID != 1 || saved[0].Email != "a@qa.test" || saved[0].Project != "shop" || saved[0].UserHandle == "" {
		t.Fatalf("saved: %+v", saved)
	}
	expect(t, "before any sign-in", s.asks("worked", "trial-a"), "no page has signed in")
	expect(t, "the same session", s.signs(a, "trial-a"), "in as a@qa.test")
	expect(t, "its word", s.asks("worked", "trial-a"), "the passkey of trial-a made at "+a.URL+" works")
	expect(t, "once more", s.signs(a, "trial-a"), "in as a@qa.test")
	s.end()

	// Another browser, and a counter that must not go back.
	for range 2 {
		s = openPasskeySession(t, p)
		s.open(a.URL)
		expect(t, "a later session", s.signs(a, "trial-a"), "in as a@qa.test")
		s.end()
	}

	s = openPasskeySession(t, p)
	s.open(a.URL)
	expect(t, "cancel", s.asks("cancel", ""), "closed the prompt")
	for button, want := range map[string]string{"#in": "in NotAllowedError", "#up": "up NotAllowedError", "#loose": "up NotAllowedError"} {
		if got, _ := s.press(a, button); got != want {
			t.Errorf("%s when cancelled: %q", button, got)
		}
	}
	expect(t, "after a cancel", s.signs(a, "trial-a"), "in as a@qa.test")

	// One of no account is for this session and is written nowhere.
	expect(t, "of no account", s.asks("sign_in", ""), "no saved passkey for this session")
	s.makes(a, "")
	expect(t, "of no account", s.signs(a, ""), "in as a@qa.test")
	if now := passkeysOf(t, p); len(now) != 1 {
		t.Errorf("saved: %+v", now)
	}
	files, _ := filepath.Glob(filepath.Join(p.Dir, "*"))
	for _, f := range files {
		if b, _ := os.ReadFile(f); bytes.Contains(b, []byte(s.q.passkeys.own[0].Key.Reveal())) {
			t.Errorf("%s has its key", f)
		}
	}

	// An app that does not ask for one a browser lists.
	expect(t, "create", s.asks("create", "trial-b"), "Ready")
	result, _ := s.press(a, "#loose")
	expect(t, "a sign-up that asks for little", result, "up as")
	expect(t, "signing in with it", s.signs(a, "trial-b"), "in as")
}

func TestRealQABrowserPasskeysOfTwoApps(t *testing.T) {
	realQABrowser(t)
	t.Parallel()
	p, one, two := fileStore(t), newPasskeyApp(t), newPasskeyApp(t)
	s := openPasskeySession(t, p)
	for _, a := range []*passkeyApp{one, two} {
		s.open(a.URL)
		s.makes(a, "trial-a")
	}
	check := func(when string) {
		t.Helper()
		for _, a := range []*passkeyApp{one, two, one} {
			s.open(a.URL)
			expect(t, when, s.signs(a, "trial-a"), "in as a@qa.test")
		}
	}
	check("in the same session")
	s.end()
	s = openPasskeySession(t, p)
	check("in a later one")
	for _, a := range []*passkeyApp{two, one} {
		s.open(a.URL)
		expect(t, "before its word", s.signs(a, "trial-a"), "in as")
		expect(t, "its word", s.asks("worked", "trial-a"), "works")
		check("after worked")
	}
	if all := passkeysOf(t, p); len(all) != 2 {
		t.Errorf("saved: %+v", all)
	}

	// One made in a frame is the frame's, also when its rpId is as valid for the page around it.
	s.open(one.URL + "/?frame=" + url.QueryEscape(two.URL))
	_, inner, _ := strings.Cut(s.call("browser_snapshot", map[string]any{}), "iframe")
	expect(t, "create", s.asks("create", "trial-b"), "Ready")
	result, said := s.press(two, refOf(inner, `button "Sign up"`))
	expect(t, "in a frame", result, "up as")
	expect(t, "in a frame", said, "The app at "+two.URL+" made a passkey for trial-b")
	expect(t, "sign_in", s.asks("sign_in", "trial-b"), "made at "+two.URL)
	result, _ = s.press(two, refOf(inner, `button "Sign in"`))
	expect(t, "in a frame", result, "in as")
}

// Two apps in one page, both with an address the passkey is valid for: the one that made it is noted wherever the focus is,
// and when the browser does not tell, none is.
func TestRealQABrowserPasskeysMadeInAFrame(t *testing.T) {
	realQABrowser(t)
	t.Parallel()
	p, outer, inner := fileStore(t), newPasskeyApp(t), newPasskeyApp(t)
	s := openPasskeySession(t, p)
	s.open(outer.URL)
	s.makes(outer, "trial-a")
	for i, c := range []struct {
		query, made string
		in          *passkeyApp
	}{
		{"?unfocused", inner.URL, inner},
		{"", outer.URL, outer},
		{"?kept", "", inner},
		{"?unfocused", inner.URL, inner}, // the same tab again, after one that was not heard
	} {
		s.open(outer.URL + "/?frame=" + url.QueryEscape(inner.URL+"/"+c.query))
		target := "#up"
		if c.in == inner {
			_, in, _ := strings.Cut(s.call("browser_snapshot", map[string]any{}), "iframe")
			target = refOf(in, `button "Sign up"`)
		}
		expect(t, "create", s.asks("create", "trial-a"), "Ready")
		result, _ := s.press(c.in, target)
		expect(t, c.query, result, "up as")
		for end := time.Now().Add(10 * time.Second); len(passkeysOf(t, p)) < i+2 && time.Now().Before(end); {
			s.call("browser_snapshot", map[string]any{})
		}
		all := passkeysOf(t, p)
		if len(all) != i+2 || all[i+1].Origin != c.made {
			t.Fatalf("%d, %q: want one made at %q: %+v", i, c.query, c.made, all)
		}
	}
	// The inner app's word drops its own older one alone.
	s.open(inner.URL)
	expect(t, "the inner app", s.signs(inner, "trial-a"), "in as")
	expect(t, "its word", s.asks("worked", "trial-a"), "The older ones made there were dropped: 1.")
	if all := passkeysOf(t, p); len(all) != 4 {
		t.Errorf("saved: %+v", all)
	}
}

func TestRealQABrowserPasskeysOfAnAppThatForgets(t *testing.T) {
	realQABrowser(t)
	t.Parallel()
	p, a, other := fileStore(t), newPasskeyApp(t), newPasskeyApp(t)
	s := openPasskeySession(t, p)
	s.open(other.URL)
	s.makes(other, "trial-a")
	s.open(a.URL)
	s.makes(a, "trial-a")
	s.makes(a, "trial-a")
	a.forget()
	s.end()

	s = openPasskeySession(t, p)
	s.open(a.URL)
	// Its own two, the newest first, and then the other app's, which its rpId allows.
	expect(t, "with no word", s.signs(a, "trial-a"), "in refused: unknown passkey")
	for i, want := range []string{"There is another one", "There is another one", "No saved passkey is left"} {
		expect(t, fmt.Sprint("try ", i), s.signs(a, "trial-a"), "in refused: unknown passkey")
		expect(t, fmt.Sprint("the word on try ", i), s.asks("refused", "trial-a"), want)
	}
	expect(t, "with none left", s.asks("sign_in", "trial-a"), "no saved passkey is left for the account trial-a on this page")
	if all := passkeysOf(t, p); len(all) != 3 {
		t.Errorf("refused ones are deleted: %+v", all)
	}
	// What one page refuses, the other app still takes.
	s.open(other.URL)
	expect(t, "the other app", s.signs(other, "trial-a"), "in as")

	s.open(a.URL)
	s.makes(a, "trial-a")
	expect(t, "the new one", s.signs(a, "trial-a"), "in as a@qa.test")
	expect(t, "its word", s.asks("worked", ""), "The older ones made there were dropped: 2.")
	all := passkeysOf(t, p)
	if len(all) != 2 || all[0].Origin != other.URL || all[1].Origin != a.URL {
		t.Errorf("saved: %+v", all)
	}
}

// twoAccounts is a profile with a passkey of trial-a and one of trial-b for an app.
func twoAccounts(t *testing.T) (config.Profile, *passkeyApp) {
	t.Helper()
	p, a := fileStore(t), newPasskeyApp(t)
	s := openPasskeySession(t, p)
	s.open(a.URL)
	s.makes(a, "trial-a")
	s.call("browser_type", map[string]any{"target": "#user", "text": "b@qa.test"})
	expect(t, "create", s.asks("create", "trial-b"), "Ready")
	if got, _ := s.press(a, "#up"); got != "up as b@qa.test" {
		t.Errorf("trial-b: %s", got)
	}
	s.end()
	return p, a
}

// quiet opens each page that asks by itself and presses the buttons, and sees that no page gets an answer.
func (s *passkeySession) quiet(a *passkeyApp, when string) {
	t := s.qaTest.t
	t.Helper()
	before := len(a.results())
	for _, path := range []string{"/load", "/autofill", "/"} {
		s.open(a.URL + path)
		if path == "/" {
			s.call("browser_click", map[string]any{"target": "#in"})
			s.call("browser_click", map[string]any{"target": "#up"})
		}
	}
	time.Sleep(300 * time.Millisecond)
	for _, got := range a.results()[before:] {
		// OperationError is a request that met one still waiting.
		if !strings.Contains(got, "NotAllowedError") && !strings.Contains(got, "NotSupportedError") && !strings.Contains(got, "OperationError") {
			t.Errorf("%s: %s", when, got)
		}
	}
}

func TestRealQABrowserPasskeysOnlyWhenAsked(t *testing.T) {
	realQABrowser(t)
	t.Parallel()
	p, a := twoAccounts(t)
	s := openPasskeySession(t, p)
	s.quiet(a, "before the first call")
	for account, want := range map[string]string{"trial-a": "in as a@qa.test", "trial-b": "in as b@qa.test"} {
		s.open(a.URL)
		expect(t, account, s.signs(a, account), want)
		s.quiet(a, "after "+account+" was used")
	}
	// A page that asks by itself gets in once the session asked, and only as that account.
	for _, path := range []string{"/load", "/autofill"} {
		s.open(a.URL)
		expect(t, path, s.asks("sign_in", "trial-b"), "Ready")
		before := len(a.results())
		said := s.open(a.URL+path) + s.call("browser_snapshot", map[string]any{})
		if got := a.results()[before:]; len(got) != 1 || got[0] != "in as b@qa.test" {
			t.Errorf("%s: %q", path, got)
		}
		expect(t, path, said, "The page used the passkey of trial-b")
	}
	s.open(a.URL)
	expect(t, "sign_in", s.asks("sign_in", "trial-a"), "Ready")
	expect(t, "an account of no task", s.asks("sign_in", "trial-c"), "ERROR: Nothing was prepared: the task does not name that account")
	s.quiet(a, "after an account of no task")
}

func TestRealQABrowserPasskeyRequestsEnd(t *testing.T) {
	realQABrowser(t)
	t.Parallel()
	p, a := twoAccounts(t)
	t.Run("by themselves", func(t *testing.T) {
		t.Parallel()
		s := openPasskeySessionFor(t, p, time.Second)
		b := newPasskeyApp(t)
		s.open(b.URL)
		expect(t, "sign_in", s.asks("sign_in", "trial-a"), "Ready")
		time.Sleep(2 * time.Second)
		expect(t, "once its time is over", s.call("browser_snapshot", map[string]any{}), "the page used nothing")
		s.quiet(b, "after its time")
	})
	t.Run("with another call, and with the browser", func(t *testing.T) {
		t.Parallel()
		s := openPasskeySession(t, p)
		s.open(a.URL)
		expect(t, "sign_in", s.asks("sign_in", "trial-a"), "Ready")
		s.call("browser_tabs", map[string]any{"action": "new"})
		s.open(a.URL)
		expect(t, "sign_in in another tab", s.signs(a, "trial-b"), "in as b@qa.test")
		s.call("browser_tabs", map[string]any{"action": "select", "index": 0})
		s.quiet(a, "in the first tab")
		expect(t, "sign_in", s.asks("sign_in", "trial-a"), "Ready")
		s.poimo.err = &machine.StatusError{Status: 409, Code: "not_held"}
		expect(t, "with its task lost", s.asks("sign_in", "trial-a"), "does not hold its task now")
		expect(t, "with its task lost", s.asks("create", ""), "does not hold its task now")
		s.quiet(a, "with its task lost")
		s.poimo.err = nil
		s.open(a.URL)
		expect(t, "sign_in", s.asks("sign_in", "trial-a"), "Ready")
		s.call("browser_close", map[string]any{})
		s.quiet(a, "in a new browser")
	})
	t.Run("with a word about one that was not used", func(t *testing.T) {
		t.Parallel()
		s := openPasskeySession(t, p)
		b := newPasskeyApp(t)
		s.open(b.URL)
		for _, word := range []string{"refused", "worked"} {
			expect(t, "sign_in", s.asks("sign_in", "trial-a"), "Ready")
			expect(t, word, s.asks(word, "trial-a"), "no page has signed in")
			s.quiet(b, "after "+word)
		}
	})
	t.Run("with their tab", func(t *testing.T) {
		t.Parallel()
		s := openPasskeySession(t, p)
		b := newPasskeyApp(t)
		s.open(b.URL)
		s.call("browser_tabs", map[string]any{"action": "new"})
		s.open(b.URL)
		expect(t, "sign_in", s.asks("sign_in", "trial-a"), "Ready")
		s.call("browser_tabs", map[string]any{"action": "close"})
		s.quiet(b, "in the tab that is left")
		if s.call("browser_snapshot", map[string]any{}); strings.Contains(strings.Join(s.said, ""), "The browser was closed") {
			t.Error("the browser was closed with the tab")
		}
	})
	t.Run("while a dialog is open", func(t *testing.T) {
		t.Parallel()
		s := openPasskeySession(t, p)
		b := newPasskeyApp(t)
		s.open(b.URL + "/?alert=1")
		expect(t, "sign_in", s.asks("sign_in", "trial-a"), "Ready")
		s.call("browser_click", map[string]any{"target": "#in"})
		s.call("browser_handle_dialog", map[string]any{"accept": true})
		expect(t, "after it", s.asks("refused", "trial-a"), "Noted: the passkey of trial-a")
		// One that is open before the page used the passkey: the browser cannot be asked, so it is closed.
		for _, action := range []string{"refused", "sign_in"} {
			s.open(b.URL)
			expect(t, "sign_in", s.asks("sign_in", "trial-b"), "Ready")
			s.call("browser_click", map[string]any{"target": "#dialog"})
			expect(t, action+" with a dialog", s.asks(action, "trial-b"), "The browser was closed")
			s.quiet(b, "after "+action+" with a dialog")
		}
	})
}

// The keys a session made and used, looked for wherever somebody could read them.
func TestRealQABrowserPasskeyKeysStayHidden(t *testing.T) {
	realQABrowser(t)
	t.Setenv("DEBUG", "pw:protocol,pw:api,pw:*")
	t.Setenv("DEBUG_FILE", filepath.Join(t.TempDir(), "debug.log"))
	p, a := fileStore(t), newPasskeyApp(t)
	var sessions []*passkeySession
	for i := range 2 {
		s := openPasskeySession(t, p)
		sessions = append(sessions, s)
		s.open(a.URL)
		if i == 0 {
			s.makes(a, "trial-a")
			s.makes(a, "")
		}
		expect(t, "sign_in", s.signs(a, "trial-a"), "in as")
		s.asks("worked", "trial-a")
		s.call("browser_console_messages", map[string]any{"level": "debug"})
		s.call("browser_network_requests", map[string]any{"static": true})
		s.call("browser_network_request", map[string]any{"index": 1, "part": "response-body"})
		s.call("browser_take_screenshot", map[string]any{"filename": "result.png"})
		s.end()
	}
	var keys []string
	for _, e := range passkeysOf(t, p) {
		rec, err := secrets.Open(p).UpdatePasskey(context.Background(), e.ID, func(*secrets.PasskeyRecord) {})
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, rec.Key.Reveal())
	}
	keys = append(keys, sessions[0].q.passkeys.own[0].Key.Reveal())
	if len(keys) != 2 {
		t.Fatalf("%d keys", len(keys))
	}
	texts := map[string]string{"DEBUG_FILE": ""}
	if b, err := os.ReadFile(os.Getenv("DEBUG_FILE")); err == nil {
		texts["DEBUG_FILE"] = string(b)
	}
	redact := transcript.NewRedactor()
	for i, s := range sessions {
		for _, key := range s.taught {
			redact.AddKey(key)
		}
		for j, said := range s.said {
			texts[fmt.Sprintf("session %d, answer %d", i, j)] = said
			event, _ := json.Marshal(redact.Prepare(transcript.NewEvent(transcript.ToolResult, time.Now(), map[string]any{"output": said})))
			texts[fmt.Sprintf("session %d, event %d", i, j)] = string(event)
		}
		texts[fmt.Sprintf("session %d, stderr and log", i)] = s.log.String()
		if strings.Contains(s.log.String(), "pw:") {
			t.Errorf("Playwright got DEBUG: %.300s", s.log.String())
		}
		entries, _ := os.ReadDir(s.dir)
		if len(entries) == 0 {
			t.Error("the session has no files")
		}
		for _, e := range entries {
			b, _ := os.ReadFile(filepath.Join(s.dir, e.Name()))
			texts[fmt.Sprintf("session %d, file %s", i, e.Name())] = string(b)
		}
	}
	// Were one to get there all the same, it would not be shipped.
	for i, key := range keys {
		raw, err := base64.StdEncoding.DecodeString(key)
		if err != nil {
			t.Fatal(err)
		}
		forms := []string{key, base64.RawURLEncoding.EncodeToString(raw), base64.URLEncoding.EncodeToString(raw)}
		for j, form := range forms {
			event, _ := json.Marshal(redact.Prepare(transcript.NewEvent(transcript.ToolResult, time.Now(), map[string]any{"output": "it is " + form, "input": map[string]any{"a": form}})))
			texts[fmt.Sprintf("key %d, form %d in an event", i, j)] = string(event)
		}
		for what, text := range texts {
			for _, form := range forms {
				if strings.Contains(text, strings.TrimRight(form, "=")) {
					t.Errorf("%s has key %d", what, i)
				}
			}
		}
	}
}
