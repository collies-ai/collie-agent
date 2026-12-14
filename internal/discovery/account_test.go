package discovery

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testSalt = "5f2c0e7a9b1d4c3e8f6a2b0d1c9e7f5a3b2c1d0e9f8a7b6c5d4e3f2a1b0c9d8e"

func writeAccountFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func hmacKey(input string) string {
	m := hmac.New(sha256.New, []byte(testSalt))
	m.Write([]byte(input))
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// Claude's account comes from .claude.json in $CLAUDE_CONFIG_DIR (not ~) and Codex's from $CODEX_HOME/auth.json; the
// key is the HMAC of the contract's input, and the Account never prints the identity.
func TestReadAccountsHashesTheContractInput(t *testing.T) {
	home, cfg, codex := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("CODEX_HOME", codex)
	writeAccountFile(t, filepath.Join(home, ".claude.json"), `{"oauthAccount":{"accountUuid":"wrong-one","organizationUuid":"x"}}`)
	writeAccountFile(t, filepath.Join(cfg, ".claude.json"), `{"projects":{},"oauthAccount":{"accountUuid":"acc-1","organizationUuid":"org-1","emailAddress":"p@example.com","hasExtraUsageEnabled":false,"billingType":"stripe_subscription"}}`)
	writeAccountFile(t, filepath.Join(codex, "auth.json"), `{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"id_token":"idt","access_token":"act","refresh_token":"rft","account_id":"cx-1"}}`)

	got := ReadAccounts([]string{"claude", "codex", "gemini"})
	if len(got) != 2 || got[0].Agent != "claude" || got[1].Agent != "codex" {
		t.Fatalf("accounts = %v", got)
	}
	if k := got[0].Key(testSalt); k != hmacKey("claude:acc-1:org-1") {
		t.Errorf("claude key = %s", k)
	}
	if k := got[1].Key(testSalt); k != hmacKey("codex:cx-1") || len(k) != AccountKeyLen {
		t.Errorf("codex key = %s", k)
	}
	if e := got[0].ExtraUsageEnabled; e == nil || *e || got[0].BillingType != "stripe_subscription" {
		t.Errorf("claude hints = %v %q", e, got[0].BillingType)
	}
	if got[1].ExtraUsageEnabled != nil || got[1].BillingType != "" {
		t.Errorf("codex hints = %+v", got[1])
	}
	printed := fmt.Sprintf("%v %+v %#v %s", got, got, got, got)
	for _, secret := range []string{"acc-1", "org-1", "cx-1", "example.com", "act", "rft", "idt"} {
		if strings.Contains(printed, secret) {
			t.Errorf("printing accounts shows %q: %s", secret, printed)
		}
	}

	// Without CLAUDE_CONFIG_DIR, ~/.claude.json.
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if got := ReadAccounts([]string{"claude"}); len(got) != 1 || got[0].Key(testSalt) != hmacKey("claude:wrong-one:x") {
		t.Errorf("home .claude.json: %v", got)
	}
}

// API-key logins, missing logins and missing or broken files have no account.
func TestReadAccountsSkipsAPIKeysAndMissingFiles(t *testing.T) {
	cfg, codex := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("CODEX_HOME", codex)
	if got := ReadAccounts([]string{"claude", "codex"}); len(got) != 0 {
		t.Errorf("missing files: %v", got)
	}
	for _, c := range []struct{ claude, codex string }{
		{`{"projects":{}}`, `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-x","tokens":{"account_id":"cx-1"}}`},
		{`{"oauthAccount":{"accountUuid":""}}`, `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-x"}`},
		{`{"oauthAccount":null}`, `{"auth_mode":"chatgpt","tokens":{"access_token":"a"}}`},
		{`not json`, `not json`},
	} {
		writeAccountFile(t, filepath.Join(cfg, ".claude.json"), c.claude)
		writeAccountFile(t, filepath.Join(codex, "auth.json"), c.codex)
		if got := ReadAccounts([]string{"claude", "codex"}); len(got) != 0 {
			t.Errorf("%s / %s: %v, want none", c.claude, c.codex, got)
		}
	}
}
