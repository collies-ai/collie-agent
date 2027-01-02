package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// key is a passkey in an authenticator, with what a test can make it get wrong.
type key struct {
	id      []byte
	private *ecdsa.PrivateKey
	handle  []byte
	counter uint32
}

// lie changes an answer. The zero value is an honest one.
type lie struct {
	origin    string
	kind      string
	rpID      string
	absent    bool   // no user presence
	signed    string // what was signed instead
	handle    []byte
	crossSite bool
}

type options struct {
	Challenge b64url `json:"challenge"`
	RPID      string `json:"rpId"`
	RP        struct {
		ID string `json:"id"`
	} `json:"rp"`
	User struct {
		ID b64url `json:"id"`
	} `json:"user"`
	Allow   []credentialRef `json:"allowCredentials"`
	Exclude []credentialRef `json:"excludeCredentials"`
	Error   string          `json:"error"`
	Email   string          `json:"email"`
}

// call posts as the page's script does: a form to start, JSON to finish.
func (b *browser) call(path string, body any) options {
	b.t.Helper()
	var response *http.Response
	var err error
	if form, ok := body.(url.Values); ok {
		response, err = b.client.PostForm(b.base+path, form)
	} else {
		raw, _ := json.Marshal(body)
		response, err = b.client.Post(b.base+path, "text/plain", bytes.NewReader(raw))
	}
	if err != nil {
		b.t.Fatal(err)
	}
	defer response.Body.Close()
	var o options
	if err := json.NewDecoder(response.Body).Decode(&o); err != nil {
		b.t.Fatalf("%s: %v", path, err)
	}
	if (response.StatusCode == http.StatusOK) != (o.Error == "") {
		b.t.Fatalf("%s: status %d with error %q", path, response.StatusCode, o.Error)
	}
	return o
}

func (b *browser) start(path, email string) options {
	b.t.Helper()
	o := b.call(path, url.Values{"email": {email}})
	if o.Error != "" {
		b.t.Fatalf("%s: %s", path, o.Error)
	}
	return o
}

func (b *browser) startAdding() options {
	b.t.Helper()
	o := b.call("/passkey/add", url.Values{"page": {b.pageToken()}})
	if o.Error != "" {
		b.t.Fatal(o.Error)
	}
	return o
}

func or(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func (b *browser) clientData(kind string, challenge []byte, l lie) []byte {
	raw, _ := json.Marshal(map[string]any{
		"type": or(l.kind, kind), "challenge": b64url(challenge), "origin": or(l.origin, b.base), "crossOrigin": l.crossSite,
	})
	return raw
}

func authData(l lie, flags byte, counter uint32) []byte {
	hash := sha256.Sum256([]byte(or(l.rpID, "localhost")))
	if !l.absent {
		flags |= 1
	}
	return binary.BigEndian.AppendUint32(append(hash[:], flags), counter)
}

func answer(id, clientData, data, signature, handle []byte) any {
	return map[string]any{"rawId": b64url(id), "response": map[string]any{
		"clientDataJSON": b64url(clientData), "authenticatorData": b64url(data),
		"signature": b64url(signature), "userHandle": b64url(handle),
	}}
}

// create makes a passkey for a request and returns the answer to post.
func (b *browser) create(o options, l lie) (*key, any) {
	b.t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		b.t.Fatal(err)
	}
	k := &key{id: randomBytes(32), private: private, handle: o.User.ID, counter: 1}
	data := append(authData(l, flagNewPasskey, k.counter), make([]byte, 16)...)
	data = append(binary.BigEndian.AppendUint16(data, uint16(len(k.id))), k.id...)
	x, y := make([]byte, 32), make([]byte, 32)
	data = append(append(data, "\xa5\x01\x02\x03\x26\x20\x01\x21\x58\x20"...), private.X.FillBytes(x)...)
	data = append(append(data, "\x22\x58\x20"...), private.Y.FillBytes(y)...)
	return k, answer(k.id, b.clientData("webauthn.create", o.Challenge, l), data, nil, nil)
}

// use signs a request with the counter the key has now.
func (b *browser) use(k *key, o options, l lie) any {
	b.t.Helper()
	clientData, data := b.clientData("webauthn.get", o.Challenge, l), authData(l, 0, k.counter)
	clientHash := sha256.Sum256(clientData)
	signed := sha256.Sum256(append(slices.Concat(data, clientHash[:]), l.signed...))
	signature, err := ecdsa.SignASN1(rand.Reader, k.private, signed[:])
	if err != nil {
		b.t.Fatal(err)
	}
	handle := k.handle
	if l.handle != nil {
		handle = l.handle
	}
	return answer(k.id, clientData, data, signature, handle)
}

func (b *browser) signUpWithPasskey(email string) *key {
	b.t.Helper()
	k, made := b.create(b.start("/passkey/sign-up", email), lie{})
	if o := b.call("/passkey/created", made); o.Email != email {
		b.t.Fatalf("signed up %q, want %q: %s", o.Email, email, o.Error)
	}
	return k
}

func (b *browser) signInWithPasskey(k *key, typed, want string) {
	b.t.Helper()
	k.counter++
	if o := b.call("/passkey/used", b.use(k, b.start("/passkey/sign-in", typed), lie{})); o.Email != want {
		b.t.Fatalf("signed in %q, want %q: %s", o.Email, want, o.Error)
	}
	b.want("/account", "Signed in as <strong>"+want)(b.get("/account"))
}

func (b *browser) wantSignedOut() {
	b.t.Helper()
	b.want("/sign-in", "")(b.get("/account"))
}

// startSiteWithoutEmail is the site as it runs with no settings.
func startSiteWithoutEmail(t *testing.T, data string) *testSite {
	ts := startSite(t, data)
	ts.mail = nil
	return ts
}

const otherEmail = "trial-b@poimo.example"

func TestPasskeySignUpAndSignIn(t *testing.T) {
	t.Parallel()
	data := filepath.Join(t.TempDir(), "accounts.json")
	ts := startSiteWithoutEmail(t, data)
	b := ts.browser()
	k := b.signUpWithPasskey(testTo)
	b.want("/account", "last counter 1")(b.get("/account"))
	if _, page := b.get("/account"); strings.Contains(page, "stop working") {
		t.Error("an account with no password offers to stop it")
	}
	if o := b.call("/passkey/sign-up", url.Values{"email": {testTo}}); !strings.Contains(o.Error, "already an account") {
		t.Errorf("second sign-up: %q", o.Error)
	}
	b.post("/sign-out")
	b.wantSignedOut()

	if o := b.start("/passkey/sign-in", testTo); len(o.Allow) != 1 || !bytes.Equal(o.Allow[0].ID, k.id) || o.RPID != "localhost" {
		t.Errorf("sign-in with an email asks for %+v", o)
	}
	b.signInWithPasskey(k, testTo, testTo)
	b.post("/sign-out")
	if o := b.start("/passkey/sign-in", ""); len(o.Allow) != 0 {
		t.Errorf("sign-in without an email names %v", o.Allow)
	}
	b.signInWithPasskey(k, "", testTo)

	// A restart keeps the account, the passkey and its counter.
	ts = startSiteWithoutEmail(t, data)
	b = ts.browser()
	k.counter = 2
	if o := b.call("/passkey/used", b.use(k, b.start("/passkey/sign-in", ""), lie{})); !strings.Contains(o.Error, "it sent 2, and the last one was 3") {
		t.Errorf("old counter after a restart: %q", o.Error)
	}
	k.counter = 3
	b.signInWithPasskey(k, "", testTo)

	for email, want := range map[string]string{"": "plain email", "no address": "plain email"} {
		if o := b.call("/passkey/sign-up", url.Values{"email": {email}}); !strings.Contains(o.Error, want) {
			t.Errorf("sign-up with %q: %q", email, o.Error)
		}
	}
	if o := b.call("/passkey/sign-in", url.Values{"email": {"nobody@poimo.example"}}); !strings.Contains(o.Error, "no account") {
		t.Errorf("sign-in with no account: %q", o.Error)
	}
}

func TestPasskeyRefusals(t *testing.T) {
	t.Parallel()
	ts := startSiteWithoutEmail(t, filepath.Join(t.TempDir(), "accounts.json"))
	b := ts.browser()
	other := b.signUpWithPasskey(otherEmail)
	k := b.signUpWithPasskey(testTo)
	b.post("/sign-out")
	k.counter = 5
	b.signInWithPasskey(k, "", testTo)
	b.post("/sign-out")

	for name, c := range map[string]struct {
		lie     lie
		counter uint32
		typed   string
		key     *key
		want    string
	}{
		"another origin":        {lie: lie{origin: ts.other}, want: "another site"},
		"another scheme":        {lie: lie{origin: "https://" + ts.appHost}, want: "another site"},
		"a frame elsewhere":     {lie: lie{crossSite: true}, want: "another site"},
		"another rpId":          {lie: lie{rpID: "example.com"}, want: "belongs to another site"},
		"nobody present":        {lie: lie{absent: true}, want: "person is present"},
		"a bad signature":       {lie: lie{signed: "more"}, want: "signature is wrong"},
		"an answer to create":   {lie: lie{kind: "webauthn.create"}, want: "another kind"},
		"the same counter":      {counter: 6, want: "it sent 6, and the last one was 6"},
		"a lower counter":       {counter: 2, want: "it sent 2, and the last one was 6"},
		"no counter":            {counter: 0, want: "it sent 0, and the last one was 6"},
		"another user handle":   {lie: lie{handle: other.handle}, want: "another account"},
		"no user handle":        {lie: lie{handle: []byte{}}, want: "did not say whose"},
		"another account's key": {typed: otherEmail, want: "another account"},
		"an unknown passkey":    {key: &key{id: randomBytes(32), private: k.private, handle: k.handle}, want: "does not know"},
		"somebody else's key":   {key: &key{id: k.id, private: other.private, handle: k.handle}, want: "signature is wrong"},
	} {
		t.Run(name, func(t *testing.T) {
			used := k
			if c.key != nil {
				used = c.key
			}
			used.counter = c.counter
			if !strings.Contains(name, "counter") {
				used.counter = 100
			}
			o := b.call("/passkey/used", b.use(used, b.start("/passkey/sign-in", c.typed), c.lie))
			if !strings.Contains(o.Error, c.want) {
				t.Errorf("error = %q, want %q", o.Error, c.want)
			}
			b.wantSignedOut()
		})
	}

	// None of them moved the counter, and the passkey still works.
	k.counter = 6
	b.signInWithPasskey(k, testTo, testTo)
}

func TestPasskeyChallengeWorksOnce(t *testing.T) {
	t.Parallel()
	ts := startSiteWithoutEmail(t, filepath.Join(t.TempDir(), "accounts.json"))
	b := ts.browser()
	const gone = "already used"

	o := b.start("/passkey/sign-up", testTo)
	k, made := b.create(o, lie{})
	b.call("/passkey/created", made)
	if _, again := b.create(o, lie{}); !strings.Contains(b.call("/passkey/created", again).Error, gone) {
		t.Error("a sign-up challenge worked twice")
	}

	o = b.start("/passkey/sign-in", "")
	k.counter = 2
	if first := b.call("/passkey/used", b.use(k, o, lie{})); first.Email != testTo {
		t.Fatal(first.Error)
	}
	k.counter = 3
	if again := b.call("/passkey/used", b.use(k, o, lie{})); !strings.Contains(again.Error, gone) {
		t.Errorf("a sign-in challenge worked twice: %q", again.Error)
	}

	// A refused answer uses it up too.
	o = b.start("/passkey/sign-in", "")
	b.call("/passkey/used", b.use(k, o, lie{signed: "more"}))
	if again := b.call("/passkey/used", b.use(k, o, lie{})); !strings.Contains(again.Error, gone) {
		t.Errorf("a challenge worked after a refusal: %q", again.Error)
	}

	o = b.start("/passkey/sign-in", "")
	if stranger := ts.browser().call("/passkey/used", b.use(k, o, lie{})); !strings.Contains(stranger.Error, gone) {
		t.Errorf("another browser's challenge: %q", stranger.Error)
	}
	if made := b.call("/passkey/used", b.use(k, options{Challenge: randomBytes(32)}, lie{})); !strings.Contains(made.Error, gone) {
		t.Errorf("a made-up challenge: %q", made.Error)
	}
	o = b.start("/passkey/sign-in", "")
	ts.clockSkew += challengeLife + time.Second
	if late := b.call("/passkey/used", b.use(k, o, lie{})); !strings.Contains(late.Error, gone) {
		t.Errorf("an old challenge: %q", late.Error)
	}
}

func TestPasskeySignUpRefusals(t *testing.T) {
	t.Parallel()
	ts := startSiteWithoutEmail(t, filepath.Join(t.TempDir(), "accounts.json"))
	b := ts.browser()
	for name, c := range map[string]struct {
		lie  lie
		want string
	}{
		"another origin":    {lie{origin: ts.other}, "another site"},
		"another rpId":      {lie{rpID: "example.com"}, "belongs to another site"},
		"nobody present":    {lie{absent: true}, "person is present"},
		"an answer to get":  {lie{kind: "webauthn.get"}, "another kind"},
		"a frame elsewhere": {lie{crossSite: true}, "another site"},
	} {
		_, made := b.create(b.start("/passkey/sign-up", testTo), c.lie)
		if o := b.call("/passkey/created", made); !strings.Contains(o.Error, c.want) {
			t.Errorf("%s: %q, want %q", name, o.Error, c.want)
		}
	}
	if len(ts.accounts.accounts) > 0 {
		t.Errorf("accounts = %v", ts.accounts.accounts)
	}

	// The email was taken while the browser was asking.
	_, late := b.create(b.start("/passkey/sign-up", testTo), lie{})
	b.signUpWithPasskey(testTo)
	if o := b.call("/passkey/created", late); !strings.Contains(o.Error, "already an account") {
		t.Errorf("late sign-up: %q", o.Error)
	}
}

func TestNewPasskeyReadsOnlyItsForm(t *testing.T) {
	t.Parallel()
	b := &browser{t: t, base: "http://localhost"}
	_, made := b.create(options{}, lie{})
	raw, _ := json.Marshal(made)
	var c credential
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	whole := []byte(c.Response.AuthenticatorData)
	read := func(raw []byte) error {
		data, err := readAuthenticatorData(raw)
		if err == nil {
			_, err = data.newPasskey()
		}
		return err
	}
	if err := read(append(bytes.Clone(whole), 0xa0)); err != nil { // extensions may follow
		t.Error(err)
	}
	for n := range whole {
		if read(whole[:n]) == nil {
			t.Errorf("read a passkey from %d of %d bytes", n, len(whole))
		}
	}
	offCurve := bytes.Clone(whole)
	offCurve[len(offCurve)-1] ^= 1
	if read(offCurve) == nil {
		t.Error("took a point that is not on the curve")
	}
}

func TestAddPasskeyToAPasswordAccount(t *testing.T) {
	t.Parallel()
	ts := startSite(t, filepath.Join(t.TempDir(), "accounts.json"))
	b := ts.browser()
	if o := b.call("/passkey/add", url.Values{}); !strings.Contains(o.Error, "not signed in") {
		t.Errorf("signed out: %q", o.Error)
	}
	b.post("/sign-up", "email", testTo, "password", firstPassword)
	if o := b.call("/passkey/sign-in", url.Values{"email": {testTo}}); !strings.Contains(o.Error, "has no passkey") {
		t.Errorf("before adding one: %q", o.Error)
	}
	add := func() *key {
		k, made := b.create(b.startAdding(), lie{})
		if o := b.call("/passkey/created", made); o.Email != testTo {
			t.Fatal(o.Error)
		}
		return k
	}
	first, second := add(), add()
	if !bytes.Equal(first.handle, second.handle) {
		t.Error("one account got two user handles")
	}
	if o := b.startAdding(); len(o.Exclude) != 2 {
		t.Errorf("excludes %v", o.Exclude)
	}

	// Stopping and resetting the password leaves the passkeys alone.
	b.want("/account", "no longer works")(b.post("/account/stop-password", "page", b.pageToken()))
	b.post("/sign-out")
	b.signInWithPasskey(first, testTo, testTo)
	b.post("/reset", "email", testTo)
	b.post("/reset/code", "code", ts.lastCode())
	b.want("/sign-in", "password was changed")(b.post("/reset/password", "password", secondPassword))
	b.wantSignedOut()
	b.signInWithPasskey(second, "", testTo)
	b.post("/sign-out")
	b.want("/account", testTo)(b.post("/sign-in", "email", testTo, "password", secondPassword))

	// Signed out while the browser was asking.
	_, late := b.create(b.startAdding(), lie{})
	b.post("/sign-out")
	if o := b.call("/passkey/created", late); !strings.Contains(o.Error, "not signed in") {
		t.Errorf("signed out meanwhile: %q", o.Error)
	}
}

func TestDeleteAccount(t *testing.T) {
	t.Parallel()
	data := filepath.Join(t.TempDir(), "accounts.json")
	ts := startSite(t, data)
	b, elsewhere := ts.browser(), ts.browser()
	old := b.signUpWithPasskey(testTo)
	elsewhere.signInWithPasskey(old, "", testTo)
	b.post("/reset", "email", testTo)
	b.want("/reset/password", "")(b.post("/reset/code", "code", ts.lastCode()))
	_, late := b.create(b.startAdding(), lie{})

	b.want("/", "account was deleted")(b.post("/account/delete", "page", b.pageToken()))
	b.wantSignedOut()
	elsewhere.wantSignedOut()
	b.want("/reset/password", codeGone)(b.post("/reset/password", "password", firstPassword))
	old.counter++
	if o := b.call("/passkey/used", b.use(old, b.start("/passkey/sign-in", ""), lie{})); !strings.Contains(o.Error, "does not know") {
		t.Errorf("a deleted account's passkey: %q", o.Error)
	}
	if raw, err := os.ReadFile(data); err != nil || strings.TrimSpace(string(raw)) != "{}" {
		t.Errorf("file = %s, %v", raw, err)
	}

	// The email can sign up again, and what the old account had asked for does not count for the new one.
	b.signUpWithPasskey(testTo)
	if o := b.call("/passkey/created", late); !strings.Contains(o.Error, "not signed in") {
		t.Errorf("the deleted account's request: %q", o.Error)
	}
	b.want("/sign-in", "")(ts.browser().post("/account/delete"))
	if len(ts.accounts.accounts) != 1 {
		t.Error("a signed-out browser deleted an account")
	}
}

// A's account page is still open when another tab signs in as B: its buttons change neither account.
func TestStaleAccountPage(t *testing.T) {
	t.Parallel()
	data := filepath.Join(t.TempDir(), "accounts.json")
	ts := startSiteWithoutEmail(t, data)
	b := ts.browser()
	a := b.signUpWithPasskey(testTo)
	stale := b.pageToken()
	b.post("/sign-up", "email", otherEmail, "password", firstPassword)
	made, answer := b.create(b.startAdding(), lie{})
	if o := b.call("/passkey/created", answer); o.Email != otherEmail {
		t.Fatal(o.Error)
	}
	before, err := os.ReadFile(data)
	if err != nil {
		t.Fatal(err)
	}

	for _, page := range []string{stale, "", pageToken("")} {
		for _, path := range []string{"/account/delete", "/account/stop-password"} {
			b.want(path, "Nothing was changed")(b.post(path, "page", page))
		}
		if o := b.call("/passkey/add", url.Values{"page": {page}}); !strings.Contains(o.Error, "Nothing was changed") {
			t.Errorf("add: %q", o.Error)
		}
	}
	if after, err := os.ReadFile(data); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the accounts changed: %v\n%s", err, after)
	}
	b.signInWithPasskey(made, "", otherEmail)
	b.signInWithPasskey(a, "", testTo)

	// Signed out, a form left open does nothing either.
	stale = b.pageToken()
	b.post("/sign-out")
	b.want("/sign-in", "")(b.post("/account/delete", "page", stale))
	b.signInWithPasskey(a, "", testTo)
}

// A file that cannot be written refuses the sign-in and leaves the counter as it was, in memory too.
func TestCounterThatCannotBeSaved(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "site")
	ts := startSiteWithoutEmail(t, filepath.Join(dir, "accounts.json"))
	b := ts.browser()
	k := b.signUpWithPasskey(testTo)
	b.post("/sign-out")
	if err := os.Rename(dir, dir+"-away"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	k.counter = 9
	if o := b.call("/passkey/used", b.use(k, b.start("/passkey/sign-in", ""), lie{})); !strings.Contains(o.Error, "could not save") {
		t.Errorf("error = %q", o.Error)
	}
	b.wantSignedOut()
	if counter := ts.accounts.accounts[testTo].Passkeys[0].Counter; counter != 1 {
		t.Errorf("counter = %d", counter)
	}
}

// The real command with no settings: it starts, and only what needs email says that it is missing.
func TestRunWithoutSettings(t *testing.T) {
	t.Parallel()
	data := filepath.Join(t.TempDir(), "trial", "accounts.json")
	out, ended := &lockedBuffer{}, make(chan error, 1)
	go func() { ended <- run([]string{"-data", data, "-port", "0", "-other-port", "0"}, out) }() // until the tests end
	address := regexp.MustCompile(`The test site:  (http://localhost:\d+)\n(?s:.*)Email:          not set up`)
	var found []string
	for range 500 {
		if found = address.FindStringSubmatch(out.String()); found != nil {
			break
		}
		select {
		case err := <-ended:
			t.Fatalf("the site stopped: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if found == nil {
		t.Fatalf("output = %q", out)
	}
	b := (&testSite{t: t, app: found[1]}).browser()
	b.signUpWithPasskey(testTo)
	b.want("/reset", "Email is not set up")(b.get("/reset"))
	b.want("/reset", "Email is not set up")(b.post("/reset", "email", testTo))
	if raw, err := os.ReadFile(data); err != nil || !strings.Contains(string(raw), testTo) {
		t.Errorf("accounts = %s, %v", raw, err)
	}
	if err := run([]string{"send-test", "-to", testTo}, io.Discard); err == nil || !strings.Contains(err.Error(), "-settings is required") {
		t.Errorf("send-test: %v", err)
	}
}
