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
	if n := strings.Count(buf.String(), "remote_control: they apply after a restart (collie-agent service restart)"); n != 1 {
		t.Errorf("restart hint logged %d times, want once: %q", n, buf.String())
	}
}
