package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/secrets"
)

func TestQANamedAccounts(t *testing.T) {
	h := newHarness(t, "linux")
	p, _ := config.Resolve("")
	run := func(code int, stdin, want string, args ...string) string {
		t.Helper()
		h.app.Stdin = strings.NewReader(stdin)
		got := h.run(append([]string{"qa"}, args...)...)
		all := h.out.String() + h.err.String()
		if got != code || !strings.Contains(all, want) {
			t.Errorf("qa %v = %d, without %q: %s", args, got, want, all)
		}
		if strings.Contains(all, "pw-") {
			t.Errorf("qa %v prints a password: %s", args, all)
		}
		return all
	}
	run(exitOK, "", "Nothing is chosen yet", "store")
	run(exitError, "", "no saved password for the account owner", "remove", "--project", "shop", "--account", "owner")
	run(exitUsage, "", "usage", "store", "file", "keychain")
	run(exitError, "", "is not a place", "store", "vault")
	run(exitOK, "", "private file, which works. Saved: 0", "store", "file")

	owner := []string{"--project", "shop", "--account", "owner"}
	set := func(url string) []string {
		return append([]string{"set", "--url", url, "--user", qaUser}, owner...)
	}
	run(exitUsage, "", "leave --codebase out", append(set("https://staging.example.com"), "--codebase", "web")...)
	run(exitUsage, "", "the account's name", "set", "--project", "shop", "--account", "a b")
	run(exitError, "", "needs a password", set("https://staging.example.com")...)
	run(exitError, "pw-1\n", "http or https", set("staging.example.com")...)
	run(exitOK, "pw-1\n", "Saved the password of the account owner of shop for staging.example.com (site example.com)", set("https://staging.example.com")...)
	// Production is another password, on the same site; the same host is the same one.
	run(exitOK, "pw-2\n", "Saved the password", set("https://www.example.com")...)
	run(exitOK, "pw-3\n", "Replaced the password", set("https://staging.example.com/login")...)
	list := run(exitOK, "", "Passwords of named accounts: private file, works", "list")
	for _, want := range []string{"shop, account owner: staging.example.com as " + qaUser + ", can be read", "shop, account owner: www.example.com as " + qaUser} {
		if !strings.Contains(list, want) {
			t.Errorf("qa list has no %q: %s", want, list)
		}
	}
	run(exitError, "", "2 passwords are saved", "store", secrets.Open(p).Native())

	// This machine's own accounts are as they were, in a file with nothing new.
	run(exitOK, qaPass+"\n", "Saved the test account", "set", "--project", "shop", "--url", "https://shop.example.com", "--user", qaUser)
	if b, _ := os.ReadFile(p.QAPath()); strings.Contains(string(b), "owner") || !strings.Contains(string(b), qaPass) {
		t.Error("qa.json has something else")
	}

	var status struct {
		Accounts []map[string]any `json:"qa_accounts"`
		Store    map[string]any   `json:"qa_store"`
	}
	read := func() {
		t.Helper()
		status.Accounts, status.Store = nil, nil
		if code := h.run("status", "--json"); code != exitOK || json.Unmarshal(h.out.Bytes(), &status) != nil || strings.Contains(h.out.String(), "pw-") || strings.Contains(h.out.String(), qaUser) {
			t.Fatalf("status --json = %d: %s%s", code, h.out, h.err)
		}
	}
	read()
	if a := status.Accounts; len(a) != 3 || a[0]["account"] != nil || a[0]["readable"] != true || a[1]["account"] != "owner" || a[1]["site"] != "example.com" || fmt.Sprint(a[1]["hosts"]) != "[staging.example.com]" || a[1]["readable"] != true || a[1]["codebase"] != nil {
		t.Errorf("the accounts are %v", a)
	}
	if s := status.Store; s["backend"] != "file" || s["state"] != "ok" || s["message"] != nil {
		t.Errorf("the store is %v", s)
	}
	if h.run("status"); !strings.Contains(h.out.String(), "QA store:    private file, works") || !strings.Contains(h.out.String(), "shop account owner on example.com") {
		t.Errorf("status: %s", h.out)
	}

	// A store that cannot be read says so, and nothing is saved.
	whole, _ := os.ReadFile(p.SecretsPath())
	_ = os.WriteFile(p.SecretsPath(), []byte("{"), 0o600)
	run(exitOK, "", "cannot be read now", "list")
	run(exitError, "pw-4\n", "is damaged", set("https://staging.example.com")...)
	run(exitError, "", "is damaged", "store")
	read()
	if a, s := status.Accounts, status.Store; s["state"] != "unavailable" || a[1]["readable"] != false || a[1]["reason"] != "unavailable" || a[0]["readable"] != true {
		t.Errorf("a damaged store: %v, %v", s, a)
	}
	_ = os.WriteFile(p.SecretsPath(), whole, 0o600)

	run(exitError, "", "for staging.example.com, www.example.com: say which one with --url", append([]string{"remove"}, owner...)...)
	run(exitError, "", "no saved password for the account owner of shop on example.net", append([]string{"remove", "--url", "https://example.net"}, owner...)...)
	run(exitOK, "", "for staging.example.com", append([]string{"remove", "--url", "https://staging.example.com"}, owner...)...)
	// Again, or for a host with none: the other host's password stays.
	run(exitError, "", "no saved password for the account owner of shop on staging.example.com", append([]string{"remove", "--url", "https://staging.example.com"}, owner...)...)
	run(exitOK, "", "www.example.com as "+qaUser+", can be read", "list")
	run(exitUsage, "", "only with --account", "remove", "--project", "shop", "--url", "https://x.example.com")

	// An empty --account or --url, as an unset variable leaves it, is never taken for a flag that is not there.
	before, _ := os.ReadFile(p.QAPath())
	run(exitUsage, "pw-6\n", "--account is empty", "set", "--project", "shop", "--account", "", "--url", "https://shop.example.com", "--user", qaUser)
	run(exitUsage, "", "--account is empty", "remove", "--project", "shop", "--account", "")
	run(exitUsage, "", "--account is empty", "remove", "--project", "shop", "--account=")
	run(exitUsage, "pw-6\n", "--url is empty", append([]string{"set", "--url", ""}, owner...)...)
	run(exitUsage, "", "--url is empty", append([]string{"remove", "--url", ""}, owner...)...)
	if after, _ := os.ReadFile(p.QAPath()); len(before) == 0 || string(after) != string(before) {
		t.Error("an empty flag changed qa.json")
	}

	// On a terminal, with one saved: only the password is asked for.
	h.app.IsTerminal = func() bool { return true }
	h.app.HideInput = func() (func(), error) { return func() {}, nil }
	if said := run(exitOK, "pw-5\n", "Replaced the password of the account owner of shop for www.example.com", append([]string{"set"}, owner...)...); strings.Contains(said, "App address") || !strings.Contains(said, "Password (not shown)") {
		t.Errorf("it asked %s", said)
	}
	run(exitOK, "", "Forgot the password", append([]string{"remove"}, owner...)...)
	run(exitOK, "", "Saved: 0", "store", "file")
}

func TestQAPasskeys(t *testing.T) {
	h := newHarness(t, "linux")
	p, _ := config.Resolve("")
	run := func(code int, want string, args ...string) string {
		t.Helper()
		got := h.run(args...)
		all := h.out.String() + h.err.String()
		if got != code || !strings.Contains(all, want) || strings.Contains(all, "the-key") {
			t.Errorf("%v = %d, without %q: %s", args, got, want, all)
		}
		return all
	}
	type passkey struct {
		Account, Origin string
		RPID            string     `json:"rp_id"`
		LastUsedAt      *time.Time `json:"last_used_at"`
		Readable        bool
		Reason          *string
	}
	passkeys := func() []passkey {
		t.Helper()
		var status struct {
			Passkeys []passkey `json:"qa_passkeys"`
		}
		if run(exitOK, `"qa_passkeys"`, "status", "--json"); json.Unmarshal(h.out.Bytes(), &status) != nil || status.Passkeys == nil || strings.Contains(h.out.String(), qaUser) {
			t.Fatalf("status --json: %s", h.out)
		}
		return status.Passkeys
	}
	owner := []string{"qa", "remove", "--project", "shop", "--account", "owner"}
	all := func(more ...string) []string { return append(append([]string(nil), owner...), more...) }
	if got := passkeys(); len(got) != 0 {
		t.Errorf("with none: %v", got)
	}
	run(exitError, "no saved passkey for the account owner of shop", all("--passkeys")...)
	run(exitOK, "", "qa", "store", "file")
	store := secrets.Open(p)
	for _, origin := range []string{"http://localhost:3000", "http://localhost:4000", "https://example.com"} {
		if _, err := store.AddPasskey(context.Background(), secrets.PasskeyRecord{Key: secrets.NewSecret("the-key"), Passkey: secrets.Passkey{Project: "shop", AccountID: 1, Account: "owner", Email: qaUser,
			RPID: "localhost", Origin: origin, CredentialID: "x", CreatedAt: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
	run(exitOK, "shop, account owner: passkey made at http://localhost:4000 on ", "qa", "list")
	run(exitOK, "never used, can be read", "qa", "list")
	run(exitOK, "Their passkeys are there too. Saved: 3.", "qa", "store")
	run(exitOK, "QA passkeys: shop account owner at http://localhost:3000, shop account owner at http://localhost:4000", "status")
	if got := passkeys(); len(got) != 3 || got[0].Origin != "http://localhost:3000" || got[0].RPID != "localhost" || !got[0].Readable || got[0].LastUsedAt != nil || got[0].Reason != nil {
		t.Errorf("status --json: %+v", got)
	}
	whole, _ := os.ReadFile(p.SecretsPath())
	_ = os.WriteFile(p.SecretsPath(), []byte("{"), 0o600)
	run(exitOK, "cannot be read now", "qa", "list")
	if got := passkeys(); got[0].Readable || got[0].Reason == nil || *got[0].Reason != "unavailable" {
		t.Errorf("a damaged store: %+v", got)
	}
	_ = os.WriteFile(p.SecretsPath(), whole, 0o600)

	// Without the flag it is the password that is forgotten, and only that.
	run(exitError, "removed with --passkeys", owner...)
	run(exitUsage, "only with --account", "qa", "remove", "--project", "shop", "--passkeys")
	run(exitUsage, "the app's address", all("--passkeys", "--url", "localhost:4000")...)
	run(exitError, "no saved passkey for the account owner of shop made at http://localhost:5000", all("--passkeys", "--url", "http://localhost:5000")...)
	run(exitOK, "Forgot 1 passkey of the account owner of shop made at http://localhost:4000", all("--passkeys", "--url", "http://localhost:4000/login")...)
	run(exitOK, "Forgot 2 passkeys", all("--passkeys")...)
	if got := passkeys(); len(got) != 0 {
		t.Errorf("after all were forgotten: %v", got)
	}
}
