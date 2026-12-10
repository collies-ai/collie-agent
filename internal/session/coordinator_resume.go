package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/transcript"
)

// CoordinatorSessionsFile is the allow-list of the agent sessions poimo-agent started for coordinator runs, in the
// profile's config dir.
const CoordinatorSessionsFile = "coordinator-sessions.json"

// coordinatorSessionsKeep is how long an allow-list entry is kept after its session last ran: Claude Code deletes a
// transcript after cleanupPeriodDays (30 by default), so an older one could not be resumed anyway.
const coordinatorSessionsKeep = 30 * 24 * time.Hour

// CoordinatorSession is one allow-list entry: the project and goal a coordinator agent session ran for, and when it
// last started.
type CoordinatorSession struct {
	Project   string    `json:"project"`
	GoalID    int64     `json:"goal_id"`
	CreatedAt time.Time `json:"created_at"`
}

// CoordinatorSessions is the allow-list (CoordinatorSessionsFile) of the agent sessions a coordinator may resume,
// keyed by agent session id. poimo-agent writes an entry whenever a coordinator session starts, and resumes an id
// collie sends only when it is there for the same project and goal: an id it did not start itself, such as one of
// the person's own Claude sessions, never gets collie's MCP.
type CoordinatorSessions struct {
	Path string

	mu sync.Mutex
}

// Allowed says whether id is a coordinator session poimo-agent started for this project and goal.
func (c *CoordinatorSessions) Allowed(id, project string, goalID int64) bool {
	if c == nil || id == "" || goalID == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.load()[id]
	return ok && e.Project == project && e.GoalID == goalID
}

// Add records that id started (or resumed) as the coordinator session of this project and goal, and drops the
// entries too old to be resumed.
func (c *CoordinatorSessions) Add(id, project string, goalID int64, now time.Time) error {
	if c == nil || id == "" || goalID == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	all := c.load()
	for k, e := range all {
		if now.Sub(e.CreatedAt) > coordinatorSessionsKeep {
			delete(all, k)
		}
	}
	all[id] = CoordinatorSession{Project: project, GoalID: goalID, CreatedAt: now.UTC()}
	b, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.Path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.Path), ".coordinator-sessions-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), c.Path)
}

// load reads the file; a missing or unreadable one is an empty allow-list (nothing is resumed).
func (c *CoordinatorSessions) load() map[string]CoordinatorSession {
	all := map[string]CoordinatorSession{}
	b, err := os.ReadFile(c.Path)
	if err != nil {
		return all
	}
	if json.Unmarshal(b, &all) != nil || all == nil {
		return map[string]CoordinatorSession{}
	}
	return all
}

// coordinatorSessions is the manager's allow-list: CoordinatorSessions, or the file next to its sessions dir.
func (m *Manager) coordinatorSessions() *CoordinatorSessions {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.CoordinatorSessions == nil {
		m.CoordinatorSessions = &CoordinatorSessions{Path: filepath.Join(filepath.Dir(m.Dir), CoordinatorSessionsFile)}
	}
	return m.CoordinatorSessions
}

// holdAgentSession takes the in-process lock on an agent session id: false when another running session holds it.
func (m *Manager) holdAgentSession(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.agentSessions == nil {
		m.agentSessions = map[string]bool{}
	}
	if m.agentSessions[id] {
		return false
	}
	m.agentSessions[id] = true
	return true
}

func (m *Manager) releaseAgentSession(id string) {
	m.mu.Lock()
	delete(m.agentSessions, id)
	m.mu.Unlock()
}

// resumesCoordinator says whether a coordinator session of this agent can resume the agent session collie names: only
// Claude Code's (Codex coordinators start fresh).
func resumesCoordinator(s dispatch.Session) bool {
	return s.Dispatch.Purpose == "coordinator" && s.Agent == "claude"
}

var errNotAllowListed = errors.New("not a coordinator session this machine started for this goal")

// coordinatorResume decides whether a coordinator session resumes the agent session collie sent
// (Dispatch.ResumeAgentSession): it must be in the allow-list for the same project and goal, the agent must still
// have its transcript, and no other running session may hold it. It returns the id to resume, held (release it with
// releaseAgentSession), or "" and why it starts fresh instead ("" too when collie sent none).
func (m *Manager) coordinatorResume(s dispatch.Session, a Adapter) (string, string) {
	id := s.Dispatch.ResumeAgentSession
	if id == "" || !resumesCoordinator(s) {
		return "", ""
	}
	if !m.coordinatorSessions().Allowed(id, s.Dispatch.Project, s.Dispatch.GoalID) {
		return "", errNotAllowListed.Error()
	}
	if !a.HasTranscript(id) {
		return "", "the agent no longer has this session's transcript"
	}
	if !m.holdAgentSession(id) {
		return "", "another running session holds this agent session"
	}
	return id, ""
}

// coordinatorLaunch is how execute starts a coordinator session that may resume the goal's agent session: Resume is
// the id to resume (held); otherwise it starts fresh, and ResumeError says why when collie had named one. A retry
// (Retry) is the fresh launch after a resume failed before its first turn: it reuses that attempt's transcript
// shipper and skips session_setup, which already ran.
type coordinatorLaunch struct {
	Resume      string
	ResumeError string
	Retry       bool
	ship        *transcript.Shipper
}

// resumeFailedError is the resume_error of a fresh session started because the agent could not resume the one
// collie named.
func resumeFailedError(id, why string) string {
	return fmt.Sprintf("could not resume %s: %s", id, why)
}
