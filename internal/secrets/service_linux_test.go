package secrets

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/godbus/dbus/v5"
)

// needKeyring skips where gnome-keyring is not installed, but in CI (POIMO_TEST_SECRET_SERVICE=1), where it must be.
func needKeyring(t *testing.T) {
	t.Helper()
	for _, name := range []string{"dbus-daemon", "gnome-keyring-daemon"} {
		if _, err := exec.LookPath(name); err != nil {
			if os.Getenv("POIMO_TEST_SECRET_SERVICE") != "" {
				t.Fatal(err)
			}
			t.Skip(err)
		}
	}
}

// startBus is a message bus of its own, on which nothing starts by itself.
func startBus(t *testing.T) {
	t.Helper()
	dir, err := os.MkdirTemp("", "bus") // short: a socket's path has a limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	conf := filepath.Join(dir, "bus.conf")
	_ = os.WriteFile(conf, []byte(`<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN" "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig><type>session</type><listen>unix:path=`+dir+`/s</listen><auth>EXTERNAL</auth>
<policy context="default"><allow send_destination="*" eavesdrop="true"/><allow eavesdrop="true"/><allow own="*"/></policy></busconfig>`), 0o600)
	cmd := exec.Command("dbus-daemon", "--config-file="+conf, "--nofork", "--print-address")
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	address, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal("the bus did not start")
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", strings.TrimSpace(address))
}

// startKeyring runs gnome-keyring in home, unlocked with a password or as a restart leaves it, and returns how to end it.
func startKeyring(t *testing.T, home string, unlock bool) (stop func()) {
	t.Helper()
	args := []string{"--foreground", "--components=secrets", "--control-directory=" + filepath.Join(home, "control")}
	if unlock {
		args = append(args, "--unlock")
	}
	cmd := exec.Command("gnome-keyring-daemon", args...)
	cmd.Env = append(os.Environ(), "HOME="+home, "XDG_DATA_HOME="+filepath.Join(home, "data"), "XDG_RUNTIME_DIR="+home)
	cmd.Stdin = strings.NewReader("throwaway")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop = func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
	conn, err := dbus.Connect(os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var alias dbus.ObjectPath
		err := conn.Object(secretsName, secretsPath).Call(secretsService+"ReadAlias", dbus.FlagNoAutoStart, "default").Store(&alias)
		if err == nil && (alias != noPath || !unlock) {
			return stop
		}
		if time.Now().After(end) {
			stop()
			t.Fatalf("gnome-keyring did not start: %v", err)
		}
	}
}

func nativeRig(t *testing.T) rig {
	needKeyring(t)
	startBus(t)
	home := t.TempDir()
	_ = os.MkdirAll(filepath.Join(home, "data", "keyrings"), 0o700)
	stop := startKeyring(t, home, true)
	t.Cleanup(func() { stop() })
	return rig{
		name: SecretService,
		// Restarted and not unlocked: a search then finds nothing, not even that there is something locked.
		lock:   func(t *testing.T) { stop(); stop = startKeyring(t, home, false) },
		unlock: func(t *testing.T) { stop(); stop = startKeyring(t, home, true) },
		gone:   func(t *testing.T) { stop() },
	}
}

func TestTheFirstUseOfASecretService(t *testing.T) {
	needKeyring(t)
	ctx := context.Background()
	open := func() *Store {
		return Open(config.Profile{Name: config.DefaultProfile, Dir: filepath.Join(t.TempDir(), "p")})
	}
	startBus(t)
	if chosen, err := open().Prepare(ctx); chosen != File || err != nil {
		t.Errorf("a bus with no service: %q, %v", chosen, err)
	}
	stop := startKeyring(t, t.TempDir(), false)
	if chosen, err := open().Prepare(ctx); chosen != "" || !errors.Is(err, ErrNotChosen) || !strings.Contains(err.Error(), "never set up") {
		t.Errorf("one that was never set up: %q, %v", chosen, err)
	}
	stop()
	home := t.TempDir()
	stop = startKeyring(t, home, true)
	if chosen, err := open().Prepare(ctx); chosen != SecretService || err != nil {
		t.Errorf("one that works: %q, %v", chosen, err)
	}
	stop()
	stop = startKeyring(t, home, false)
	defer stop()
	if chosen, err := open().Prepare(ctx); chosen != "" || !errors.Is(err, ErrNotChosen) || !strings.Contains(err.Error(), "is locked") {
		t.Errorf("a locked one: %q, %v", chosen, err)
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(home, "no-bus"))
	if chosen, err := open().Prepare(ctx); chosen != "" || !errors.Is(err, ErrNotChosen) {
		t.Errorf("a bus that does not answer: %q, %v", chosen, err)
	}
}

func TestSecretServiceErrors(t *testing.T) {
	for name, want := range map[string]error{
		"org.freedesktop.Secret.Error.IsLocked": ErrLocked, "org.freedesktop.Secret.Error.NoSuchObject": ErrNotFound, "org.freedesktop.DBus.Error.AccessDenied": ErrDenied,
		"org.freedesktop.DBus.Error.ServiceUnknown": ErrUnavailable, "org.freedesktop.DBus.Error.NoReply": ErrUnavailable,
	} {
		if err := serviceProblem(dbus.Error{Name: name}); !errors.Is(err, want) {
			t.Errorf("%s is %v", name, err)
		}
	}
	if err := serviceProblem(context.DeadlineExceeded); !errors.Is(err, ErrUnavailable) {
		t.Errorf("no answer in time is %v", err)
	}
}
