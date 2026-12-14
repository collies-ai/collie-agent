package discovery

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// AccountKeyLen is how many hex characters of the HMAC an account key keeps.
const AccountKeyLen = 32

// Account is the account an agent CLI is signed in to on this machine, as far as poimo-agent needs it: an opaque
// identity that only ever leaves the machine hashed (Key), and the plan hints Claude keeps next to it. The identity is
// unexported and Account prints without it, so it cannot end up in a log or a request by mistake.
type Account struct {
	Agent string
	// ExtraUsageEnabled is Claude's hasExtraUsageEnabled (nil when not said): false means the account can never go
	// on credit.
	ExtraUsageEnabled *bool
	// BillingType is Claude's billingType (e.g. stripe_subscription), "" when not said.
	BillingType string

	identity string
}

// Key is the account key collie groups machines by: the first AccountKeyLen hex characters of
// hex(HMAC-SHA256(salt, identity)), with the salt collie sent (its bytes as sent, a 64-hex string) as the key.
func (a Account) Key(salt string) string {
	m := hmac.New(sha256.New, []byte(salt))
	m.Write([]byte(a.identity))
	return hex.EncodeToString(m.Sum(nil))[:AccountKeyLen]
}

// Fingerprint tells this account from another one on this machine without the salt: the first AccountKeyLen hex
// characters of sha256 of the identity. It is kept locally (agent-usage.json) and never sent.
func (a Account) Fingerprint() string {
	sum := sha256.Sum256([]byte("poimo-agent-local:" + a.identity))
	return hex.EncodeToString(sum[:])[:AccountKeyLen]
}

// String never shows the identity.
func (a Account) String() string { return a.Agent + " account" }

// GoString never shows the identity either (%#v).
func (a Account) GoString() string { return "discovery.Account{Agent: " + a.Agent + "}" }

// ReadAccounts reads the account each agent in agents is signed in to (claude, codex; others have none). An agent
// with an API-key login, no login, or a missing or unreadable file has no entry: collie then keeps its state per
// machine. Call it on every heartbeat: a person can switch accounts at any time.
func ReadAccounts(agents []string) []Account {
	var out []Account
	for _, name := range agents {
		var a *Account
		switch name {
		case "claude":
			a = claudeAccount(filepath.Join(ClaudeJSONDir(), ".claude.json"))
		case "codex":
			a = codexAccount(filepath.Join(CodexHome(), "auth.json"))
		}
		if a != nil {
			out = append(out, *a)
		}
	}
	return out
}

// ClaudeJSONDir is where Claude Code keeps .claude.json: $CLAUDE_CONFIG_DIR when set, otherwise the home directory.
func ClaudeJSONDir() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return home
}

// CodexHome is $CODEX_HOME, or ~/.codex.
func CodexHome() string {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

// claudeAccount reads oauthAccount from .claude.json (it holds no tokens). Only the fields named here are decoded: the
// email and the rest are never read into memory as values poimo-agent keeps.
func claudeAccount(path string) *Account {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f struct {
		OAuthAccount *struct {
			AccountUUID          string `json:"accountUuid"`
			OrganizationUUID     string `json:"organizationUuid"`
			HasExtraUsageEnabled *bool  `json:"hasExtraUsageEnabled"`
			BillingType          string `json:"billingType"`
		} `json:"oauthAccount"`
	}
	if json.Unmarshal(b, &f) != nil || f.OAuthAccount == nil {
		return nil
	}
	o := f.OAuthAccount
	acct, org := strings.TrimSpace(o.AccountUUID), strings.TrimSpace(o.OrganizationUUID)
	if acct == "" {
		return nil
	}
	return &Account{Agent: "claude", ExtraUsageEnabled: o.HasExtraUsageEnabled, BillingType: strings.TrimSpace(o.BillingType),
		identity: "claude:" + acct + ":" + org}
}

// codexAccount reads auth_mode and tokens.account_id from auth.json. That file holds credentials: the struct names
// only those two fields, so no token is ever decoded.
func codexAccount(path string) *Account {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f struct {
		AuthMode string `json:"auth_mode"`
		Tokens   *struct {
			AccountID string `json:"account_id"`
		} `json:"tokens"`
	}
	if json.Unmarshal(b, &f) != nil || f.Tokens == nil {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(f.AuthMode), "apikey") {
		return nil
	}
	id := strings.TrimSpace(f.Tokens.AccountID)
	if id == "" {
		return nil
	}
	return &Account{Agent: "codex", identity: "codex:" + id}
}
