package main

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func quiet() *log.Logger { return log.New(io.Discard, "", 0) }

type testSite struct {
	*site
	t         *testing.T
	smtp      *smtpServer
	app       string // address
	other     string
	data      string
	logged    *lockedBuffer
	clockSkew time.Duration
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

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func startSite(t *testing.T, data string) *testSite {
	t.Helper()
	accounts, err := openStore(data)
	if err != nil {
		t.Fatal(err)
	}
	ts := &testSite{t: t, smtp: startSMTP(t), data: data, logged: &lockedBuffer{}}
	app, other := httptest.NewUnstartedServer(nil), httptest.NewUnstartedServer(nil)
	appHost, otherHost := localHost(app.Listener), localHost(other.Listener)
	ts.site = newSite(accounts, ts.smtp.mailer(), appHost, otherHost, log.New(ts.logged, "", 0))
	ts.site.now = func() time.Time { return time.Now().Add(ts.clockSkew) }
	app.Config.Handler, other.Config.Handler = ts.appHandler(), ts.otherHandler()
	app.Start()
	other.Start()
	t.Cleanup(app.Close)
	t.Cleanup(other.Close)
	ts.app, ts.other = "http://"+appHost, "http://"+otherHost
	return ts
}

// browser keeps cookies and returns where it ended and what the page says.
type browser struct {
	t      *testing.T
	client *http.Client
	base   string
}

func (ts *testSite) browser() *browser {
	jar, err := cookiejar.New(nil)
	if err != nil {
		ts.t.Fatal(err)
	}
	return &browser{t: ts.t, client: &http.Client{Jar: jar}, base: ts.app}
}

func (b *browser) read(response *http.Response, err error) (path, page string) {
	b.t.Helper()
	if err != nil {
		b.t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	return response.Request.URL.Path, string(raw)
}

func (b *browser) get(path string) (string, string) {
	b.t.Helper()
	return b.read(b.client.Get(b.base + path))
}

func (b *browser) post(path string, fields ...string) (string, string) {
	b.t.Helper()
	form := url.Values{}
	for i := 0; i < len(fields); i += 2 {
		form.Set(fields[i], fields[i+1])
	}
	return b.read(b.client.PostForm(b.base+path, form))
}

// pageToken is what the account page puts in its forms.
func (b *browser) pageToken() string {
	b.t.Helper()
	_, page := b.get("/account")
	found := regexp.MustCompile(`name="page" value="(\w+)"`).FindStringSubmatch(page)
	if found == nil {
		b.t.Fatalf("no account page:\n%s", page)
	}
	return found[1]
}

func (b *browser) want(wantPath, wantText string) func(path, page string) {
	return func(path, page string) {
		b.t.Helper()
		if path != wantPath || !strings.Contains(page, wantText) {
			b.t.Fatalf("at %s, want %s with %q in:\n%s", path, wantPath, wantText, page)
		}
	}
}

func (ts *testSite) lastCode() string {
	ts.t.Helper()
	_, messages := ts.smtp.seen()
	if len(messages) == 0 {
		ts.t.Fatal("no email")
	}
	return regexp.MustCompile(`code is (\d{6})\.`).FindStringSubmatch(messages[len(messages)-1])[1]
}

const (
	firstPassword  = "abcdEFGH/1234567"
	secondPassword = "7654321/HGFEdcba"
)

func TestLostPassword(t *testing.T) {
	t.Parallel()
	data := filepath.Join(t.TempDir(), "site", "accounts.json")
	ts := startSite(t, data)
	b := ts.browser()
	b.want("/sign-up", "exactly one slash")(b.get("/sign-up?rule=one-slash"))
	b.want("/account", "Signed in as <strong>"+testTo)(b.post("/sign-up", "rule", "one-slash", "email", testTo, "password", firstPassword))
	b.want("/sign-up", "already an account")(b.post("/sign-up", "email", testTo, "password", firstPassword))
	b.want("/sign-in", "")(b.post("/sign-out"))
	b.want("/sign-in", "Sign in")(b.get("/account"))
	b.want("/sign-in", "Wrong email or password")(b.post("/sign-in", "email", testTo, "password", secondPassword))

	// A restart keeps the account.
	ts = startSite(t, data)
	b = ts.browser()
	b.want("/account", testTo)(b.post("/sign-in", "email", testTo, "password", firstPassword))

	// The password stops working and the session stays.
	b.want("/account", "no longer works")(b.post("/account/stop-password", "page", b.pageToken()))
	b.want("/sign-in", "")(b.post("/sign-out"))
	b.want("/sign-in", "Wrong email or password")(b.post("/sign-in", "email", testTo, "password", firstPassword))

	b.want("/reset/code", "Type the code")(b.post("/reset", "email", testTo))
	b.want("/reset", "Wait half a minute")(b.post("/reset", "email", testTo))
	code := ts.lastCode()
	b.want("/reset", "Reset password")(b.get("/reset/password")) // not before the code

	stranger := ts.browser()
	stranger.want("/reset/code", codeGone)(stranger.post("/reset/code", "code", code)) // not from another browser

	b.want("/reset/password", "exactly one slash")(b.post("/reset/code", "code", code))
	b.want("/reset/code", codeGone)(b.post("/reset/code", "code", code)) // not twice
	b.want("/reset/password", "exactly 16 characters")(b.post("/reset/password", "password", "short"))
	b.want("/sign-in", "The password was changed")(b.post("/reset/password", "password", secondPassword))
	b.want("/reset/password", codeGone)(b.post("/reset/password", "password", firstPassword)) // nor a second password

	b.want("/sign-in", "Wrong email or password")(b.post("/sign-in", "email", testTo, "password", firstPassword))
	b.want("/account", testTo)(b.post("/sign-in", "email", testTo, "password", secondPassword))

	kept, err := os.ReadFile(data)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(data)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("accounts file is %v", info.Mode())
	}
	for _, secret := range []string{firstPassword, secondPassword, code, testToken, testTo, testFrom} {
		if strings.Contains(ts.logged.String(), secret) {
			t.Errorf("%q is in the log:\n%s", secret, ts.logged)
		}
		if secret != testTo && strings.Contains(string(kept), secret) {
			t.Errorf("%q is in the accounts file", secret)
		}
	}
	if !strings.Contains(ts.logged.String(), "reset email accepted: 250") {
		t.Errorf("log = %q", ts.logged)
	}
}

func TestResetCodeLimits(t *testing.T) {
	t.Parallel()
	ts := startSite(t, filepath.Join(t.TempDir(), "accounts.json"))
	b := ts.browser()
	b.post("/sign-up", "email", testTo, "password", "ordinary password")
	b.post("/sign-up", "email", "unlisted@poimo.example", "password", "ordinary password")

	b.want("/reset", "no account")(b.post("/reset", "email", "nobody@poimo.example"))
	b.want("/reset", "may not send email")(b.post("/reset", "email", "unlisted@poimo.example"))
	if commands, _ := ts.smtp.seen(); len(commands) > 0 {
		t.Fatalf("the server was told %q", commands)
	}

	ask := func() string {
		t.Helper()
		ts.clockSkew += time.Minute
		b.want("/reset/code", "")(b.post("/reset", "email", testTo))
		return ts.lastCode()
	}
	wrong := func(code string) string { return string('0'+(code[0]-'0'+1)%10) + code[1:] }

	code := ask()
	for range codeGuesses - 1 {
		b.want("/reset/code", "Wrong code.")(b.post("/reset/code", "code", wrong(code)))
	}
	b.want("/reset/code", "too many times")(b.post("/reset/code", "code", wrong(code)))
	b.want("/reset/code", codeGone)(b.post("/reset/code", "code", code))

	code = ask()
	ts.clockSkew += codeLife + time.Second
	b.want("/reset/code", codeGone)(b.post("/reset/code", "code", code))

	// A new code replaces the one another browser got.
	old := b
	oldCode := ask()
	b = ts.browser()
	ask()
	old.want("/reset/code", codeGone)(old.post("/reset/code", "code", oldCode))

	ts.smtp.mu.Lock()
	ts.smtp.replies["RCPT"] = "550 5.7.1 denied"
	ts.smtp.mu.Unlock()
	ts.clockSkew += time.Minute
	b.want("/reset", "Do not ask again")(b.post("/reset", "email", testTo))
	if !strings.Contains(ts.logged.String(), "reset email not sent: the SMTP server refused the recipient: 550") {
		t.Errorf("log = %q", ts.logged)
	}
}

func TestBadCases(t *testing.T) {
	ts := startSite(t, filepath.Join(t.TempDir(), "accounts.json"))
	b := ts.browser()
	response, err := b.client.Get(ts.app + "/bad/redirect")
	if _, page := b.read(response, err); response.Request.URL.String() != ts.other+"/sign-in" || !strings.Contains(page, "other site") {
		t.Errorf("ended at %s", response.Request.URL)
	}
	b.want("/bad/focus", `src="`+ts.other+`/frame"`)(b.get("/bad/focus"))
	b.want("/bad/print", "&lt;b&gt;pass")(b.post("/bad/print", "password", "<b>pass"))

	response, err = b.client.PostForm(ts.other+"/sign-in", url.Values{"password": {firstPassword}})
	_, page := b.read(response, err)
	if !strings.Contains(page, "a password of 16 characters") || strings.Contains(page, firstPassword) {
		t.Errorf("page = %s", page)
	}
}

func TestGuard(t *testing.T) {
	ts := startSite(t, filepath.Join(t.TempDir(), "accounts.json"))
	for name, c := range map[string]struct {
		host, origin string
		want         int
	}{
		"own form":        {ts.appHost, ts.app, http.StatusSeeOther},
		"other site form": {ts.appHost, ts.other, http.StatusForbidden},
		"unknown origin":  {ts.appHost, "null", http.StatusForbidden},
		"another name":    {"rebound.example", "http://rebound.example", http.StatusMisdirectedRequest},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/sign-out", nil)
			r.Host = c.host
			r.Header.Set("Origin", c.origin)
			w := httptest.NewRecorder()
			ts.appHandler().ServeHTTP(w, r)
			if w.Code != c.want {
				t.Errorf("status = %d, want %d", w.Code, c.want)
			}
		})
	}
}

func TestRules(t *testing.T) {
	for _, c := range []struct {
		rule, password string
		ok             bool
	}{
		{"ordinary", "1234567", false},
		{"ordinary", "12345678", true},
		{"one-slash", "abcdEFGH/1234567", true},
		{"one-slash", "abcdEFGH/123456", false},
		{"one-slash", "abcdEFGH/12345678", false},
		{"one-slash", "abcdEFGH91234567", false},
		{"one-slash", "abcd/FGH/1234567", false},
		{"one-slash", "abcdEF-H/1234567", false},
		{"one-slash", "abcdEFñH/1234567", false},
		{"mixed", "abcdefGHI1!x", true},
		{"mixed", "abcdefghi1!x", false},
		{"mixed", "abcdefGHIj!x", false},
		{"mixed", "abcdefGHI1xx", false},
		{"mixed", "abcdefGHI1!/", false},
		{"mixed", "abcdefGHI1!", false},
	} {
		problem := ruleByID(c.rule).check(c.password)
		if (problem == "") != c.ok || strings.Contains(problem, c.password) {
			t.Errorf("%s, %q: %q", c.rule, c.password, problem)
		}
	}
}
