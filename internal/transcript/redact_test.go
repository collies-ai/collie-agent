package transcript

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Tokens shaped like collie's (cms_/cm_ + 43 url-safe characters).
const (
	sessionToken  = "cms_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	reissuedToken = "cms_BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	machineToken  = "cm_CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
	// A secret of no known shape: only redacted because the shipper is told it.
	opaqueToken = "opaque-secret-value-123"
)

func jsonlLine(t *testing.T, typ string, content any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"type": typ, "timestamp": "2026-12-01T17:00:00Z", "message": map[string]any{"role": typ, "content": content}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func TestShippedTranscriptHasNoTokensAndCapsToolOutput(t *testing.T) {
	fc := &fakeCollie{}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "uuid.jsonl")
	printed := fmt.Sprintf("COLLIE_SESSION_TOKEN=%s\nreissued: %s\nmachine: %s\nopaque: %s\n", sessionToken, reissuedToken, machineToken, opaqueToken)
	big := strings.Repeat("y", 10240)
	lines := jsonlLine(t, "assistant", []any{map[string]any{"type": "tool_use", "id": "t1", "name": "Bash",
		"input": map[string]any{"command": "env | grep " + sessionToken + " " + opaqueToken}}}) +
		jsonlLine(t, "user", []any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": printed}}) +
		jsonlLine(t, "user", []any{map[string]any{"type": "tool_result", "tool_use_id": "t2", "content": big}}) +
		jsonlLine(t, "assistant", []any{map[string]any{"type": "text", "text": "the machine token is " + machineToken}})
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	// The session's first token is not known after a resume: only the reissued one and the machine token are given.
	// The first one is still redacted by its shape.
	s := newShipper(t, srv, t.TempDir(), path, reissuedToken, machineToken, opaqueToken)
	s.Start(Resumed)
	s.Close(Suspended, 2*time.Second) // the outbox stays: check it too

	payload := strings.Join(fc.bodies, "\n")
	for _, secret := range []string{sessionToken, reissuedToken, machineToken, opaqueToken} {
		if strings.Contains(payload, secret) {
			t.Errorf("%s was shipped", secret)
		}
	}
	files, _ := os.ReadDir(s.Dir)
	if len(files) == 0 {
		t.Fatal("no outbox")
	}
	for _, f := range files {
		b, _ := os.ReadFile(filepath.Join(s.Dir, f.Name()))
		for _, secret := range []string{sessionToken, reissuedToken, machineToken, opaqueToken} {
			if strings.Contains(string(b), secret) {
				t.Errorf("%s was saved in %s", secret, f.Name())
			}
		}
	}
	var results []map[string]any
	for _, e := range fc.events() {
		if e["type"] == ToolResult {
			results = append(results, e)
		}
	}
	if len(results) != 2 {
		t.Fatalf("got %d tool results", len(results))
	}
	if out := results[0]["output"].(string); !strings.Contains(out, "COLLIE_SESSION_TOKEN=[REDACTED]") || results[0]["truncated"] != false {
		t.Errorf("first result: %v", results[0])
	}
	r := results[1]
	if out := r["output"].(string); len(out) != MaxToolOutput || r["truncated"] != true || r["bytes"] != 10240.0 {
		t.Errorf("10 KB result shipped as %d bytes, truncated %v, bytes %v", len(r["output"].(string)), r["truncated"], r["bytes"])
	}
}

func TestRedactorPatterns(t *testing.T) {
	r := NewRedactor()
	cases := map[string]string{
		"token ghp_" + strings.Repeat("a", 36):                                    "token [REDACTED]",
		"x github_pat_" + strings.Repeat("b", 30) + " y":                          "x [REDACTED] y",
		"id AKIAABCDEFGHIJKLMNOP end":                                             "id [REDACTED] end",
		"aws_secret_access_key = " + strings.Repeat("Z", 40):                      "aws_secret_access_key = [REDACTED]",
		"Authorization: Bearer abc.def-ghi_123":                                   "Authorization: Bearer [REDACTED]",
		"key sk-ant-" + strings.Repeat("k", 30):                                   "key [REDACTED]",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY----- ok": "[REDACTED] ok",
		"-----BEGIN OPENSSH PRIVATE KEY-----\ncut short":                          "[REDACTED]",
		"plain text with no secrets":                                              "plain text with no secrets",
	}
	for in, want := range cases {
		if got := r.String(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

// Stripe keys, credentials in a URL and values named *_key or *_key_base (what an ops session touches in an
// environment, collie goal 357) are never shipped, and what only looks like them stays readable.
func TestRedactorOpsSecrets(t *testing.T) {
	stripe := strings.Repeat("a1B2", 6)
	mustHide := map[string]string{
		"STRIPE sk_live_" + stripe + " end":                      "STRIPE [REDACTED] end",
		"sk_test_" + stripe:                                      "[REDACTED]",
		"restricted rk_live_" + stripe:                           "restricted [REDACTED]",
		"rk_test_" + stripe + ".":                                "[REDACTED].",
		"signing whsec_" + stripe:                                "signing [REDACTED]",
		"postgres://app:s3cr3t-Pa55@db.internal:5432/app":        "postgres://[REDACTED]@db.internal:5432/app",
		"git clone https://x-access-token:abc123@github.com/o/r": "git clone https://[REDACTED]@github.com/o/r",
		`{"url":"redis://default:hunter22@cache:6379/0"}`:        `{"url":"redis://[REDACTED]@cache:6379/0"}`,
		// A password with an @ or a /, wherever it is.
		"postgres://app:s3cr3t@Pa55w0rd@db.internal:5432/app":     "postgres://[REDACTED]@db.internal:5432/app",
		"postgres://app:@s3cr3t@db.internal/app":                  "postgres://[REDACTED]@db.internal/app",
		"postgres://app:q7Zk/9fT+x/Lw==@db.internal:5432/app end": "postgres://[REDACTED]@db.internal:5432/app end",
		"postgres://app:/q7Zk9fT@db.internal/app":                 "postgres://[REDACTED]@db.internal/app",
		"postgres://app:42qZ/9fT@db.internal/app":                 "postgres://[REDACTED]@db.internal/app",
		"postgres://app:q7?Zk#9fT@db.internal/app":                "postgres://[REDACTED]@db.internal/app",
		"redis://:q7Zk/9fT@cache:6379/0":                          "redis://[REDACTED]@cache:6379/0",
		// Digits only, and more of them than a port has.
		"postgres://app:5432@db.internal/app":       "postgres://[REDACTED]@db.internal/app",
		"postgres://app:1234@5678@db.internal/app":  "postgres://[REDACTED]@db.internal/app",
		"postgres://app:12345678/9@db.internal/app": "postgres://[REDACTED]@db.internal/app",
		// Where the password ends is unclear: too much is hidden, not too little.
		"https://bot:q7Zk9fT@npm.internal/@scope/pkg": "https://[REDACTED]@scope/pkg",
		// Its last @ is in the value of a query parameter that is a credential too: both are hidden.
		"GET https://user:pa55w0rd@host/path?token=abc123@tail-of-it&page=2": "GET https://[REDACTED]&page=2",
		"GET https://user:pa55w0rd@host/path?secret=abc123@tail-of-it end":   "GET https://[REDACTED] end",
		// An apostrophe in the password or the user, also when the URL is in quotes.
		"postgres://app:abc@def'ghi@db/app":                         "postgres://[REDACTED]@db/app",
		"postgres://app:abc@def',ghi'@db/app":                       "postgres://[REDACTED]@db/app",
		"postgres://o'brien:pa55w0rd@db/app":                        "postgres://[REDACTED]@db/app",
		"psql 'postgres://app:abc@def'ghi@db/app' -c x":             "psql 'postgres://[REDACTED]@db/app' -c x",
		"connecting to 'postgres://app:abc@def',ghi'@db/app'":       "connecting to 'postgres://[REDACTED]@db/app'",
		"connecting to 'postgres://app:abc@def','ghi@db/app'":       "connecting to 'postgres://[REDACTED]@db/app'",
		"connecting to 'postgres://app:def',ghi@db/app'":            "connecting to 'postgres://[REDACTED]@db/app'",
		"['postgres://app:pa55w0rd@db/app', 'someone@example.com']": "['postgres://[REDACTED]@db/app', 'someone@example.com']",
		// Without the space, the next value could be the rest of the password: it is hidden up to its @.
		"['postgres://app:pa55w0rd@db/app','someone@example.com']": "['postgres://[REDACTED]@example.com']",
		// A URL with a password inside one without.
		"http://localhost:3000/?db=postgres://app:q7Zk/9fT@db/app": "http://localhost:3000/?db=postgres://[REDACTED]@db/app",
		"SECRET_KEY_BASE=" + strings.Repeat("f0", 32) + " rails":   "SECRET_KEY_BASE=[REDACTED] rails",
		"STRIPE_SECRET_KEY: sk_wrong_shape_but_named":              "STRIPE_SECRET_KEY: [REDACTED]",
		`export SIGNING_KEY="abcdefgh12345678"`:                    `export SIGNING_KEY="[REDACTED]"`,
		`{"stripe_key":"opaque-value-1234","id":7}`:                `{"stripe_key":"[REDACTED]","id":7}`,
		`{'secret_key_base': 'opaque-value-1234'}`:                 `{'secret_key_base': '[REDACTED]'}`,
		// Not known to be ordinary, though it ends as one that is.
		"COSMOS_PRIMARY_KEY=opaque-value-1234":  "COSMOS_PRIMARY_KEY=[REDACTED]",
		"cosmos-primary_key: opaque-value-1234": "cosmos-primary_key: [REDACTED]",
		// A value that ends with the next name.
		"api_token=signing_key: opaque-value-1234": "api_token=[REDACTED] [REDACTED]",
		// A credential under an ordinary name, by its shape or by a name of its own.
		"cache_key: sk_live_" + stripe:               "cache_key: [REDACTED]",
		"cache_key=STRIPE_KEY=opaque-value-1234 end": "cache_key=STRIPE_KEY=[REDACTED] end",
	}
	mustKeep := []string{
		// A URL without a password, an email, a mention of a key's name, test-mode prose.
		"https://github.com/collies-ai/collie-agent",
		"ssh://git@github.com/o/r and git@github.com:o/r",
		"mail someone@example.com about http://host:8080/path",
		"GET http://localhost:3000/@scope/pkg",
		"GET http://localhost:3000?to=someone@example.com",
		"GET http://[::1]:3000/@scope/pkg and http://[fe80::1]/@scope/pkg",
		"https://registry.npmjs.org/@scope/pkg",
		"['http://localhost:3000','someone@example.com']",
		"['https://example.com/a:b','http://localhost:3000/path','someone@example.com']",
		"['see http://localhost:3000','someone@example.com']",
		"['https://example.com','git:someone@example.com']",
		"['http://host:port/path', 'someone@example.com']",
		"open http://localhost:3000/path and mail someone@example.com",
		"open https://example.com/a:b and mail someone@example.com",
		"set STRIPE_SECRET_KEY in the environment",
		"the sk_live_ prefix is a live key",
		"if api_key == nil {",
		// Names ending in _key that are not a credential's.
		"belongs_to :org, foreign_key: :organization_id",
		`self.primary_key = "organization_uuid"`,
		`{"sort_key":"created_at#organization","id":7}`,
		`{\"cache_key\":\"builds/main/linux-amd64\"}`,
		`{'primary_key': 'organization_uuid'}`,
		"CACHE_KEY=builds/main/linux-amd64 make",
	}
	for in, want := range mustHide {
		got := NewRedactor().String(in)
		if got == want {
			continue
		}
		before, after, _ := strings.Cut(want, Redacted)
		if part := visiblePart(in[len(before):len(in)-len(after)], got, want); part != "" {
			t.Errorf("%q: part of a credential stayed visible (%q): got %q, want %q", in, part, got, want)
		} else {
			t.Errorf("%q: an ordinary value was hidden with the credential: got %q, want %q", in, got, want)
		}
	}
	for _, in := range mustKeep {
		if got := NewRedactor().String(in); got != in {
			t.Errorf("%q: an ordinary value was hidden: got %q", in, got)
		}
	}
	// A structured field named like a key is not a credential by its name alone: only text is matched by *_key.
	e := NewRedactor().Prepare(Event{"type": "tool_use", "input": map[string]any{"cache_key": "builds/main"}})
	if got := e["input"].(map[string]any)["cache_key"]; got != "builds/main" {
		t.Errorf("structured cache_key: an ordinary value was hidden: got %v", got)
	}
}

// visiblePart is three characters of the credential that got shows and want does not, or "".
func visiblePart(credential, got, want string) string {
	for i := 0; i+3 <= len(credential); i++ {
		if part := credential[i : i+3]; strings.Contains(got, part) && !strings.Contains(want, part) {
			return part
		}
	}
	return ""
}

// What a *_key name teaches the redactor for later events: a credential's value, never an ordinary one.
func TestKeyNamesLearnOnlyCredentials(t *testing.T) {
	for name, c := range map[string]struct{ first, later, wantFirst, wantLater string }{
		"foreign_key": {"belongs_to :org, foreign_key: :organization_id", "where(:organization_id)",
			"belongs_to :org, foreign_key: :organization_id", "where(:organization_id)"},
		"cache_key in JSON": {`{"cache_key":"builds/main/linux-amd64"}`, "restored builds/main/linux-amd64",
			`{"cache_key":"builds/main/linux-amd64"}`, "restored builds/main/linux-amd64"},
		"SIGNING_KEY": {"SIGNING_KEY=abcdefgh12345678", "signed with abcdefgh12345678",
			"SIGNING_KEY=[REDACTED]", "signed with [REDACTED]"},
		"STRIPE_KEY inside cache_key": {"cache_key=STRIPE_KEY=abcdefgh12345678", "charged with abcdefgh12345678",
			"cache_key=STRIPE_KEY=[REDACTED]", "charged with [REDACTED]"},
	} {
		r := NewRedactor()
		first := r.Prepare(NewEvent(ToolResult, time.Time{}, map[string]any{"call_id": "1", "output": c.first}))["output"]
		later := r.Prepare(NewEvent(ToolCall, time.Time{}, map[string]any{"call_id": "2", "input": map[string]any{"command": c.later}}))["input"].(map[string]any)["command"]
		for _, e := range []struct {
			event     string
			got, want any
		}{{"first", first, c.wantFirst}, {"later", later, c.wantLater}} {
			if e.got == e.want {
				continue
			}
			wrong := "an ordinary value was hidden"
			if strings.Contains(e.got.(string), "abcdefgh12345678") {
				wrong = "a credential stayed visible"
			}
			t.Errorf("%s, %s event: %s: got %q, want %q", name, e.event, wrong, e.got, e.want)
		}
	}
}

func TestPrepareCutsHugeEventsAndKeepsCharacters(t *testing.T) {
	r := NewRedactor()
	e := r.Prepare(NewEvent(ToolCall, time.Time{}, map[string]any{"call_id": "1", "name": "Write", "input": map[string]any{"content": strings.Repeat("é", 100*1024)}}))
	b, _ := json.Marshal(e)
	if len(b) > MaxEventBytes || e["truncated"] != true {
		t.Fatalf("event is %d bytes, truncated %v", len(b), e["truncated"])
	}
	content := e["input"].(map[string]any)["content"].(string)
	if !strings.HasPrefix(content, "é") || strings.ContainsRune(content, '�') || len(content)%2 != 0 {
		t.Fatalf("content cut inside a character: %d bytes", len(content))
	}
	out := r.Prepare(NewEvent(ToolResult, time.Time{}, map[string]any{"call_id": "1", "output": strings.Repeat("é", 3000)}))
	if s := out["output"].(string); len(s) != MaxToolOutput || out["bytes"] != 6000 {
		t.Fatalf("output %d bytes, bytes %v", len(s), out["bytes"])
	}
}

// After a resume only the reissued token is known: an earlier one is found by its shape, even glued to other
// characters, in text, tool input and keys.
func TestEarlierSessionTokensAreRedactedByShapeAnywhere(t *testing.T) {
	r := NewRedactor(reissuedToken, machineToken)
	for _, in := range []string{
		"x" + sessionToken + "y",
		"TOKEN=abc" + sessionToken,
		"https://h/?t=" + sessionToken + "&z=1",
		sessionToken + sessionToken,
		"_" + strings.Replace(machineToken, "C", "D", -1) + "_more",
	} {
		if got := r.String(in); strings.Contains(got, "AAAAAAAAAAAAAAAAAAAAAAAA") || strings.Contains(got, "DDDDDDDDDDDDDDDDDDDDDDDD") {
			t.Errorf("%q: got %q", in, got)
		}
	}
	e := r.Prepare(NewEvent(ToolCall, time.Time{}, map[string]any{"call_id": "1", "name": "Bash",
		"input": map[string]any{"cmd" + sessionToken: []any{"echo x" + sessionToken}}}))
	b, _ := json.Marshal(e)
	if strings.Contains(string(b), sessionToken) {
		t.Errorf("tool input kept the token: %s", b)
	}
}

// A structured tool input of many small strings, far over the request limit, is bounded while keeping what the event
// is: it ships instead of being refused (413) and dropped.
func TestPrepareBoundsStructuredInputs(t *testing.T) {
	items := make([]any, 40000)
	for i := range items {
		items[i] = fmt.Sprintf("item-%d", i)
	}
	e := NewRedactor().Prepare(NewEvent(ToolCall, time.Time{}, map[string]any{"call_id": "c9", "name": "Write",
		"input": map[string]any{"items": items, "more": map[string]any{"a": items[:5000]}}}))
	b, _ := json.Marshal(e)
	if len(b) > MaxEventBytes || e["call_id"] != "c9" || e["name"] != "Write" || e.Type() != ToolCall || e["truncated"] != true {
		t.Fatalf("event is %d bytes: %.300s", len(b), b)
	}
	// Many fields, each big: still bounded.
	f := map[string]any{"call_id": "c1"}
	for i := 0; i < 50; i++ {
		f[fmt.Sprint("k", i)] = items[:3000]
	}
	e = NewRedactor().Prepare(NewEvent(ToolCall, time.Time{}, f))
	if b, _ := json.Marshal(e); len(b) > MaxEventBytes || e["call_id"] != "c1" {
		t.Fatalf("event is %d bytes", len(b))
	}
}

// A lease token as collie's claim_task returns it: 32 hex characters, a shape too common to redact by itself.
const leaseToken = "5f0c9a1b2d3e4f5061728394a5b6c7d8"

// An upload token as collie's UploadToken issues it (urlsafe_base64(32): 43 url-safe characters), the credential of
// <origin>/uploads/<token>.
const uploadTok = "Zq3_x-9Lm2Pw8Rt5Yv1Bn4Kc7Hd0Jf6Gs2Ae8Uo3Wi5"

// Lease tokens (and every credential collie hands the agent) are found by their key: in a structured tool input, in
// JSON embedded in a tool output's text (escaped or not), and from then on anywhere in the same or later events.
func TestLeaseTokensAreNeverShipped(t *testing.T) {
	fc := &fakeCollie{}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "uuid.jsonl")
	claimed := `{"lease_token":"` + leaseToken + `","lease_expires_at":"2026-12-01T16:49:16-03:00","task":{"id":1430}}`
	upload := `{"upload_url":"https://collies.sh/uploads/` + uploadTok + `","expires_at":"2026-12-01T16:59:00-03:00"}`
	escaped, _ := json.Marshal(claimed) // JSON inside a JSON string: \"lease_token\":\"...\"
	lines := jsonlLine(t, "assistant", []any{map[string]any{"type": "tool_use", "id": "c1", "name": "mcp__collie__claim_task",
		"input": map[string]any{"task_id": 1430, "agent": "Claude Code"}}}) +
		jsonlLine(t, "user", []any{map[string]any{"type": "tool_result", "tool_use_id": "c1",
			"content": []any{map[string]any{"type": "text", "text": claimed}}}}) +
		jsonlLine(t, "assistant", []any{map[string]any{"type": "tool_use", "id": "c2", "name": "mcp__collie__report_progress",
			"input": map[string]any{"task_id": 1430, "lease_token": leaseToken, "kind": "progress"}}}) +
		jsonlLine(t, "user", []any{map[string]any{"type": "tool_result", "tool_use_id": "c2", "content": "renewed: " + string(escaped)}}) +
		jsonlLine(t, "assistant", []any{map[string]any{"type": "tool_use", "id": "c3", "name": "Bash",
			"input": map[string]any{"command": "echo " + leaseToken + " && curl -F file=@a.png 'https://collies.sh/up?token=tk_0123456789abcdef'"}}}) +
		jsonlLine(t, "user", []any{map[string]any{"type": "tool_result", "tool_use_id": "c3", "content": upload}}) +
		// Copies of the upload token without the whole URL: the route alone, and the bare token.
		jsonlLine(t, "assistant", []any{map[string]any{"type": "tool_use", "id": "c4", "name": "Bash",
			"input": map[string]any{"command": "curl -F file=@shot.png http://localhost:3000/uploads/" + uploadTok}}}) +
		jsonlLine(t, "user", []any{map[string]any{"type": "tool_result", "tool_use_id": "c4", "content": "posted to token " + uploadTok}}) +
		jsonlLine(t, "assistant", []any{map[string]any{"type": "text", "text": "I keep lease " + leaseToken + " for later"}})
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newShipper(t, srv, t.TempDir(), path, reissuedToken, machineToken)
	s.Start(Resumed)
	s.Close(Finished, 2*time.Second)

	payload := strings.Join(fc.bodies, "\n")
	for _, secret := range []string{leaseToken, uploadTok, "tk_0123456789abcdef"} {
		if strings.Contains(payload, secret) {
			t.Errorf("%s was shipped: %s", secret, payload)
		}
	}
	var calls, results int
	for _, e := range fc.events() {
		switch e["type"] {
		case ToolCall:
			calls++
			if e["call_id"] == "c2" {
				in := e["input"].(map[string]any)
				if in["lease_token"] != Redacted || in["task_id"] != 1430.0 || in["kind"] != "progress" || e["name"] != "mcp__collie__report_progress" {
					t.Errorf("report_progress call: %v", e)
				}
			}
		case ToolResult:
			results++
			if e["call_id"] == "c1" && !strings.Contains(e["output"].(string), `"lease_expires_at":"2026-12-01T16:49:16-03:00"`) {
				t.Errorf("claim_task result lost more than the token: %v", e["output"])
			}
		}
	}
	if !strings.Contains(payload, "localhost:3000/uploads/[REDACTED]") {
		t.Errorf("the upload route was not kept: %s", payload)
	}
	if calls != 4 || results != 4 {
		t.Errorf("got %d calls and %d results", calls, results)
	}
}

func TestRedactorKeyedSecretsInText(t *testing.T) {
	cases := map[string]string{
		`{"lease_token":"` + leaseToken + `","task_id":3}`:     `{"lease_token":"[REDACTED]","task_id":3}`,
		`{\"lease_token\":\"` + leaseToken + `\",\"x\":1}`:     `{\"lease_token\":\"[REDACTED]\",\"x\":1}`,
		`{'session_token': 'abcdefgh12345678', 'ok': True}`:    `{'session_token': '[REDACTED]', 'ok': True}`,
		`{"Authorization": "Basic Zm9vOmJhcg==", "a": 1}`:      `{"Authorization": "[REDACTED]", "a": 1}`,
		`{"password":"hunter2", "secret": "s", "token": "t1"}`: `{"password":"[REDACTED]", "secret": "[REDACTED]", "token": "[REDACTED]"}`,
		"LEASE_TOKEN=" + leaseToken + " next":                  "LEASE_TOKEN=[REDACTED] next",
		"lease_token: " + leaseToken:                           "lease_token: [REDACTED]",
		"GET /x?page=2&access_token=abc123&z=1":                "GET /x?page=2&access_token=[REDACTED]&z=1",
		"https://b.s3/o?X-Amz-Signature=deadbeef&X-Amz-Date=1": "https://b.s3/o?X-Amz-Signature=[REDACTED]&X-Amz-Date=1",
		// Not credentials: counts, ids, hashes and code comparing a token.
		`{"input_tokens":120,"output_tokens":4,"call_id":"toolu_01ABC"}`: `{"input_tokens":120,"output_tokens":4,"call_id":"toolu_01ABC"}`,
		"commit " + leaseToken + " is green":                             "commit " + leaseToken + " is green",
		"if lease_token == nil {":                                        "if lease_token == nil {",
		"the token budget is fine":                                       "the token budget is fine",
	}
	for in, want := range cases {
		if got := NewRedactor().String(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestPrepareRedactsSecretKeysButKeepsIdentity(t *testing.T) {
	r := NewRedactor()
	e := r.Prepare(NewEvent(ToolCall, time.Time{}, map[string]any{"call_id": "toolu_1", "name": "mcp__collie__renew_lease",
		"input": map[string]any{"task_id": 9, "lease_token": leaseToken, "lease_minutes": 30,
			"nested": []any{map[string]any{"api_key": "k", "machine_token": "m", "max_tokens": 5, "token": 7}}}}))
	in := e["input"].(map[string]any)
	n := in["nested"].([]any)[0].(map[string]any)
	if e["call_id"] != "toolu_1" || e["name"] != "mcp__collie__renew_lease" || in["lease_token"] != Redacted ||
		in["task_id"] != 9 || in["lease_minutes"] != 30 || n["api_key"] != Redacted || n["machine_token"] != Redacted ||
		n["max_tokens"] != 5 || n["token"] != 7 {
		t.Fatalf("got %v", e)
	}
	// Learned: the same lease token is redacted in a later event's text, but a short placeholder is not learned.
	if got := r.String("lease is " + leaseToken); got != "lease is [REDACTED]" {
		t.Errorf("not learned: %q", got)
	}
	r.Prepare(NewEvent(ToolCall, time.Time{}, map[string]any{"input": map[string]any{"token": "undefined"}}))
	if got := r.String("x is undefined"); got != "x is undefined" {
		t.Errorf("placeholder learned: %q", got)
	}
}

// After a restart the lines read again teach the new shipper the credentials they carried: a lease token claim_task
// returned before the restart is still redacted when it shows up in plain text after it.
func TestLeaseTokenLearnedBeforeARestartStaysRedacted(t *testing.T) {
	fc := &fakeCollie{fail: map[int]int{}, store: map[int]bool{}}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "uuid.jsonl")
	write := func(s string) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	write(jsonlLine(t, "user", []any{map[string]any{"type": "tool_result", "tool_use_id": "c1",
		"content": `{"lease_token":"` + leaseToken + `"}`}}))
	s := newShipper(t, srv, dir, path)
	s.Start(Started)
	s.Close(Suspended, 2*time.Second)

	write(jsonlLine(t, "assistant", []any{map[string]any{"type": "text", "text": "my lease is " + leaseToken}}))
	s = newShipper(t, srv, dir, path)
	s.Start(Resumed)
	s.Close(Finished, 2*time.Second)

	payload := strings.Join(fc.bodies, "\n")
	if strings.Contains(payload, leaseToken) || !strings.Contains(payload, "my lease is [REDACTED]") {
		t.Fatalf("payload: %s", payload)
	}
}

// A batch can end partway through a line (a saved Skip): after a restart the events of that line before the Skip were
// shipped already and are not prepared again, but the credentials they carried are still learned before the rest of
// the line is.
func TestLeaseTokenInTheSkippedPartOfALineStaysRedacted(t *testing.T) {
	fc := &fakeCollie{fail: map[int]int{}, store: map[int]bool{}}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "uuid.jsonl")
	line := jsonlLine(t, "user", []any{
		map[string]any{"type": "tool_result", "tool_use_id": "c1", "content": `{"lease_token":"` + leaseToken + `"}`},
		map[string]any{"type": "text", "text": "my lease is " + leaseToken},
	})
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	st := fmt.Sprintf(`{"path":%q,"pos":{"offset":0,"skip":1},"acked_seq":0}`, path)
	if err := os.WriteFile(filepath.Join(dir, StateFile), []byte(st), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newShipper(t, srv, dir, path)
	s.Start(Resumed)
	s.Close(Finished, 2*time.Second)

	payload := strings.Join(fc.bodies, "\n")
	if strings.Contains(payload, leaseToken) || !strings.Contains(payload, "my lease is [REDACTED]") || strings.Contains(payload, `"call_id":"c1"`) {
		t.Fatalf("payload: %s", payload)
	}
}

// A dispatch's transcript URL is a credential: its cmt_ token is redacted by shape, and the URL given to the redactor
// (as `poimo-agent ship` does) is redacted whole.
func TestTranscriptURLTokenIsRedacted(t *testing.T) {
	token := "cmt_DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD"
	url := "https://poimo.test/transcripts/v1/" + token
	for name, r := range map[string]*Redactor{"by shape": NewRedactor(), "given": NewRedactor(url, token)} {
		e := NewEvent("assistant_message", time.Time{}, map[string]any{"text": "POIMO_TRANSCRIPT_URL=" + url + " and glued" + token})
		got := fmt.Sprint(r.Prepare(e)["text"])
		if strings.Contains(got, token) || strings.Contains(got, "DDDDDDDD") {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// A test account's values are redacted however short, as an address, a form and HTML write them too, and a short one is
// not looked for in what replaced another.
func TestAddExactRedactsShortSecrets(t *testing.T) {
	r := NewRedactor()
	r.Add("short") // too common to redact
	r.AddExact("a&b'1")
	r.AddExact("RED")
	r.AddExact("")
	got := r.String("short a&b'1 a%26b%271 a&amp;b&#39;1 RED ok")
	if want := "short [REDACTED] [REDACTED] [REDACTED] [REDACTED] ok"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// Values that also appear in an event's own fields do not break them, and are redacted in what the event carries.
func TestPrepareKeepsTheEnvelopeWithShortSecrets(t *testing.T) {
	r := NewRedactor()
	for _, v := range []string{"user", "1234", "started", "toolu", "2026"} {
		r.AddExact(v)
	}
	ts := time.Date(2026, 12, 30, 12, 34, 56, 123400000, time.UTC)
	e := r.Prepare(NewEvent(UserMessage, ts, map[string]any{"text": "sign in as user with 1234"}))
	if e.Type() != UserMessage || e["ts"] != "2026-12-30T12:34:56.1234Z" || e["text"] != "sign in as [REDACTED] with [REDACTED]" {
		t.Errorf("message %v", e)
	}
	e = r.Prepare(NewEvent(ToolCall, ts, map[string]any{"call_id": "toolu_1234", "name": "x", "input": map[string]any{"text": "1234", "type": "user"}}))
	if e["call_id"] != "toolu_1234" || fmt.Sprint(e["input"]) != "map[text:[REDACTED] type:[REDACTED]]" {
		t.Errorf("call %v", e)
	}
	if e = r.Prepare(NewEvent(Lifecycle, ts, map[string]any{"state": "started"})); e["state"] != "started" {
		t.Errorf("lifecycle %v", e)
	}
}
