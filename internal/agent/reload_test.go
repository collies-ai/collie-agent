package agent

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/config"
)

// remote_control is wired into the sessions at start: a change while running keeps the start value and logs the
// restart hint once.
func TestRemoteControlChangeAppliesAfterARestart(t *testing.T) {
	var buf bytes.Buffer
	r := &Runner{Log: log.New(&buf, "", 0), Settings: &config.Settings{MaxConcurrency: 2}}
	r.ReloadSettings = func() (*config.Settings, error) {
		return &config.Settings{MaxConcurrency: 2, RemoteControl: true}, nil
	}
	r.reloadSettings()
	r.reloadSettings()
	if r.settings().RemoteControl {
		t.Error("remote_control changed while running, want the start value (off)")
	}
	if n := strings.Count(buf.String(), "remote_control: they apply after a restart (poimo-agent service restart)"); n != 1 {
		t.Errorf("restart hint logged %d times, want once: %q", n, buf.String())
	}
}

// repo_setup is wired into the sessions at start too: turning it on while running does nothing before a restart, and
// the log says so.
func TestRepoSetupChangeAppliesAfterARestart(t *testing.T) {
	var buf bytes.Buffer
	r := &Runner{Log: log.New(&buf, "", 0), Settings: &config.Settings{}}
	r.ReloadSettings = func() (*config.Settings, error) {
		return &config.Settings{RepoSetup: config.RepoSetup{Repos: []string{"collies-ai/collie"}}}, nil
	}
	r.reloadSettings()
	r.reloadSettings()
	if !r.settings().RepoSetup.IsZero() {
		t.Error("repo_setup changed while running, want the start value (off)")
	}
	if n := strings.Count(buf.String(), "repo_setup"); n != 1 || !strings.Contains(buf.String(), "they apply after a restart") {
		t.Errorf("restart hint logged %d times, want once: %q", n, buf.String())
	}
}
