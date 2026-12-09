package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// codexLimitCLI is codex 0.172.0 hitting its usage limit, as in review T2466 (collie session 2416, 2026-12-09): the
// -o file is left empty, the rollout ends in task_complete with error.codex_error_info "usage_limit_exceeded", and
// codex exits 1. With FAKE_LIMIT=text the rollout has no "codex" rate_limits (a session started while the limit was
// already hit, as sessions 2420 and 2422 were): only the message tells the reset time. FAKE_LIMIT_AT replaces the
// message's "7:54 PM".
const codexLimitCLI = `#!/bin/sh
outfile=""; prev=""
for a in "$@"; do
  if [ "$prev" = "-o" ]; then outfile="$a"; fi
  prev="$a"
done
if [ -n "$outfile" ]; then : > "$outfile"; fi
msg='You’ve hit your usage limit. Upgrade to Pro (https://chatgpt.com/explore/pro), visit https://chatgpt.com/settings/usage to purchase more credits or try again at '"${FAKE_LIMIT_AT:-7:54 PM}"'.'
r="$CODEX_HOME/sessions/2026/12/09/rollout-2026-12-09T17-51-10-t1.jsonl"
mkdir -p "$(dirname "$r")"
echo '{"timestamp":"2026-12-09T20:51:10.000Z","type":"session_meta","payload":{"id":"t1","cwd":"'"$PWD"'","cli_version":"0.172.0","originator":"codex_exec","source":"exec"}}' > "$r"
echo '{"timestamp":"2026-12-09T20:51:11.548Z","type":"event_msg","payload":{"type":"task_started","turn_id":"u1","started_at":1796849471,"model_context_window":475000}}' >> "$r"
if [ "$FAKE_LIMIT" != text ]; then
  echo '{"timestamp":"2026-12-09T20:52:49.653Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1394419,"cached_input_tokens":1282688,"output_tokens":3032,"total_tokens":1397451}},"rate_limits":{"limit_id":"codex","limit_name":null,"primary":{"used_percent":100.0,"window_minutes":300,"resets_at":1796856844},"secondary":{"used_percent":69.0,"window_minutes":10080,"resets_at":1796906609},"credits":{"has_credits":false,"unlimited":false,"balance":"0"},"plan_type":"plus","rate_limit_reached_type":null}}}' >> "$r"
fi
echo '{"timestamp":"2026-12-09T20:53:03.031Z","type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":{"limit_id":"premium","limit_name":null,"primary":null,"secondary":null,"credits":{"has_credits":false,"unlimited":false,"balance":"0"},"plan_type":"plus","rate_limit_reached_type":null}}}' >> "$r"
if [ "$FAKE_LIMIT" != stdout ]; then
  printf '%s\n' '{"timestamp":"2026-12-09T20:53:03.038Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"u1","last_agent_message":null,"error":{"message":"'"$msg"'","codex_error_info":"usage_limit_exceeded"},"started_at":1796849471,"completed_at":1796849583}}' >> "$r"
fi
echo '{"type":"thread.started","thread_id":"t1"}'
echo '{"type":"turn.started"}'
echo '{"type":"turn.completed","usage":{"input_tokens":1394419,"cached_input_tokens":1282688,"output_tokens":3032}}'
printf '%s\n' '{"type":"turn.failed","error":{"message":"'"$msg"'"}}'
exit 1
`

// usageLimitFailure is a finished event's failure as collie reads it: resets_at is ISO 8601 UTC, or absent.
type usageLimitFailure struct {
	Kind     string  `json:"kind"`
	Agent    string  `json:"agent"`
	Message  string  `json:"message"`
	ResetsAt *string `json:"resets_at"`
}

// resetsAt is the failure's resets_at as a time; it fails the test unless it is ISO 8601 in UTC.
func (f usageLimitFailure) resetsAt(t *testing.T) time.Time {
	t.Helper()
	if f.ResetsAt == nil {
		return time.Time{}
	}
	r, err := time.Parse(time.RFC3339, *f.ResetsAt)
	if err != nil || !strings.HasSuffix(*f.ResetsAt, "Z") {
		t.Errorf("resets_at = %q, want ISO 8601 UTC", *f.ResetsAt)
	}
	return r
}

// localClockAfter is hour:minute in the machine's local time on the day of at, or the next day when it already passed.
func localClockAfter(at time.Time, hour, minute int) time.Time {
	l := at.In(time.Local)
	c := time.Date(l.Year(), l.Month(), l.Day(), hour, minute, 0, 0, time.Local)
	if c.Before(at) {
		c = c.AddDate(0, 0, 1)
	}
	return c
}

// G289 C1: a codex session that hits its usage limit (review T2466) is reported as failure kind usage_limit naming
// codex, with the reset time, and not read as a review the agent wrote wrong ("the review the agent wrote is not
// valid"). The finished event's reason, which collie shows on the task, names the limit and the reset time.
func TestACodexSessionAtItsUsageLimitIsReportedAsAUsageLimitFailure(t *testing.T) {
	errAt := time.Date(2026, 12, 9, 20, 53, 3, 0, time.UTC)
	fromText := localClockAfter(errAt, 19, 54)
	for _, c := range []struct {
		mode string
		want time.Time
	}{
		{"rollout", time.Unix(1796856844, 0)}, // rate_limits.primary.resets_at of the last "codex" token_count: the window at 100%
		{"text", fromText},                    // no "codex" rate_limits: the message's "try again at 7:54 PM"
	} {
		for _, purpose := range []string{"reviewer", "code"} {
			t.Run(c.mode+"/"+purpose, func(t *testing.T) {
				m, api, repo, _, logs := busyEnv(t)
				t.Setenv("FAKE_IDLE", "")
				t.Setenv("FAKE_LIMIT", c.mode)
				bin := filepath.Join(filepath.Dir(repo), "bin")
				if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(codexLimitCLI), 0o755); err != nil {
					t.Fatal(err)
				}
				s := reviewSession(2866, "codex", repo)
				if purpose == "code" {
					s = session(2866, "codex", repo, "auto")
				}
				run(t, m, s)
				if strings.Contains(logs.String(), "the review the agent wrote is not valid") {
					t.Errorf("a usage limit was read as an invalid review; log:\n%s", logs.String())
				}
				api.mu.Lock()
				defer api.mu.Unlock()
				if len(api.failures) != 1 || api.failures[0] == nil {
					t.Fatalf("finished failures = %v, want one usage_limit failure; log:\n%s", api.failures, logs.String())
				}
				b, _ := json.Marshal(api.failures[0])
				var f usageLimitFailure
				_ = json.Unmarshal(b, &f)
				if f.Kind != "usage_limit" || f.Agent != "codex" || !strings.Contains(f.Message, "usage limit") {
					t.Errorf("failure = %s, want kind usage_limit, agent codex and codex's message", b)
				}
				if got := f.resetsAt(t); !got.Equal(c.want) {
					t.Errorf("resets_at = %v, want %v", got, c.want)
				}
				if api.finished[0] != 1 || api.reviews[0] != nil {
					t.Errorf("finished exit %d with review %s, want exit 1 and no review", api.finished[0], api.reviews[0])
				}
				// The reset reads as its local clock time, after the date when it is not today ("Dec 10 19:54"): which
				// one depends on when and where the test runs.
				prefix, clock := "codex usage limit reached, resets at ", c.want.In(time.Local).Format("15:04")
				want := regexp.MustCompile(regexp.QuoteMeta(prefix) + `(?:[A-Z][a-z]{2} \d{1,2} )?` + regexp.QuoteMeta(clock) + `\b`)
				if !want.MatchString(api.reasons[0]) || !strings.HasPrefix(api.reasons[0], prefix) {
					t.Errorf("finished reason = %q, want %q followed by the reset at %s", api.reasons[0], prefix, clock)
				}
				if !want.MatchString(logs.String()) {
					t.Errorf("no log line says %q with the reset at %s; log:\n%s", prefix, clock, logs.String())
				}
			})
		}
	}
}

// codex's other ways to tell the limit: only its --json output (no task_complete in the rollout), and a reset on
// another day ("try again at Dec 10th, 2026 9:43 AM").
func TestACodexUsageLimitFromItsOutputOrOnAnotherDay(t *testing.T) {
	for _, c := range []struct {
		name, mode, at string
		want           time.Time
	}{
		{"stdout", "stdout", "7:54 PM", localClockAfter(time.Now(), 19, 54)},
		{"another day", "text", "Dec 10th, 2026 9:43 AM", time.Date(2026, 12, 10, 9, 43, 0, 0, time.Local)},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, api, repo, _, logs := busyEnv(t)
			t.Setenv("FAKE_IDLE", "")
			t.Setenv("FAKE_LIMIT", c.mode)
			t.Setenv("FAKE_LIMIT_AT", c.at)
			bin := filepath.Join(filepath.Dir(repo), "bin")
			if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(codexLimitCLI), 0o755); err != nil {
				t.Fatal(err)
			}
			run(t, m, reviewSession(2867, "codex", repo))
			api.mu.Lock()
			defer api.mu.Unlock()
			if len(api.failures) != 1 || api.failures[0] == nil {
				t.Fatalf("finished failures = %v, want one usage_limit failure; log:\n%s", api.failures, logs.String())
			}
			b, _ := json.Marshal(api.failures[0])
			var f usageLimitFailure
			_ = json.Unmarshal(b, &f)
			if f.Kind != "usage_limit" || f.Agent != "codex" {
				t.Errorf("failure = %s, want kind usage_limit and agent codex", b)
			}
			if got := f.resetsAt(t); !got.Equal(c.want) {
				t.Errorf("resets_at = %v, want %v", got, c.want)
			}
			if api.reviews[0] != nil {
				t.Errorf("a review was sent: %s", api.reviews[0])
			}
		})
	}
}

// G289: an interactive Claude Code coder session whose turn stops on its usage limit would wait there for the reset
// while its task's lease lapses. It is ended at once, without waiting for the idle timeout, and reported as failure
// kind usage_limit naming claude with the reset time its message tells (collie then gives the task to another runner).
// Claude Code words the limit in more than one way; the reset time is read where it is stated.
func TestAClaudeSessionAtItsUsageLimitEndsAtOnce(t *testing.T) {
	stamp := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	ba, err := time.LoadLocation("America/Argentina/Buenos_Aires")
	if err != nil {
		t.Skip("no tz database:", err)
	}
	for _, c := range []struct {
		name, text string
		want       time.Time
	}{
		{"resets clock", "You've hit your limit · resets 3pm (America/Argentina/Buenos_Aires)", time.Date(2026, 12, 10, 15, 0, 0, 0, ba)},
		{"epoch", "Claude AI usage limit reached|1796856844", time.Unix(1796856844, 0)},
		{"no reset time", "You've hit your usage limit.", time.Time{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, api, repo, _, logs := busyEnv(t)
			entry, _ := json.Marshal(map[string]any{
				"type": "assistant", "timestamp": stamp.Format(time.RFC3339Nano), "isApiErrorMessage": true, "error": "rate_limit",
				"message": map[string]any{"model": "<synthetic>", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": c.text}}},
			})
			t.Setenv("FAKE_TRANSCRIPT", string(entry))
			m.IdleTimeout = time.Hour
			m.IdlePoll = 20 * time.Millisecond
			begin := time.Now()
			run(t, m, session(2868, "claude", repo, "auto"))
			if took := time.Since(begin); took > 10*time.Second {
				t.Errorf("the session took %v to end", took)
			}
			api.mu.Lock()
			defer api.mu.Unlock()
			if len(api.failures) != 1 || api.failures[0] == nil {
				t.Fatalf("finished failures = %v, want one usage_limit failure; log:\n%s", api.failures, logs.String())
			}
			b, _ := json.Marshal(api.failures[0])
			var f usageLimitFailure
			_ = json.Unmarshal(b, &f)
			if f.Kind != "usage_limit" || f.Agent != "claude" || f.Message != c.text {
				t.Errorf("failure = %s, want kind usage_limit, agent claude and its message", b)
			}
			if got := f.resetsAt(t); !got.Equal(c.want) {
				t.Errorf("resets_at = %v, want %v", got, c.want)
			}
			if !strings.Contains(logs.String(), "the agent stopped on its usage limit, ending it") {
				t.Errorf("no log line says the session was ended on its usage limit; log:\n%s", logs.String())
			}
			if c.want.IsZero() && !strings.HasPrefix(api.reasons[0], "claude usage limit reached, reset time unknown") {
				t.Errorf("reason = %q", api.reasons[0])
			}
		})
	}
}

// A passing rate limit (an API error Claude Code retries, not the plan's usage limit) does not end the session early
// nor report a usage limit: it ends on the idle timeout as before.
func TestAClaudeRateLimitThatIsNoUsageLimitIsNotReportedAsOne(t *testing.T) {
	m, api, repo, _, logs := busyEnv(t)
	t.Setenv("FAKE_TRANSCRIPT", `{"type":"assistant","isApiErrorMessage":true,"error":"rate_limit","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"API Error: Request rejected (429) · rate_limit_error"}]}}`)
	m.IdleTimeout = 300 * time.Millisecond
	m.IdlePoll = 20 * time.Millisecond
	run(t, m, session(2869, "claude", repo, "auto"))
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.failures) != 1 || api.failures[0] != nil {
		t.Errorf("failures = %v, want none; log:\n%s", api.failures, logs.String())
	}
	if strings.Contains(logs.String(), "usage limit") {
		t.Errorf("a plain rate limit was logged as a usage limit; log:\n%s", logs.String())
	}
}
