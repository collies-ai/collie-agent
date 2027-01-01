package cli

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/config"
)

// collie-agent was renamed poimo-agent (goal 255): machines installed before keep working and move over by themselves.

func TestVersionAnswersToTheNameItRunsUnder(t *testing.T) {
	h := newHarness(t, "linux")
	// A collie-agent updater stages the release as .collie-agent.<random> and checks the word it prints.
	cases := []struct{ argv0, want string }{
		{"/usr/local/bin/poimo-agent", "poimo-agent "},
		{"/usr/local/bin/collie-agent", "collie-agent "},
		{"/home/ana/.local/bin/.collie-agent.12345678", "collie-agent "},
		{"poimo-agent", "poimo-agent "},
	}
	for _, c := range cases {
		h.app.Argv = []string{c.argv0, "version"}
		if code := h.run("version"); code != exitOK || !strings.HasPrefix(h.out.String(), c.want) {
			t.Errorf("%s version = %d %q, want prefix %q", c.argv0, code, h.out.String(), c.want)
		}
	}
}

func TestOldEnvironmentVariablesStillCount(t *testing.T) {
	h := newHarness(t, "linux")
	t.Setenv("COLLIE_AGENT_PROFILE", "work")
	if code := h.run("status"); code != exitOK || !strings.Contains(h.out.String(), "Profile:     work") {
		t.Fatalf("status = %d: %s%s", code, h.out, h.err)
	}
	t.Setenv("POIMO_AGENT_PROFILE", "home")
	if code := h.run("status"); code != exitOK || !strings.Contains(h.out.String(), "Profile:     home") {
		t.Errorf("POIMO_AGENT_PROFILE should win: %s", h.out)
	}
}

func TestAProfileCollieAgentMadeStaysWhereItIs(t *testing.T) {
	newHarness(t, "linux") // COLLIE_AGENT_CONFIG_DIR is the test's base
	base := os.Getenv("COLLIE_AGENT_CONFIG_DIR")
	legacy := filepath.Join(base, "collie-agent-work")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := config.Resolve("work")
	if err != nil || p.Dir != legacy {
		t.Errorf("work = %q, %v; want the collie-agent directory %q", p.Dir, err, legacy)
	}
	p, _ = config.Resolve("")
	if p.Dir != filepath.Join(base, "poimo-agent") {
		t.Errorf("a new profile = %q, want poimo-agent's", p.Dir)
	}
}

func TestMigrateBinaryRenamesAndLinksTheOldName(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "collie-agent")
	if err := os.WriteFile(old, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	got := migrateBinary(old, log.New(&logs, "", 0))
	if want := filepath.Join(dir, "poimo-agent"); got != want {
		t.Fatalf("migrateBinary = %q, want %q (%s)", got, want, logs.String())
	}
	if b, _ := os.ReadFile(got); string(b) != "binary" {
		t.Errorf("poimo-agent = %q", b)
	}
	if link, err := os.Readlink(old); err != nil || link != "poimo-agent" {
		t.Errorf("collie-agent link = %q, %v", link, err)
	}
	// Nothing to do the second time, nor for a binary already called poimo-agent.
	if again := migrateBinary(got, log.New(&logs, "", 0)); again != got {
		t.Errorf("again = %q", again)
	}
}

func TestMigrateBinaryLeavesAnExistingPoimoAgentAlone(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "collie-agent")
	_ = os.WriteFile(old, []byte("old"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "poimo-agent"), []byte("new"), 0o755)
	if got := migrateBinary(old, log.New(&bytes.Buffer{}, "", 0)); got != old {
		t.Errorf("migrateBinary = %q, want it untouched", got)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "poimo-agent")); string(b) != "new" {
		t.Errorf("poimo-agent was overwritten: %q", b)
	}
}

// oldUnit is a unit collie-agent installed for the harness's config folder.
func oldUnit(h *harness) string {
	return "[Service]\nExecStart=\"/usr/local/bin/collie-agent\" \"run\" \"--service\"\nEnvironment=\"COLLIE_AGENT_CONFIG_DIR=" + h.base + "\"\n"
}

func TestMigrateServiceOnSystemd(t *testing.T) {
	h := newHarness(t, "linux")
	p, _ := config.Resolve("")
	units := filepath.Join(h.home, ".config", "systemd", "user")
	_ = os.MkdirAll(units, 0o755)
	_ = os.WriteFile(filepath.Join(units, "collie-agent.service"), []byte(oldUnit(h)), 0o644)

	if !h.app.migrateService(p, "/usr/local/bin/poimo-agent", log.New(&bytes.Buffer{}, "", 0)) {
		t.Fatalf("migrateService = false; commands:\n%s", strings.Join(h.commands, "\n"))
	}
	unit, err := os.ReadFile(filepath.Join(units, "poimo-agent.service"))
	if err != nil || !strings.Contains(string(unit), `ExecStart="/usr/local/bin/poimo-agent" "run" "--service"`) {
		t.Errorf("new unit = %q, %v", unit, err)
	}
	if _, err := os.Stat(filepath.Join(units, "collie-agent.service")); !os.IsNotExist(err) {
		t.Errorf("the old unit is still there: %v", err)
	}
	cmds := strings.Join(h.commands, "\n")
	// The new unit is started before the old one is stopped, and the old one is removed before it is stopped.
	start := strings.Index(cmds, "systemctl --user restart poimo-agent.service")
	disable := strings.Index(cmds, "systemctl --user disable collie-agent.service")
	stop := strings.Index(cmds, "systemctl --user stop --no-block collie-agent.service")
	if start < 0 || disable < 0 || stop < 0 || start > disable || disable > stop {
		t.Errorf("commands in the wrong order:\n%s", cmds)
	}
	// Nothing left to move.
	if h.app.migrateService(p, "/usr/local/bin/poimo-agent", log.New(&bytes.Buffer{}, "", 0)) {
		t.Error("migrated twice")
	}
}

func TestMigrateServiceOnLaunchd(t *testing.T) {
	h := newHarness(t, "darwin")
	p, _ := config.Resolve("work")
	agents := filepath.Join(h.home, "Library", "LaunchAgents")
	_ = os.MkdirAll(agents, 0o755)
	old := filepath.Join(agents, "sh.collies.collie-agent-work.plist")
	_ = os.WriteFile(old, []byte("<plist/>"), 0o644)
	h.services.loaded["sh.collies.collie-agent-work"] = old

	if !h.app.migrateService(p, "/Users/ana/.local/bin/poimo-agent", log.New(&bytes.Buffer{}, "", 0)) {
		t.Fatalf("migrateService = false; commands:\n%s", strings.Join(h.commands, "\n"))
	}
	plist, err := os.ReadFile(filepath.Join(agents, "ai.poimo.poimo-agent-work.plist"))
	if err != nil || !strings.Contains(string(plist), "<string>/Users/ana/.local/bin/poimo-agent</string>") ||
		!strings.Contains(string(plist), "poimo-agent-work.log") {
		t.Errorf("new plist = %q, %v", plist, err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the old plist is still there: %v", err)
	}
	// The new job is loaded and then started (launchd may leave a loaded job waiting for a "speculative" spawn), both
	// before the old one is booted out.
	install, start, bootout := -1, -1, -1
	for i, c := range h.commands {
		switch {
		case c == "launchctl bootstrap gui/501 "+filepath.Join(agents, "ai.poimo.poimo-agent-work.plist") && install < 0:
			install = i
		case install >= 0 && (strings.HasPrefix(c, "launchctl bootstrap gui/501 "+filepath.Join(agents, "ai.poimo.poimo-agent-work.plist")) ||
			c == "launchctl kickstart gui/501/ai.poimo.poimo-agent-work"):
			start = i
		case c == "launchctl bootout gui/501/sh.collies.collie-agent-work":
			bootout = i
		}
	}
	if install < 0 || start < 0 || bootout < 0 || start > bootout {
		t.Errorf("commands in the wrong order:\n%s", strings.Join(h.commands, "\n"))
	}
}

func TestServiceCommandsReachTheOldServiceUntilItMoves(t *testing.T) {
	h := newHarness(t, "linux")
	units := filepath.Join(h.home, ".config", "systemd", "user")
	_ = os.MkdirAll(units, 0o755)
	_ = os.WriteFile(filepath.Join(units, "collie-agent.service"), []byte(oldUnit(h)), 0o644)
	h.commands = nil
	h.run("service", "stop")
	if got := strings.Join(h.commands, "\n"); !strings.Contains(got, "systemctl --user stop collie-agent.service") {
		t.Errorf("stop reached:\n%s", got)
	}
}

// Stopping the old unit from inside it kills its own systemctl too: on the nuc that error made the move remove the new
// unit after the old one's file was gone, which left no service at all. The new one must stay.
func TestMigrateServiceKeepsTheNewUnitWhenTheOldOneIsGoneButItsStopFailed(t *testing.T) {
	h := newHarness(t, "linux")
	p, _ := config.Resolve("")
	units := filepath.Join(h.home, ".config", "systemd", "user")
	_ = os.MkdirAll(units, 0o755)
	_ = os.WriteFile(filepath.Join(units, "collie-agent.service"), []byte(oldUnit(h)), 0o644)
	next := h.app.Commander
	h.app.Commander = func(name string, args ...string) (string, error) {
		out, err := next(name, args...)
		if strings.Join(args, " ") == "--user stop --no-block collie-agent.service" {
			return "", errors.New("signal: terminated")
		}
		return out, err
	}
	if !h.app.migrateService(p, "/usr/local/bin/poimo-agent", log.New(&bytes.Buffer{}, "", 0)) {
		t.Fatal("migrateService = false")
	}
	if _, err := os.Stat(filepath.Join(units, "poimo-agent.service")); err != nil {
		t.Errorf("the new unit was removed: %v", err)
	}
	for _, c := range h.commands {
		if strings.Contains(c, "disable --now poimo-agent.service") {
			t.Errorf("the new unit was disabled: %s", c)
		}
	}
}
