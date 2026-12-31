package secrets

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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

// fragile is a Secret Service with one item, whose parts can go away between two calls.
type fragile struct {
	mu     sync.Mutex // each call comes in a goroutine of its own
	fine   int        // how many more times the collection is there
	listed bool       // whether a search has the item
	vanish bool       // whether a call on the item, which finds nothing, takes it out of the searches
}

func (f *fragile) set(fine int, listed, vanish bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fine, f.listed, f.vanish = fine, listed, vanish
}

func (f *fragile) lose() *dbus.Error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed = !f.vanish
	return gone()
}

func gone() *dbus.Error { return dbus.NewError("org.freedesktop.DBus.Error.UnknownObject", nil) }

func (f *fragile) ReadAlias(string) (dbus.ObjectPath, *dbus.Error) { return "/c", nil }
func (f *fragile) OpenSession(string, dbus.Variant) (dbus.Variant, dbus.ObjectPath, *dbus.Error) {
	return dbus.MakeVariant([]byte{5}), "/s", nil
}
func (f *fragile) SearchItems(map[string]string) (open, locked []dbus.ObjectPath, _ *dbus.Error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listed {
		open = []dbus.ObjectPath{"/c/1"}
	}
	return open, nil, nil
}
func (f *fragile) Get(string, string) (dbus.Variant, *dbus.Error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fine--; f.fine < 0 {
		return dbus.Variant{}, gone()
	}
	return dbus.MakeVariant(false), nil
}

// fragileItem is its item.
type fragileItem struct{ *fragile }

func (i fragileItem) Delete() (dbus.ObjectPath, *dbus.Error)          { return "", i.lose() }
func (i fragileItem) GetSecret(dbus.ObjectPath) (secret, *dbus.Error) { return secret{}, i.lose() }

// Only an item that a search no longer has, in a keyring that is there, is a password that is not there.
func TestASecretServiceThatLosesAPartKeepsTheEntry(t *testing.T) {
	needKeyring(t)
	startBus(t)
	conn, err := dbus.Connect(os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	f := &fragile{}
	for _, e := range []error{
		conn.Export(f, secretsPath, strings.TrimSuffix(secretsService, ".")),
		conn.Export(f, "/c", "org.freedesktop.DBus.Properties"),
		conn.Export(fragileItem{f}, "/c/1", strings.TrimSuffix(secretsItem, ".")),
	} {
		if e != nil {
			t.Fatal(e)
		}
	}
	if r, err := conn.RequestName(secretsName, dbus.NameFlagDoNotQueue); err != nil || r != dbus.RequestNameReplyPrimaryOwner {
		t.Fatal(r, err)
	}
	ctx := context.Background()
	for name, c := range map[string]struct {
		fine   int
		listed bool
		vanish bool
		want   error
	}{
		"the collection, before the removal":  {1, true, false, ErrUnavailable},
		"the collection, during the search":   {2, false, false, ErrUnavailable},
		"the session or the item, but listed": {100, true, false, ErrUnavailable},
		"the collection and the item":         {2, true, true, ErrUnavailable},
		"only the item":                       {100, true, true, ErrNotFound},
		"an item deleted before":              {100, false, false, ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			s := Open(config.Profile{Name: config.DefaultProfile, Dir: filepath.Join(t.TempDir(), "p")})
			if err := s.save(index{Version: indexVersion, Backend: SecretService, Profile: "p", Entries: []Entry{{ID: "1", Kind: Login, Project: "shop", Account: "owner"}}}); err != nil {
				t.Fatal(err)
			}
			f.set(c.fine, c.listed, c.vanish)
			_, err := s.Remove(ctx, byID("1"))
			all, _ := s.Entries()
			if kept := c.want != ErrNotFound; kept != (len(all) == 1) || kept != errors.Is(err, c.want) || errors.Is(err, ErrNotFound) {
				t.Errorf("remove: %v, and the entries are %v", err, all)
			}
			f.set(c.fine-1, c.listed, c.vanish) // Get does not check first
			if _, err := s.Get(ctx, "1"); !errors.Is(err, c.want) {
				t.Errorf("get: %v", err)
			}
		})
	}
}

func TestSecretServiceErrors(t *testing.T) {
	for name, want := range map[string]error{
		"org.freedesktop.Secret.Error.IsLocked": ErrLocked, "org.freedesktop.Secret.Error.NoSuchObject": ErrUnavailable, "org.freedesktop.DBus.Error.UnknownObject": ErrUnavailable, "org.freedesktop.DBus.Error.AccessDenied": ErrDenied,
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
