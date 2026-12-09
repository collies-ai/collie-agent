package discovery

import (
	"context"
	"os"
	"path/filepath"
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
