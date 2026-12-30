package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestUnauthorizedIsRevokedEvenWhenTheBodyFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Promise a body, send part of it and drop the connection.
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"inv`))
		w.(http.Flusher).Flush()
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	}))
	defer srv.Close()
	_, err := NewClient(srv.URL, "tok", "test").Heartbeat(context.Background(), Heartbeat{})
	if !errors.Is(err, ErrRevoked) {
		t.Fatalf("err = %v, want ErrRevoked", err)
	}
}

func TestServerErrorIsNotRevoked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("bad gateway"))
	}))
	defer srv.Close()
	_, err := NewClient(srv.URL, "tok", "test").Heartbeat(context.Background(), Heartbeat{})
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 502 || errors.Is(err, ErrRevoked) {
		t.Fatalf("err = %v", err)
	}
}

func TestDispatchDecodesCollieMessage(t *testing.T) {
	// Exactly what collie's MachineSession#message sends: reference is the dispatch's bigint column.
	raw := `{"type":"dispatch","dispatch_id":91,"session_id":7,"runner_id":3,"kind":"work_goal","purpose":"code",
	"reference":148,"payload":"collie work_goal #148 in poimo-agent","project":"collies","codebase":"poimo-agent",
	"mcp_url":"https://collies.sh/p/collies/mcp","ack_deadline":"2026-11-25T10:00:30Z"}`
	var d Dispatch
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatalf("decoding collie's message: %v", err)
	}
	if d.Reference != "148" || d.DispatchID != 91 || d.SessionID != 7 {
		t.Errorf("dispatch = %+v", d)
	}
	var s Dispatch
	if err := json.Unmarshal([]byte(`{"type":"dispatch","dispatch_id":1,"reference":"212"}`), &s); err != nil || s.Reference != "212" {
		t.Errorf("string reference: %+v, %v", s, err)
	}
}

func TestAReviewDispatchCarriesItsPullRequest(t *testing.T) {
	raw := `{"type":"dispatch","dispatch_id":92,"session_id":8,"kind":"review","purpose":"reviewer","reference":1409,
	"pull_request":{"repo":"collies-ai/collie-agent","number":29,"head_sha":"0123456789abcdef0123456789abcdef01234567","former_repos":["old/name"]}}`
	var d Dispatch
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatal(err)
	}
	want := PullRequest{Repo: "collies-ai/collie-agent", Number: 29, HeadSHA: "0123456789abcdef0123456789abcdef01234567", FormerRepos: []string{"old/name"}}
	if d.PullRequest == nil || !reflect.DeepEqual(*d.PullRequest, want) {
		t.Errorf("pull_request = %+v", d.PullRequest)
	}
	// Without head_sha, and from an older collie without the field at all.
	var n Dispatch
	if err := json.Unmarshal([]byte(`{"purpose":"reviewer","pull_request":{"repo":"o/r","number":3}}`), &n); err != nil || n.PullRequest.HeadSHA != "" || n.PullRequest.Number != 3 {
		t.Errorf("no head_sha: %+v, %v", n.PullRequest, err)
	}
	var old Dispatch
	if err := json.Unmarshal([]byte(`{"purpose":"reviewer","reference":5}`), &old); err != nil || old.PullRequest != nil {
		t.Errorf("older collie: %+v, %v", old.PullRequest, err)
	}
}

func TestInventoryJSONShape(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	err := c.PutInventory(context.Background(), []InventoryRepo{
		{CodebaseID: 1, Path: "/code/collie", Source: "claude", Remote: "origin", Alternatives: []InventoryClone{
			{Path: "/code/fork", Source: "root", Remote: "upstream"},
		}},
		{CodebaseID: 2, Path: "/code/agent"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"repos":[{"codebase_id":1,"path":"/code/collie","source":"claude","remote":"origin","alternatives":[{"path":"/code/fork","source":"root","remote":"upstream"}]},{"codebase_id":2,"path":"/code/agent"}]}`
	if strings.TrimSpace(body) != want {
		t.Errorf("inventory body =\n%s\nwant\n%s", body, want)
	}
}

func TestHeartbeatReadsCodebasesVersion(t *testing.T) {
	for resp, want := range map[string]string{
		`{"bindings_version": 3, "codebases_version": 12}`:   "12",
		`{"bindings_version": 3, "codebases_version": null}`: "",
		`{"bindings_version": 3}`:                            "",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(resp)) }))
		got, err := NewClient(srv.URL, "tok", "test").Heartbeat(context.Background(), Heartbeat{})
		srv.Close()
		if err != nil || got.CodebasesVersion != want || got.BindingsVersion != "3" {
			t.Errorf("%s: %+v, %v", resp, got, err)
		}
	}
}

// The review an agent answered with travels with the finished event, as JSON; without one the field is left out.
func TestSessionFinishedSendsTheReview(t *testing.T) {
	var bodies []map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	review := json.RawMessage(`{"verdict":"approve","summary":"ok","reason":"","findings":[]}`)
	if err := c.SessionFinished(context.Background(), 7, "", 0, nil, review, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.SessionFinished(context.Background(), 8, "", 0, nil, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	if string(bodies[0]["review"]) != string(review) {
		t.Errorf("review sent = %s", bodies[0]["review"])
	}
	if _, ok := bodies[1]["review"]; ok {
		t.Error("a finished event without a review sent the field")
	}
}

// collie goal #189: why a session failed travels as reason on the finished event, cut to what collie takes; without
// one the field is left out (an older collie ignores it either way).
func TestSessionFinishedSendsTheReason(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	reason := "collie MCP unavailable in the session: needs auth"
	if err := c.SessionFinished(context.Background(), 7, "", 143, nil, nil, reason, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.SessionFinished(context.Background(), 8, "", 0, nil, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.SessionFinished(context.Background(), 9, "", 1, nil, nil, strings.Repeat("x", FinishedReasonMax+50), nil); err != nil {
		t.Fatal(err)
	}
	if bodies[0]["event"] != "finished" || bodies[0]["reason"] != reason {
		t.Errorf("finished with a reason sent %v", bodies[0])
	}
	if _, ok := bodies[1]["reason"]; ok {
		t.Error("a finished event without a reason sent the field")
	}
	if got, _ := bodies[2]["reason"].(string); len(got) != FinishedReasonMax {
		t.Errorf("long reason sent with %d bytes, want %d", len(got), FinishedReasonMax)
	}
}

func TestAReasonIsNeverCutInTheMiddleOfACharacter(t *testing.T) {
	for pad := range 4 {
		got := CutReason(strings.Repeat("x", pad) + strings.Repeat("語", FinishedReasonMax))
		if len(got) > FinishedReasonMax || len(got) < FinishedReasonMax-2 || !utf8.ValidString(got) {
			t.Errorf("cut to %d bytes, valid %v", len(got), utf8.ValidString(got))
		}
	}
}

// G286: an agent that could not log in travels as failure {kind, agent, message} on the finished event; without one the
// field is left out.
func TestSessionFinishedSendsTheFailure(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	f := &Failure{Kind: "auth", Agent: "codex", Message: strings.Repeat("y", FinishedReasonMax+5)}
	if err := c.SessionFinished(context.Background(), 7, "", 1, nil, nil, "", f); err != nil {
		t.Fatal(err)
	}
	if err := c.SessionFinished(context.Background(), 8, "", 0, nil, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	got, _ := bodies[0]["failure"].(map[string]any)
	if got["kind"] != "auth" || got["agent"] != "codex" || len(got["message"].(string)) != FinishedReasonMax {
		t.Errorf("finished with a failure sent %v", bodies[0])
	}
	if f.Message == "" || len(f.Message) != FinishedReasonMax+5 {
		t.Error("SessionFinished changed the caller's failure")
	}
	if _, ok := bodies[1]["failure"]; ok {
		t.Error("a finished event without a failure sent the field")
	}
}

func TestResumeEndpoints(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.URL.Path+" "+strings.TrimSpace(string(b)))
		switch r.URL.Path {
		case "/machine/v1/sessions/7/token/reissue":
			_, _ = w.Write([]byte(`{"session_id":7,"token":"cms_new","expires_at":"2026-11-26T20:00:00Z","mcp_url":"https://c.test/p/x/mcp"}`))
		case "/machine/v1/sessions/8/token/reissue":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"gone"}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	ctx := context.Background()
	r, err := c.ReissueSessionToken(ctx, 7)
	if err != nil || r.Token != "cms_new" || r.MCPURL != "https://c.test/p/x/mcp" || r.ExpiresAt.IsZero() {
		t.Fatalf("reissue = %+v, %v", r, err)
	}
	if _, err := c.ReissueSessionToken(ctx, 8); !errors.Is(err, ErrGone) {
		t.Errorf("reissue of a gone session: %v, want ErrGone", err)
	}
	_ = c.SessionSuspended(ctx, 7)
	_ = c.SessionResumed(ctx, 7, "https://claude.ai/code/session_x")
	_ = c.SessionResumeFailed(ctx, 7, strings.Repeat("r", 1200))
	want := []string{
		`/machine/v1/sessions/7/events {"event":"suspended"}`,
		`/machine/v1/sessions/7/events {"event":"resumed","session_url":"https://claude.ai/code/session_x"}`,
		`/machine/v1/sessions/7/events {"event":"resume_failed","reason":"` + strings.Repeat("r", 1000) + `"}`,
	}
	for i, w := range want {
		if got[i+2] != w {
			t.Errorf("event %d = %s\nwant %s", i, got[i+2], w)
		}
	}
}

func TestPostTranscriptAnswers(t *testing.T) {
	status, body := 0, ""
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/machine/v1/sessions/9/transcript" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	post := func(st int, b string) (int64, error) {
		status, body = st, b
		return c.PostTranscript(context.Background(), 9, 3, []map[string]any{{"v": 1, "type": "x"}})
	}

	if acked, err := post(200, `{"acked_seq":3}`); err != nil || acked != 3 || got["seq"] != 3.0 {
		t.Fatalf("200: %d %v %v", acked, err, got)
	}
	var gap *TranscriptGap
	if _, err := post(409, `{"error":"gap","acked_seq":1}`); !errors.As(err, &gap) || gap.Acked != 1 {
		t.Fatalf("409: %v", err)
	}
	for _, st := range []int{404, 410} {
		if _, err := post(st, `{"error":"gone"}`); !errors.Is(err, ErrGone) {
			t.Fatalf("%d: %v", st, err)
		}
	}
	for _, st := range []int{413, 422} {
		if _, err := post(st, `{}`); !errors.Is(err, ErrTranscriptRejected) {
			t.Fatalf("%d: %v", st, err)
		}
	}
	if _, err := post(503, ``); err == nil || errors.Is(err, ErrGone) || errors.Is(err, ErrTranscriptRejected) {
		t.Fatalf("503: %v", err)
	}
}

func TestHeartbeatReadsDoneSessionIDs(t *testing.T) {
	for resp, want := range map[string]string{
		`{"bindings_version": 3, "done_session_ids": [7, 9]}`: "[7 9]",
		`{"bindings_version": 3, "done_session_ids": []}`:     "[]",
		`{"bindings_version": 3}`:                             "[]", // an older collie: nothing is marked done
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(resp)) }))
		got, err := NewClient(srv.URL, "tok", "test").Heartbeat(context.Background(), Heartbeat{})
		srv.Close()
		if err != nil || fmt.Sprint(got.DoneSessionIDs) != want {
			t.Errorf("%s: %+v, %v", resp, got, err)
		}
	}
}

// stop_sessions in the heartbeat answer: the sessions collie asks to stop now, each with its task and reason; an
// older collie sends none, and done_session_ids is still read next to it.
func TestHeartbeatReadsStopSessions(t *testing.T) {
	for resp, want := range map[string]string{
		`{"bindings_version": 3, "done_session_ids": [2321], "stop_sessions": [{"session_id": 2321, "task_id": 2390, "reason": "CI failed on 14c9e34"}]}`: "[{2321 2390 CI failed on 14c9e34}] done [2321]",
		`{"bindings_version": 3, "stop_sessions": [{"session_id": 0, "reason": "x"}, {"session_id": 5, "task_id": 6}]}`:                                   "[{5 6 }] done []",
		`{"bindings_version": 3, "stop_sessions": []}`:     "[] done []",
		`{"bindings_version": 3, "done_session_ids": [7]}`: "[] done [7]", // an older collie
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(resp)) }))
		got, err := NewClient(srv.URL, "tok", "test").Heartbeat(context.Background(), Heartbeat{})
		srv.Close()
		if err != nil || fmt.Sprintf("%v done %v", got.StopSessions, got.DoneSessionIDs) != want {
			t.Errorf("%s: %+v, %v; want %s", resp, got, err, want)
		}
	}
}

// busy_sessions is always in the heartbeat body: each busy session's id and since, [] for none.
func TestHeartbeatSendsBusySessions(t *testing.T) {
	var bodies []map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		_, _ = w.Write([]byte(`{"bindings_version": 1}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	since := time.Date(2026, 12, 9, 14, 20, 46, 0, time.UTC)
	if _, err := c.Heartbeat(context.Background(), Heartbeat{BusySessions: []BusySession{{SessionID: 2238, Since: since}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Heartbeat(context.Background(), Heartbeat{}); err != nil {
		t.Fatal(err)
	}
	if got := string(bodies[0]["busy_sessions"]); got != `[{"session_id":2238,"since":"2026-12-09T14:20:46Z"}]` {
		t.Errorf("busy_sessions = %s", got)
	}
	if got := string(bodies[1]["busy_sessions"]); got != `[]` {
		t.Errorf("busy_sessions with none = %s, want []", got)
	}
}

// G286: agent_auth carries each checked agent's login state; it is left out until an agent was checked.
func TestHeartbeatSendsAgentAuth(t *testing.T) {
	var bodies []map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		_, _ = w.Write([]byte(`{"bindings_version": 1}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	at := time.Date(2026, 12, 9, 16, 21, 3, 0, time.UTC)
	auth := []AgentAuth{{Agent: "codex", Status: "failed", Message: "Your access token could not be refreshed", At: at}}
	if _, err := c.Heartbeat(context.Background(), Heartbeat{AgentAuth: auth}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Heartbeat(context.Background(), Heartbeat{}); err != nil {
		t.Fatal(err)
	}
	if got := string(bodies[0]["agent_auth"]); got != `[{"agent":"codex","status":"failed","message":"Your access token could not be refreshed","at":"2026-12-09T16:21:03Z"}]` {
		t.Errorf("agent_auth = %s", got)
	}
	if _, ok := bodies[1]["agent_auth"]; ok {
		t.Errorf("agent_auth sent with no agent checked: %s", bodies[1]["agent_auth"])
	}
}

// G289: agent_limits is always in the heartbeat body, [] for none, with resets_at in ISO 8601 UTC (null when unknown).
func TestHeartbeatSendsAgentLimits(t *testing.T) {
	var bodies []map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		_, _ = w.Write([]byte(`{"bindings_version": 1}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	at := time.Date(2026, 12, 9, 20, 53, 3, 0, time.UTC)
	resets := time.Date(2026, 12, 9, 22, 54, 4, 0, time.UTC)
	limits := []AgentLimit{{Agent: "codex", ResetsAt: &resets, Message: "You've hit your usage limit.", At: at}, {Agent: "claude", At: at}}
	if _, err := c.Heartbeat(context.Background(), Heartbeat{AgentLimits: limits}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Heartbeat(context.Background(), Heartbeat{}); err != nil {
		t.Fatal(err)
	}
	want := `[{"agent":"codex","resets_at":"2026-12-09T22:54:04Z","message":"You've hit your usage limit.","at":"2026-12-09T20:53:03Z"},{"agent":"claude","resets_at":null,"at":"2026-12-09T20:53:03Z"}]`
	if got := string(bodies[0]["agent_limits"]); got != want {
		t.Errorf("agent_limits = %s, want %s", got, want)
	}
	if got := string(bodies[1]["agent_limits"]); got != `[]` {
		t.Errorf("agent_limits with no limit = %s, want []", got)
	}
}

// A usage_limit failure carries resets_at in ISO 8601 UTC, and none when the agent did not tell it.
func TestSessionFinishedSendsTheUsageLimit(t *testing.T) {
	var failures []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&b)
		failures = append(failures, string(b["failure"]))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	resets := time.Date(2026, 12, 9, 22, 54, 4, 0, time.UTC)
	if err := c.SessionFinished(context.Background(), 7, "", 1, nil, nil, "", &Failure{Kind: "usage_limit", Agent: "codex", Message: "m", ResetsAt: &resets}); err != nil {
		t.Fatal(err)
	}
	if err := c.SessionFinished(context.Background(), 8, "", 1, nil, nil, "", &Failure{Kind: "usage_limit", Agent: "claude", Message: "m"}); err != nil {
		t.Fatal(err)
	}
	want := []string{`{"kind":"usage_limit","agent":"codex","message":"m","resets_at":"2026-12-09T22:54:04Z"}`, `{"kind":"usage_limit","agent":"claude","message":"m"}`}
	if !slices.Equal(failures, want) {
		t.Errorf("failures = %q, want %q", failures, want)
	}
}

// A coordinate dispatch names its goal and, when collie wants it resumed, the goal's agent session (G291).
func TestACoordinateDispatchCarriesItsGoalAndSessionToResume(t *testing.T) {
	raw := `{"type":"dispatch","dispatch_id":92,"session_id":8,"kind":"coordinate","purpose":"coordinator","reference":501,
	"payload":"collie coordinate #501","project":"collies","goal_id":291,"resume_agent_session":"0b6a7f9e-1111-4222-8333-944455556666"}`
	var d Dispatch
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatal(err)
	}
	if d.GoalID != 291 || d.ResumeAgentSession != "0b6a7f9e-1111-4222-8333-944455556666" {
		t.Errorf("dispatch = %+v", d)
	}
}

// A coordinator's started event says which agent session runs, whether it resumed and, when it could not, why; other
// sessions send none of it.
func TestSessionStartedSendsTheAgentSession(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	ctx := context.Background()
	if err := c.SessionStarted(ctx, 7, "", &AgentStart{AgentSessionID: "u1", Resumed: true}, "josebot-reviewer[bot]"); err != nil {
		t.Fatal(err)
	}
	if err := c.SessionStarted(ctx, 8, "", &AgentStart{AgentSessionID: "u2", ResumeError: "could not resume u1: gone"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.SessionStarted(ctx, 9, "https://claude.ai/code/session_x", nil, "jfromaniello"); err != nil {
		t.Fatal(err)
	}
	if b := bodies[0]; b["agent_session_id"] != "u1" || b["resumed"] != true || b["resume_error"] != nil || b["github_login"] != "josebot-reviewer[bot]" {
		t.Errorf("resumed started = %v", b)
	}
	if b := bodies[1]; b["agent_session_id"] != "u2" || b["resumed"] != false || b["resume_error"] != "could not resume u1: gone" || b["github_login"] != nil {
		t.Errorf("fresh started = %v", b)
	}
	if b := bodies[2]; b["session_url"] != "https://claude.ai/code/session_x" || b["agent_session_id"] != nil || b["resumed"] != nil || b["github_login"] != "jfromaniello" {
		t.Errorf("other started = %v", b)
	}
}

// The heartbeat says this poimo-agent runs the agent a dispatch names; the bindings carry agent_order, and a dispatch
// its agent; the ack and the finished event send the agent that started.
func TestDispatchAgentContract(t *testing.T) {
	bodies := map[string]map[string]json.RawMessage{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies[r.URL.Path] = b
		switch r.URL.Path {
		case "/machine/v1/bindings":
			_, _ = w.Write([]byte(`[{"runner_id":1,"purpose":"code","agents":{"code":"claude"},"agent_order":{"code":["claude","codex"]}}]`))
		case "/machine/v1/dispatches/5/ack":
			_, _ = w.Write([]byte(`{"session_id":7,"dispatch_id":5}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	ctx := context.Background()

	if _, err := c.Heartbeat(ctx, Heartbeat{Capabilities: CurrentCapabilities}); err != nil {
		t.Fatal(err)
	}
	if got := string(bodies["/machine/v1/heartbeat"]["capabilities"]); got != `{"dispatch_agent":true,"qa_browser":true}` {
		t.Errorf("capabilities = %s", got)
	}

	bs, err := c.Bindings(ctx)
	if err != nil || len(bs) != 1 || bs[0].Agents["code"] != "claude" || fmt.Sprint(bs[0].AgentOrder["code"]) != "[claude codex]" {
		t.Fatalf("bindings = %+v, %v", bs, err)
	}

	var d Dispatch
	if err := json.Unmarshal([]byte(`{"type":"dispatch","dispatch_id":5,"session_id":7,"agent":"codex"}`), &d); err != nil || d.Agent != "codex" {
		t.Fatalf("dispatch = %+v, %v", d, err)
	}

	if _, err := c.Ack(ctx, 5, true, "", "codex"); err != nil {
		t.Fatal(err)
	}
	if got := string(bodies["/machine/v1/dispatches/5/ack"]["agent"]); got != `"codex"` {
		t.Errorf("ack agent = %s", got)
	}
	if err := c.SessionFinished(ctx, 7, "codex", 0, nil, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := string(bodies["/machine/v1/sessions/7/events"]["agent"]); got != `"codex"` {
		t.Errorf("finished agent = %s", got)
	}
}

// permission_modes is always sent: [] when no binding is served.
func TestHeartbeatSendsPermissionModes(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		got = append(got, string(body["permission_modes"]))
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	for _, modes := range [][]PermissionMode{nil, {{RunnerID: 12, Mode: "full", From: "pin"}}} {
		if _, err := c.Heartbeat(context.Background(), Heartbeat{PermissionModes: modes}); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{`[]`, `[{"runner_id":12,"mode":"full","from":"pin"}]`}; !slices.Equal(got, want) {
		t.Errorf("permission_modes = %q, want %q", got, want)
	}
}

// allowed_agents is always sent: [] when no pin narrows anything, else one entry per binding × purpose.
func TestHeartbeatSendsAllowedAgents(t *testing.T) {
	var bodies []map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		_, _ = w.Write([]byte(`{"bindings_version": 1}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	if _, err := c.Heartbeat(context.Background(), Heartbeat{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Heartbeat(context.Background(), Heartbeat{AllowedAgents: []AllowedAgents{{RunnerID: 4, Purpose: "code", Agents: []string{"claude"}}}}); err != nil {
		t.Fatal(err)
	}
	if got := string(bodies[0]["allowed_agents"]); got != `[]` {
		t.Errorf("allowed_agents with no pin = %s, want []", got)
	}
	if got, want := string(bodies[1]["allowed_agents"]), `[{"runner_id":4,"purpose":"code","agents":["claude"]}]`; got != want {
		t.Errorf("allowed_agents = %s, want %s", got, want)
	}
}

// agent_usage is always sent with the contract's fields: [] when no state is known, windows [] when none.
func TestHeartbeatSendsAgentUsage(t *testing.T) {
	var bodies []map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		_, _ = w.Write([]byte(`{"bindings_version": 1}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	until := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	usage := []AgentUsage{
		{Agent: "claude", State: UsageOnCredit, Billing: BillingAPI, Windows: []UsageWindow{{Name: "seven_day", UsedPercent: 100, ResetsAt: &until}}, Until: &until, Source: UsageFromProbe, At: at},
		{Agent: "codex", State: UsagePlan, Billing: BillingSubscription, Source: UsageFromSession, At: at},
	}
	if _, err := c.Heartbeat(context.Background(), Heartbeat{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Heartbeat(context.Background(), Heartbeat{AgentUsage: usage}); err != nil {
		t.Fatal(err)
	}
	if got := string(bodies[0]["agent_usage"]); got != `[]` {
		t.Errorf("agent_usage with no state = %s, want []", got)
	}
	want := `[{"agent":"claude","state":"on_credit","billing":"api","windows":[{"name":"seven_day","used_percent":100,"resets_at":"2026-12-13T15:00:00Z"}],"until":"2026-12-13T15:00:00Z","source":"probe","at":"2026-12-13T10:00:00Z"},` +
		`{"agent":"codex","state":"plan","billing":"subscription","windows":[],"until":null,"source":"session","at":"2026-12-13T10:00:00Z"}]`
	if got := string(bodies[1]["agent_usage"]); got != want {
		t.Errorf("agent_usage = %s\nwant %s", got, want)
	}
	if usage[1].Windows != nil {
		t.Error("Heartbeat changed the caller's agent_usage")
	}
}

// agent_accounts is left out when nil (no salt yet: collie keeps its stored keys) and sent as [] when empty; the
// answer's account_key_salt and account_usage are decoded, dropping entries without an agent, key, state or time.
func TestHeartbeatAccountsAndPeerUsage(t *testing.T) {
	var bodies []map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		_, _ = w.Write([]byte(`{"bindings_version": 1, "account_key_salt": "abc123", "account_usage": [
			{"agent":"claude","account_key":"0123456789abcdef0123456789abcdef","state":"on_credit","billing":"api","windows":[{"name":"five_hour","used_percent":100,"resets_at":null}],"until":"2026-12-13T15:00:00Z","at":"2026-12-13T10:00:00Z"},
			{"agent":"codex","account_key":"","state":"plan","at":"2026-12-13T10:00:00Z"},
			{"agent":"codex","account_key":"0123456789abcdef0123456789abcdef","state":"plan"}]}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "test")
	no := false
	resp, err := c.Heartbeat(context.Background(), Heartbeat{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Heartbeat(context.Background(), Heartbeat{AgentAccounts: []AgentAccount{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Heartbeat(context.Background(), Heartbeat{AgentAccounts: []AgentAccount{
		{Agent: "claude", AccountKey: "0123456789abcdef0123456789abcdef", ExtraUsageEnabled: &no, BillingType: "stripe_subscription"},
		{Agent: "codex", AccountKey: "fedcba9876543210fedcba9876543210"}}}); err != nil {
		t.Fatal(err)
	}
	if v, ok := bodies[0]["agent_accounts"]; ok {
		t.Errorf("agent_accounts without a salt = %s, want it left out", v)
	}
	if got := string(bodies[1]["agent_accounts"]); got != `[]` {
		t.Errorf("empty agent_accounts = %s, want []", got)
	}
	want := `[{"agent":"claude","account_key":"0123456789abcdef0123456789abcdef","extra_usage_enabled":false,"billing_type":"stripe_subscription"},{"agent":"codex","account_key":"fedcba9876543210fedcba9876543210"}]`
	if got := string(bodies[2]["agent_accounts"]); got != want {
		t.Errorf("agent_accounts = %s\nwant %s", got, want)
	}
	if resp.AccountKeySalt != "abc123" {
		t.Errorf("salt = %q", resp.AccountKeySalt)
	}
	if len(resp.AccountUsage) != 1 {
		t.Fatalf("account_usage = %+v, want only the complete entry", resp.AccountUsage)
	}
	u := resp.AccountUsage[0]
	if u.Agent != "claude" || u.State != UsageOnCredit || u.Billing != BillingAPI || u.Until == nil || len(u.Windows) != 1 || u.Windows[0].UsedPercent != 100 ||
		!u.At.Equal(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("account_usage[0] = %+v", u)
	}
}

// A dispatch's transcript URL answers like the machine endpoint; it is posted to with no Authorization header, and a
// refused URL (401, 403) stops the shipper like a closed window instead of asking to pair again.
func TestTranscriptURLAnswers(t *testing.T) {
	status, body := 0, ""
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/transcripts/v1/cmt_x" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if a := r.Header.Get("Authorization"); a != "" {
			t.Errorf("Authorization: %q", a)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c := &TranscriptURL{URL: srv.URL + "/transcripts/v1/cmt_x", UserAgent: "test"}
	post := func(st int, b string) (int64, error) {
		status, body = st, b
		return c.PostTranscript(context.Background(), 0, 3, []map[string]any{{"v": 1, "type": "x"}})
	}

	if acked, err := post(200, `{"acked_seq":3}`); err != nil || acked != 3 || got["seq"] != 3.0 {
		t.Fatalf("200: %d %v %v", acked, err, got)
	}
	var gap *TranscriptGap
	if _, err := post(409, `{"error":"gap","acked_seq":1}`); !errors.As(err, &gap) || gap.Acked != 1 {
		t.Fatalf("409: %v", err)
	}
	for _, st := range []int{401, 403, 404, 410} {
		if _, err := post(st, `{"error":"gone"}`); !errors.Is(err, ErrGone) || errors.Is(err, ErrRevoked) {
			t.Fatalf("%d: %v", st, err)
		}
	}
	for _, st := range []int{413, 422} {
		if _, err := post(st, `{}`); !errors.Is(err, ErrTranscriptRejected) {
			t.Fatalf("%d: %v", st, err)
		}
	}
	if _, err := post(503, ``); err == nil || errors.Is(err, ErrGone) || errors.Is(err, ErrTranscriptRejected) {
		t.Fatalf("503: %v", err)
	}
	// An answer that echoes the request's path never carries the token into an error (errors are logged).
	for _, st := range []int{400, 404, 409, 410, 413, 500} {
		if _, err := post(st, `{"error":"not found: /transcripts/v1/cmt_x"}`); err == nil || strings.Contains(err.Error(), "cmt_x") {
			t.Fatalf("%d: %v", st, err)
		}
	}
	// A network error does not carry the URL (the credential) into the logs.
	down := &TranscriptURL{URL: "http://127.0.0.1:1/transcripts/v1/cmt_secretsecret"}
	if _, err := down.PostTranscript(context.Background(), 0, 1, nil); err == nil || strings.Contains(err.Error(), "cmt_secretsecret") {
		t.Fatalf("network error: %v", err)
	}
}
