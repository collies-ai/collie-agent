package discovery

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeAgent(t *testing.T, name, script string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
}

func TestCheckLogin(t *testing.T) {
	cases := []struct {
		agent, script, status string
	}{
		{"claude", `[ "$1 $2" = "auth status" ] || exit 9; echo '{"loggedIn":true,"authMethod":"claude.ai"}'`, LoginOK},
		{"claude", `echo '{"loggedIn":false,"authMethod":"none"}'; exit 1`, LoginFailed},
		{"claude", `echo 'Not logged in. Run claude auth login to authenticate.'; exit 1`, LoginFailed},
		{"claude", `echo 'surprise'`, LoginUnknown},
		{"codex", `[ "$1 $2" = "login status" ] || exit 9; echo 'Logged in using ChatGPT' >&2`, LoginOK},
		{"codex", `echo 'Not logged in' >&2; exit 1`, LoginFailed},
	}
	for _, c := range cases {
		fakeAgent(t, c.agent, c.script)
		got := CheckLogin(context.Background(), c.agent)
		if got.Status != c.status {
			t.Errorf("%s with %q: %+v, want %s", c.agent, c.script, got, c.status)
		}
	}
	fakeAgent(t, "codex", `echo 'API key configured - sk-ab***yz' >&2`)
	if got := CheckLogin(context.Background(), "codex"); got.Message != "" {
		t.Errorf("an ok check kept its output: %q", got.Message)
	}
	t.Setenv("PATH", t.TempDir())
	if got := CheckLogin(context.Background(), "codex"); got.Status != LoginUnknown {
		t.Errorf("a missing codex: %+v, want unknown", got)
	}
}

// D688: only a clear isAuthenticated true is signed in. whoami exits 0 signed out too.
func TestGrokLogin(t *testing.T) {
	const version = `if [ "$1" = --version ]; then echo "grok 2.0.21 (87734434fd21)"; exit 0; fi
[ "$*" = "whoami --format json" ] || exit 9
[ "$GROK_HOME" != "$HOME/.grok" ] && [ "$GROK_AUTH_PATH" = "$HOME/.grok/auth.json" ] || exit 8
`
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GROK_HOME", "")
	t.Setenv("GROK_AUTH_PATH", "")
	for script, status := range map[string]string{
		`echo '{"status":"authenticated","isAuthenticated":true,"userInfo":{"email":"a@example.com"}}'`: LoginOK,
		`echo '{"status":"unauthenticated","isAuthenticated":false,"message":"Not logged in"}'`:         LoginFailed,
		`echo '{"status":"authenticated"}'`:       LoginFailed,
		`echo '{"isAuthenticated":"true"}'`:       LoginFailed,
		`echo 'Logged in as a@example.com'`:       LoginFailed,
		`true`:                                    LoginFailed,
		`echo '{"isAuthenticated":true}'; exit 1`: LoginFailed,
	} {
		fakeAgent(t, "grok", version+script)
		got := CheckLogin(context.Background(), "grok")
		if got.Status != status {
			t.Errorf("%s: %+v, want %s", script, got, status)
		}
		if strings.Contains(got.Message, "example.com") {
			t.Errorf("%s: the message has the person's email: %q", script, got.Message)
		}
	}
	fakeAgent(t, "grok", `echo "grokker 1.0"`)
	if got := CheckLogin(context.Background(), "grok"); got.Status != LoginUnknown {
		t.Errorf("another program called grok: %+v", got)
	}
}

func TestFindAgentsKnowsGrokByItsVersion(t *testing.T) {
	for version, found := range map[string]bool{
		"grok 2.0.21 (87734434fd21, public 1.0.112) [unified]": true,
		"grokker 1.0":           false,
		"Grok pattern tool 3.1": false,
		"":                      false,
	} {
		fakeAgent(t, "grok", `echo "`+version+`"`)
		got := FindAgents(context.Background())
		if (len(got) == 1) != found {
			t.Errorf("%q: %+v", version, got)
		}
	}
	before := AgentFiles()
	fakeAgent(t, "grok", `echo "grok 3.0"`)
	if AgentFiles() == before {
		t.Error("another build of grok does not show")
	}
}
