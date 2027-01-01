package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/service"
)

// A self-update replaces only the binary: run --service brings the service's plist or unit up to the new version.

// installOutdatedPlist writes the plist `service install` wrote before ProcessType became Interactive.
func installOutdatedPlist(t *testing.T, h *harness) string {
	t.Helper()
	p, _ := config.Resolve("")
	m, _ := service.New(service.Options{GOOS: "darwin", Home: h.home, UID: 501, Profile: p})
	env, _ := envFrom(os.Getenv)
	doc, err := m.Render(service.Spec{Profile: p, Executable: "/usr/local/bin/poimo-agent", Env: env})
	if err != nil {
		t.Fatal(err)
	}
	doc = strings.Replace(doc, "<string>Interactive</string>", "<string>Standard</string>", 1)
	if err := os.MkdirAll(filepath.Dir(m.Path()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.Path(), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	h.services.loaded[m.Name()] = m.Path()
	return m.Path()
}

func TestRunServiceRefreshesAnOutdatedPlistAndStopsForTheRestart(t *testing.T) {
	h := newHarness(t, "darwin")
	path := installOutdatedPlist(t, h)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	h.app.Context = ctx
	var waited time.Duration
	h.app.RunSleep = func(_ context.Context, d time.Duration) error {
		waited = d
		stop() // launchd's SIGTERM, from the helper's bootout
		return context.Canceled
	}
	if code := h.run("run", "--service"); code != exitOK {
		t.Fatalf("run --service = %d: %s", code, h.err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "<string>Interactive</string>") {
		t.Errorf("plist not refreshed:\n%s", b)
	}
	if !strings.Contains(strings.Join(h.commands, "\n"), "launchctl kickstart gui/501/ai.poimo.poimo-agent.reload") {
		t.Errorf("the helper job was not started:\n%s", strings.Join(h.commands, "\n"))
	}
	if waited != serviceRefreshWait || !strings.Contains(h.err.String(), "restarting on it") {
		t.Errorf("waited %s; log:\n%s", waited, h.err)
	}
	if strings.Contains(h.err.String(), "not paired") {
		t.Error("the agent went on running instead of waiting for the restart")
	}

	// Current now: the next start goes straight on.
	h.commands = nil
	h.app.Context = context.Background()
	h.app.RunSleep = func(context.Context, time.Duration) error { t.Error("waited for a restart"); return nil }
	if code := h.run("run", "--service"); code != exitOK || len(h.commands) > 0 {
		t.Errorf("second run = %d, commands %v", code, h.commands)
	}
}

func TestRunServiceGoesOnWhenTheRestartDoesNotCome(t *testing.T) {
	h := newHarness(t, "darwin")
	installOutdatedPlist(t, h)
	if code := h.run("run", "--service"); code != exitOK {
		t.Fatalf("run --service = %d", code)
	}
	if log := h.err.String(); !strings.Contains(log, "running on as it is") || !strings.Contains(log, "not paired") {
		t.Errorf("log:\n%s", log)
	}
}

func TestRunServiceKeepsAPlistWhenAskedTo(t *testing.T) {
	h := newHarness(t, "darwin")
	path := installOutdatedPlist(t, h)
	t.Setenv("POIMO_AGENT_NO_SERVICE_REFRESH", "1")
	h.run("run", "--service")
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "<string>Standard</string>") || len(h.commands) > 0 {
		t.Errorf("plist touched or commands run: %v", h.commands)
	}
}

func TestRunWithoutServiceNeverRefreshes(t *testing.T) {
	h := newHarness(t, "darwin")
	path := installOutdatedPlist(t, h)
	h.run("run")
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "<string>Standard</string>") {
		t.Error("a run outside the service rewrote the plist")
	}
}
