package secrets

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/config"
)

// nativeRig is a login keychain of its own, in a home folder of its own: the person's is not touched, nor their list of
// keychains.
func nativeRig(t *testing.T) rig {
	home := t.TempDir()
	// With another name behind a link: macOS unlocks one that is named login only with the person's own password.
	path := filepath.Join(home, "Library", "Keychains", "throwaway.keychain-db")
	for _, dir := range []string{"Keychains", "Preferences"} {
		_ = os.MkdirAll(filepath.Join(home, "Library", dir), 0o700)
	}
	t.Setenv("HOME", home)
	if err := os.Symlink(path, filepath.Join(filepath.Dir(path), "login.keychain-db")); err != nil {
		t.Fatal(err)
	}
	security := func(t *testing.T, args ...string) {
		t.Helper()
		if out, err := exec.Command("/usr/bin/security", append(args, path)...).CombinedOutput(); err != nil {
			t.Fatalf("security %s: %v: %s", args[0], err, out)
		}
	}
	security(t, "create-keychain", "-p", "throwaway")
	security(t, "set-keychain-settings") // no locking by time
	return rig{
		name:   Keychain,
		lock:   func(t *testing.T) { security(t, "lock-keychain") },
		unlock: func(t *testing.T) { security(t, "unlock-keychain", "-p", "throwaway") },
		gone:   func(t *testing.T) { _ = os.Remove(path) },
		// Another build: this binary with another signature.
		deny: func(t *testing.T, s *Store, id string) error {
			other := filepath.Join(t.TempDir(), "other-build")
			if out, err := exec.Command("/bin/cp", os.Args[0], other).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if out, err := exec.Command("/usr/bin/codesign", "-f", "-s", "-", "-i", "another-build", other).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			cmd := exec.Command(other)
			cmd.Env = append(os.Environ(), changeEnv+"="+s.profile.Dir)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatal("another build changed the entry")
			}
			// Denied in words: the error itself is in the other process.
			denied := keychain{}.problem(secAuthFailed)
			if !strings.Contains(string(out), denied.Error()) {
				return errors.New(string(out))
			}
			if got, err := s.Get(context.Background(), id); err != nil || len(got.Pending) != 0 {
				t.Errorf("after it, this build reads %v, %v", got.Entry, err)
			}
			return denied
		},
	}
}

func TestKeychainCodes(t *testing.T) {
	for code, want := range map[int32]error{secAuthFailed: ErrDenied, secItemNotFound: ErrNotFound, secInteractionNotAllowed: ErrLocked, secInteractionRequired: ErrLocked, secNoSuchKeychain: ErrUnavailable, -1: ErrUnavailable} {
		if err := (keychain{}).problem(code); !errors.Is(err, want) {
			t.Errorf("%d is %v", code, err)
		}
	}
	t.Setenv("HOME", t.TempDir())
	if _, err := Open(config.Profile{Name: "default", Dir: t.TempDir()}).Prepare(context.Background()); !errors.Is(err, ErrNotChosen) {
		t.Errorf("with no login keychain: %v", err)
	}
}
