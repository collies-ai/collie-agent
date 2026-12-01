package session

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// transcriptAdapter is Claude with the transcripts the test says exist.
type transcriptAdapter struct {
	Claude
	transcripts []string
}

func (a transcriptAdapter) HasTranscript(id string) bool { return slices.Contains(a.transcripts, id) }

func TestNonResumableListsTheSessionsARestartWouldDrop(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{Dir: dir, Adapters: map[string]Adapter{"claude": transcriptAdapter{transcripts: []string{"uuid-1", "uuid-2", "uuid-5"}}},
		LookPath: func(string) (string, error) { return "/usr/bin/claude", nil }}
	write := func(id int64, purpose, agentSession string) {
		d := filepath.Join(dir, strconv.FormatInt(id, 10))
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		err := updateMeta(d, func(r *worktreeMeta) {
			*r = worktreeMeta{Repo: "/r", Worktree: "/r/wt", Branch: "collie/session-" + strconv.FormatInt(id, 10), SessionID: id,
				Dispatch: &machine.Dispatch{Purpose: purpose}, Agent: "claude", AgentSession: agentSession}
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	write(1, "code", "uuid-1")        // resumable
	write(2, "coordinator", "uuid-2") // coordinator: never resumed
	write(3, "code", "")              // the agent has no session id yet
	write(4, "code", "uuid-4")        // no transcript on disk yet
	write(5, "reviewer", "uuid-5")    // resumable
	// 6: running but its record is not written yet
	m.running = map[int64]bool{1: true, 2: true, 3: true, 4: true, 5: false, 6: true}
	if got := m.NonResumable(); !slices.Equal(got, []int64{2, 3, 4, 6}) {
		t.Errorf("NonResumable = %v, want [2 3 4 6]", got)
	}
	m.running = map[int64]bool{1: true, 5: false}
	if got := m.NonResumable(); len(got) != 0 {
		t.Errorf("NonResumable = %v, want none", got)
	}
}
