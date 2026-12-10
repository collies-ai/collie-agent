package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// goalCoordinator is a coordinator session for goal 291 that asks to resume agent session resumeID ("" for none).
func goalCoordinator(id int64, agent, resumeID string) dispatch.Session {
	s := coordinatorSession(id, agent)
	s.Dispatch.GoalID = 291
	s.Dispatch.ResumeAgentSession = resumeID
	return s
}

// lastStart is the agent session of the last started event, failing the test when there is none.
func lastStart(t *testing.T, api *fakeAPI) machine.AgentStart {
	t.Helper()
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.agentStarts) == 0 || api.agentStarts[len(api.agentStarts)-1] == nil {
		t.Fatalf("no started event with an agent session: %v", api.agentStarts)
	}
	return *api.agentStarts[len(api.agentStarts)-1]
}

// launches are the first two arguments of every claude launch so far: "--session-id <id>" or "--resume <id>".
func launches(t *testing.T, out string) []string {
	t.Helper()
	var l []string
	for _, line := range strings.Split(read(t, filepath.Join(out, "claude", "launches")), "\n") {
		if !strings.HasPrefix(line, "--help") { // the probe of its permission modes
			l = append(l, line)
		}
	}
	return l
}

// firstRun runs goal 291's first coordinator session and returns its agent session id.
func firstRun(t *testing.T, m *Manager, api *fakeAPI) string {
	t.Helper()
	run(t, m, goalCoordinator(80, "claude", ""))
	st := lastStart(t, api)
	if st.AgentSessionID == "" || st.Resumed || st.ResumeError != "" {
		t.Fatalf("first run started %+v, want a fresh agent session", st)
	}
	return st.AgentSessionID
}

// The goal's next run resumes the agent session its first run started, from a new session dir (the first one is
// gone), and tells collie so.
func TestACoordinatorResumesTheGoalsAgentSession(t *testing.T) {
	m, api, _, out := env(t)
	first := firstRun(t, m, api)
	if _, err := os.Stat(filepath.Join(m.Dir, "80")); !os.IsNotExist(err) {
		t.Fatal("the first run's session dir was not removed")
	}

	run(t, m, goalCoordinator(81, "claude", first))
	got := launches(t, out)
	if len(got) != 2 || got[1] != "--resume "+first {
		t.Fatalf("launches %q, want the second to be --resume %s", got, first)
	}
	args := strings.Split(read(t, filepath.Join(out, "claude", "args")), "\n")
	if strings.Contains(strings.Join(args, " "), "--fork-session") || argAfter(args, "--session-id") != "" {
		t.Errorf("a resume forks or names a new session: %q", args)
	}
	// The tool-results rule still names the same session.
	if allowed := argAfter(args, "--allowedTools"); !strings.Contains(allowed, "/"+first+"/tool-results/") {
		t.Errorf("--allowedTools %q does not name %s", allowed, first)
	}
	if got := read(t, filepath.Join(out, "claude", "pwd")); got != ScratchPath(filepath.Join(m.Dir, "81")) {
		t.Errorf("resumed in %s, want the new session's scratch dir", got)
	}
	if st := lastStart(t, api); st != (machine.AgentStart{AgentSessionID: first, Resumed: true}) {
		t.Errorf("started %+v, want resumed %s", st, first)
	}
	started, finished := api.snapshot()
	if len(started) != 2 || len(finished) != 2 || finished[1] != 0 {
		t.Errorf("started %q, finished %v", started, finished)
	}
	api.mu.Lock()
	u := api.usage[1]
	api.mu.Unlock()
	if u == nil || u.SessionID != first || u.OutputTokens != 780 {
		t.Errorf("usage %+v, want only this run's result for %s", u, first)
	}
}

// Only a session this machine started for the same project and goal is resumed: any other id collie names (one of
// the person's own Claude sessions, another goal's) starts fresh, with the reason.
func TestACoordinatorResumesOnlyAllowListedSessions(t *testing.T) {
	m, api, _, out := env(t)
	first := firstRun(t, m, api)

	// A session of the person's own, with a transcript, that poimo-agent never started.
	own := "11111111-2222-4333-8444-555555555555"
	dir := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "-home-me-work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, own+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherGoal := goalCoordinator(82, "claude", first)
	otherGoal.Dispatch.GoalID = 292
	otherProject := goalCoordinator(83, "claude", first)
	otherProject.Dispatch.Project = "abasto"

	for i, s := range []dispatch.Session{goalCoordinator(81, "claude", own), otherGoal, otherProject} {
		run(t, m, s)
		got := launches(t, out)
		if l := got[len(got)-1]; !strings.HasPrefix(l, "--session-id ") || strings.Contains(l, own) || strings.Contains(l, first) {
			t.Errorf("case %d launched %q, want a fresh session", i, l)
		}
		st := lastStart(t, api)
		if st.Resumed || !strings.Contains(st.ResumeError, errNotAllowListed.Error()) {
			t.Errorf("case %d started %+v, want fresh with the allow-list reason", i, st)
		}
	}
}

// A session another running coordinator holds is not resumed twice at once, nor one whose transcript is gone.
func TestACoordinatorStartsFreshWhenTheSessionIsBusyOrGone(t *testing.T) {
	m, api, _, out := env(t)
	first := firstRun(t, m, api)

	if !m.holdAgentSession(first) {
		t.Fatal("the first run still holds its agent session")
	}
	run(t, m, goalCoordinator(81, "claude", first))
	if l := launches(t, out)[1]; strings.Contains(l, first) {
		t.Errorf("a busy session was launched: %q", l)
	}
	if st := lastStart(t, api); st.Resumed || !strings.Contains(st.ResumeError, "another running session") {
		t.Errorf("started %+v, want fresh because it is busy", st)
	}
	m.releaseAgentSession(first)

	transcripts, _ := filepath.Glob(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "*", first+".jsonl"))
	for _, p := range transcripts {
		_ = os.Remove(p)
	}
	run(t, m, goalCoordinator(82, "claude", first))
	if l := launches(t, out)[2]; strings.Contains(l, first) {
		t.Errorf("a session without a transcript was launched: %q", l)
	}
	if st := lastStart(t, api); st.Resumed || !strings.Contains(st.ResumeError, "transcript") {
		t.Errorf("started %+v, want fresh because the transcript is gone", st)
	}
}

// A resume that fails before its first turn is launched once more, fresh, in the same collie session: one started
// event (the fresh session, with why), one finished with its usage.
func TestAFailedResumeRelaunchesFreshOnce(t *testing.T) {
	m, api, _, out := env(t)
	first := firstRun(t, m, api)

	t.Setenv("FAKE_NO_CONVERSATION", "1")
	run(t, m, goalCoordinator(81, "claude", first))
	got := launches(t, out)
	if len(got) != 3 || got[1] != "--resume "+first || !strings.HasPrefix(got[2], "--session-id ") || strings.Contains(got[2], first) {
		t.Fatalf("launches %q, want --resume %s then a new --session-id", got, first)
	}
	fresh := strings.TrimPrefix(got[2], "--session-id ")
	api.mu.Lock()
	starts := append([]*machine.AgentStart(nil), api.agentStarts...)
	finished := append([]int(nil), api.finished...)
	u := api.usage[len(api.usage)-1]
	api.mu.Unlock()
	if len(starts) != 2 || starts[1] == nil || starts[1].AgentSessionID != fresh || starts[1].Resumed ||
		!strings.Contains(starts[1].ResumeError, "No conversation found with session ID") {
		t.Errorf("started events %+v, want one for the fresh session %s with the resume error", starts, fresh)
	}
	if len(finished) != 2 || finished[1] != 0 {
		t.Errorf("finished %v, want the fresh run's exit code 0", finished)
	}
	if u == nil || u.SessionID != fresh || u.OutputTokens != 780 {
		t.Errorf("usage %+v, want the fresh run's", u)
	}
	// The fresh session is the goal's now: the next run may resume it.
	if !m.coordinatorSessions().Allowed(fresh, "collies", 291) {
		t.Error("the fresh session is not in the allow-list")
	}
}

// A resumed session ships only what this run adds to the transcript: the earlier runs went with their own sessions.
func TestAResumedCoordinatorShipsOnlyItsOwnTranscript(t *testing.T) {
	m, api, _, _ := env(t)
	first := firstRun(t, m, api)

	sapi := &shippingAPI{fakeAPI: api}
	m.API = sapi
	run(t, m, goalCoordinator(81, "claude", first))
	if st := lastStart(t, api); !st.Resumed {
		t.Fatalf("started %+v, want resumed", st)
	}
	sapi.mu.Lock()
	defer sapi.mu.Unlock()
	var got []string
	for _, e := range sapi.events {
		switch e["type"] {
		case "lifecycle":
			got = append(got, "lifecycle:"+e["state"].(string))
		case "user_message":
			got = append(got, e["text"].(string))
		}
	}
	want := "lifecycle:started|run in " + ScratchPath(filepath.Join(m.Dir, "81")) + " token [REDACTED]|lifecycle:finished"
	if strings.Join(got, "|") != want {
		t.Errorf("shipped %q, want %s", got, want)
	}
}

// Codex coordinators start fresh and send no agent session in their started event.
func TestACodexCoordinatorIsNeverResumed(t *testing.T) {
	m, api, _, out := env(t)
	first := firstRun(t, m, api)
	run(t, m, goalCoordinator(81, "codex", first))
	if strings.Contains(read(t, filepath.Join(out, "codex", "args")), first) {
		t.Error("codex got the claude session id")
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if a := api.agentStarts[len(api.agentStarts)-1]; a != nil {
		t.Errorf("codex started with agent session %+v", a)
	}
}

func TestCoordinatorSessionsAllowList(t *testing.T) {
	c := &CoordinatorSessions{Path: filepath.Join(t.TempDir(), "cfg", CoordinatorSessionsFile)}
	now := time.Now()
	if c.Allowed("a", "p", 1) {
		t.Error("an empty allow-list allows a session")
	}
	if err := c.Add("old", "p", 1, now.Add(-31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := c.Add("a", "p", 1, now); err != nil {
		t.Fatal(err)
	}
	if err := c.Add("nogoal", "p", 0, now); err != nil {
		t.Fatal(err)
	}
	switch {
	case !c.Allowed("a", "p", 1):
		t.Error("its own session is not allowed")
	case c.Allowed("a", "p", 2), c.Allowed("a", "q", 1), c.Allowed("b", "p", 1), c.Allowed("nogoal", "p", 0):
		t.Error("another goal, project or session is allowed")
	case c.Allowed("old", "p", 1):
		t.Error("an entry older than Claude keeps transcripts was kept")
	}
	fi, err := os.Stat(c.Path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("allow-list file %v, %v; want 0600", fi, err)
	}
}

func TestClaudeObservesAResumeThatFoundNoSession(t *testing.T) {
	var o Observed
	Claude{}.Observe("No conversation found with session ID: x", &o)
	if o.NoTurn == "" {
		t.Error("the plain message was not noticed")
	}
	o = Observed{}
	Claude{}.Observe(`{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":0,"session_id":"x","usage":{"output_tokens":0},"errors":["boom"]}`, &o)
	if o.NoTurn != "boom" || o.Usage == nil {
		t.Errorf("observed %+v, want NoTurn boom with usage", o)
	}
	o = Observed{}
	Claude{}.Observe(`{"type":"result","subtype":"success","is_error":false,"num_turns":3,"session_id":"x","usage":{"output_tokens":5}}`, &o)
	Claude{}.Observe(`{"type":"system","subtype":"init","session_id":"x","mcp_servers":[{"name":"collie_agent","status":"connected"}]}`, &o)
	if o.NoTurn != "" || !o.Initialized {
		t.Errorf("observed %+v, want an initialized session with turns", o)
	}
}
