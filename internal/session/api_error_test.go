package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// connectionLost is the entry Claude Code writes to its transcript when the API connection drops mid-response, as in
// a local session on 2026-12-09.
const connectionLost = `{"type":"assistant","isApiErrorMessage":true,"error":"server_error","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"API Error: Connection lost mid-response. The response above may be incomplete."}]}}`

// apiErrorCLI is an interactive Claude Code whose first FAKE_API_ERRORS turns stop on connectionLost and the rest end
// normally. Each turn touches the activity file (a prompt, a tool) and then the idle file (Stop, StopFailure); between
// turns it waits for a line on its terminal, kept in $FAKE_OUT/claude/typed, and /exit ends it.
const apiErrorCLI = `#!/bin/sh
out="$FAKE_OUT/claude"; mkdir -p "$out"
sdir=""; sid=""; prev=""
for a in "$@"; do
  [ "$prev" = --settings ] && sdir=$(dirname "$a")
  [ "$prev" = --session-id ] && sid="$a"
  prev="$a"
done
t="$CLAUDE_CONFIG_DIR/projects/p/$sid.jsonl"
mkdir -p "$(dirname "$t")"; echo '{}' > "$t"
turns=0
while :; do
  touch "$sdir/activity"; sleep 0.05
  if [ "$turns" -lt "${FAKE_API_ERRORS:-0}" ]; then
    printf '%s\n' '` + connectionLost + `' >> "$t"
  else
    printf '%s\n' '{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}' >> "$t"
  fi
  touch "$sdir/idle"
  IFS= read -r cmd || exit 5
  printf '%s\n' "$cmd" >> "$out/typed"
  [ "$cmd" = /exit ] && exit 0
  turns=$((turns+1))
done
`

func apiErrorEnv(t *testing.T, errors string) (*Manager, *fakeAPI, string, string, *syncBuffer) {
	t.Helper()
	m, api, repo, out, logs := busyEnv(t)
	if err := os.WriteFile(filepath.Join(filepath.Dir(repo), "bin", "claude"), []byte(apiErrorCLI), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_API_ERRORS", errors)
	m.IdlePoll = 20 * time.Millisecond
	return m, api, repo, out, logs
}

func typedLines(t *testing.T, out string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(out, "claude", "typed"))
	if err != nil {
		t.Fatalf("nothing was typed: %v", err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

// An interactive Claude Code session whose turn stops on "Connection lost mid-response" waits for a person to say go
// on, and none is watching: poimo-agent says it, after a wait, and the session carries on with its work instead of
// sitting idle until the idle timeout ends it with the work half done.
func TestAClaudeTurnCutOffByAnAPIErrorIsToldToGoOn(t *testing.T) {
	m, api, repo, out, logs := apiErrorEnv(t, "2")
	m.APIErrorWaits = []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond}
	m.IdleTimeout = 500 * time.Millisecond
	run(t, m, session(2901, "claude", repo, "auto"))

	typed := typedLines(t, out)
	if len(typed) != 3 || typed[2] != "/exit" {
		t.Fatalf("typed %q, want two go-on messages and /exit; log:\n%s", typed, logs.String())
	}
	for _, line := range typed[:2] {
		if line != goOnAfter("API Error: Connection lost mid-response. The response above may be incomplete.") {
			t.Errorf("typed %q, want the go-on message naming the error", line)
		}
	}
	if !strings.Contains(logs.String(), "the agent's turn stopped on an API error (API Error: Connection lost mid-response.") ||
		!strings.Contains(logs.String(), "(retry 2 of 3)") {
		t.Errorf("the log does not tell the retries; log:\n%s", logs.String())
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.reasons) != 1 || api.reasons[0] != "" || api.failures[0] != nil {
		t.Errorf("finished with reason %q and failure %v, want neither: the session carried on", api.reasons, api.failures)
	}
}

// A turn that keeps stopping on an API error (the machine lost its network) is told to go on as many times as there
// are waits; the next stop on one ends the session at once, without waiting for the idle timeout, and collie hears why.
func TestAClaudeSessionWhoseAPIErrorsRunOutEndsWithTheReason(t *testing.T) {
	m, api, repo, out, logs := apiErrorEnv(t, "10")
	m.APIErrorWaits = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}
	m.IdleTimeout = time.Hour
	begin := time.Now()
	run(t, m, session(2902, "claude", repo, "auto"))
	if took := time.Since(begin); took > 10*time.Second {
		t.Errorf("the session took %v to end", took)
	}

	typed := typedLines(t, out)
	if len(typed) != 3 || typed[2] != "/exit" || !strings.HasPrefix(typed[0], "Your last response was cut off") {
		t.Fatalf("typed %q, want two go-on messages and /exit; log:\n%s", typed, logs.String())
	}
	if !strings.Contains(logs.String(), "stopped on an API error again after 2 retries") {
		t.Errorf("no log line says the retries ran out; log:\n%s", logs.String())
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	want := "claude API error after 2 retries: API Error: Connection lost mid-response. The response above may be incomplete."
	if len(api.reasons) != 1 || api.reasons[0] != want {
		t.Errorf("finished reasons = %q, want %q", api.reasons, want)
	}
}

// Only the last entry counts: an API error the agent got past is no reason to tell it to go on, and other API errors
// (a failed login, a usage limit, a prompt too long) are not passing ones.
func TestClaudeAPIErrorIn(t *testing.T) {
	ok := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}`
	for _, c := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"cut off", []string{ok, connectionLost}, "API Error: Connection lost mid-response. The response above may be incomplete."},
		{"got past it", []string{connectionLost, `{"type":"user","message":{"content":"go on"}}`, ok}, ""},
		{"a prompt too long", []string{`{"type":"assistant","isApiErrorMessage":true,"error":"invalid_request","message":{"content":[{"type":"text","text":"Prompt is too long"}]}}`}, ""},
		{"a failed login", []string{`{"type":"assistant","isApiErrorMessage":true,"error":"authentication_failed","message":{"content":[{"type":"text","text":"Login expired · Please run /login"}]}}`}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "t.jsonl")
			if err := os.WriteFile(path, []byte(strings.Join(c.lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := (Claude{}).APIErrorIn(path); got != c.want {
				t.Errorf("APIErrorIn = %q, want %q", got, c.want)
			}
		})
	}
}
