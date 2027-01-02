package secrets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
)

const passkeyKey = "MIGHAgEAMBMGByqGSM49+/AwEHBG0wawIBAQ=="

func addPasskey(t *testing.T, s *Store, account, origin string) Passkey {
	t.Helper()
	e, err := s.AddPasskey(context.Background(), PasskeyRecord{Key: NewSecret(passkeyKey), Counter: 7, Passkey: Passkey{
		Project: "shop", AccountID: 1, Account: account, Email: account + "@example.com", RPID: "localhost", Origin: origin,
		CredentialID: "Y3JlZA==", UserHandle: "dXNlcg==", CreatedAt: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (s *Store) passkey(t *testing.T, id string) PasskeyRecord {
	t.Helper()
	r, err := s.UpdatePasskey(context.Background(), id, func(*PasskeyRecord) {})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPasskeysAreSavedBesideThePasswords(t *testing.T) {
	eachBackend(t, func(t *testing.T, r rig, s *Store) {
		ctx := context.Background()
		password := save(t, s, "owner", value)
		index, _ := os.ReadFile(s.profile.StorePath())
		one, two := addPasskey(t, s, "owner", "http://localhost:3000"), addPasskey(t, s, "owner", "http://localhost:4000")
		got := s.passkey(t, one.ID)
		if got.Passkey != one || got.Key.Reveal() != passkeyKey || got.Counter != 7 || one.ID == two.ID {
			t.Fatalf("saved %v", got)
		}
		if err := s.PasskeyReadable(ctx, one.ID); err != nil {
			t.Error(err)
		}
		now := time.Now().UTC()
		if _, err := s.UpdatePasskey(ctx, one.ID, func(r *PasskeyRecord) { r.Counter, r.LastUsedAt, r.ID = 3, now, "x" }); err != nil {
			t.Fatal(err)
		}
		if got = s.passkey(t, one.ID); got.Counter != 7 || !got.LastUsedAt.Equal(now) || got.ID != one.ID {
			t.Errorf("a counter that goes down: %d, %v", got.Counter, got.Passkey)
		}
		b, _ := os.ReadFile(s.profile.PasskeysPath())
		if info, err := os.Stat(s.profile.PasskeysPath()); err != nil || info.Mode().Perm() != 0o600 || !strings.Contains(string(b), `"version": 1`) && !strings.Contains(string(b), `"version":1`) {
			t.Errorf("the index: %v, %s", err, b)
		}
		if strings.Contains(string(b), passkeyKey[:12]) || strings.Contains(fmt.Sprintf("%v %+v %#v", got, got, got), passkeyKey[:12]) {
			t.Error("a key is in the index, or is printed")
		}

		// The passwords are as they were, and change as before.
		if after, _ := os.ReadFile(s.profile.StorePath()); string(after) != string(index) {
			t.Errorf("the passwords' index changed: %s", after)
		}
		if got, err := s.Get(ctx, password.ID); err != nil || got.Confirmed.Reveal() != value {
			t.Errorf("the password: %v", err)
		}
		if _, err := s.Update(ctx, byID(password.ID), func(r *Record) error { r.Confirm(NewSecret("next")); return nil }); err != nil {
			t.Error(err)
		}
		if _, err := s.Remove(ctx, byID(password.ID)); err != nil {
			t.Error(err)
		}
		if all, err := s.Passkeys(); err != nil || len(all) != 2 {
			t.Errorf("after the password was forgotten: %v, %v", all, err)
		}

		// With no password left they move, and none stays behind.
		_, from, err := s.use()
		if err != nil {
			t.Fatal(err)
		}
		// A file's move to a stand-in: with no rig of its own, the native store here is the person's.
		to := File
		if r.name == File {
			there := &lossy{items: map[string][]byte{}}
			to, s.name, s.open = "native", "native", func(string, config.Profile) backend { return there }
		}
		if to != r.name {
			if err := s.Choose(ctx, to); err != nil {
				t.Fatal(err)
			}
			if got := s.passkey(t, one.ID); got.Key.Reveal() != passkeyKey || got.Counter != 7 {
				t.Errorf("moved: %v", got)
			}
			if _, err := from.read(ctx, one.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("where it was: %v", err)
			}
		}
		gone, err := s.RemovePasskeys(ctx, func(all []Passkey) []Passkey {
			return slices.DeleteFunc(all, func(e Passkey) bool { return e.Origin != one.Origin })
		})
		if err != nil || len(gone) != 1 || gone[0].ID != one.ID {
			t.Errorf("forgot %v, %v", gone, err)
		}
		if _, err := s.UpdatePasskey(ctx, one.ID, func(*PasskeyRecord) {}); !errors.Is(err, ErrNotFound) {
			t.Errorf("one forgotten: %v", err)
		}
		if got := s.passkey(t, two.ID); got.Origin != two.Origin {
			t.Errorf("the other one: %v", got)
		}
		if _, err := s.RemovePasskeys(ctx, func(all []Passkey) []Passkey { return all }); err != nil { // the keychain is the test's, but tidy
			t.Error(err)
		}
	})
}

// Sessions are processes' goroutines and processes; the lock is a file's, so two Stores stand for two of them.
func TestTwoSessionsNeverLowerACounter(t *testing.T) {
	eachBackend(t, func(t *testing.T, _ rig, s *Store) {
		e := addPasskey(t, s, "owner", "http://localhost:3000")
		var wg sync.WaitGroup
		var mu sync.Mutex
		starts := map[uint32]bool{}
		for range 2 {
			other := Open(s.profile)
			wg.Add(1)
			go func() {
				defer wg.Done()
				last := uint32(0)
				for range 5 {
					var from uint32
					r, err := other.UpdatePasskey(context.Background(), e.ID, func(r *PasskeyRecord) { from = r.Counter; r.Counter += 1000 })
					if err != nil || r.Counter <= last {
						t.Errorf("from %d to %d: %v", last, r.Counter, err)
					}
					last = r.Counter
					// What a session saves late, when the other one went on.
					if _, err := other.UpdatePasskey(context.Background(), e.ID, func(r *PasskeyRecord) { r.Counter = from + 1 }); err != nil {
						t.Error(err)
					}
					mu.Lock()
					if starts[from] {
						t.Errorf("two sessions start at %d", from)
					}
					starts[from] = true
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if got := s.passkey(t, e.ID).Counter; got != 7+10*1000 {
			t.Errorf("the counter is %d", got)
		}
		_, _ = s.RemovePasskeys(context.Background(), func(all []Passkey) []Passkey { return all })
	})
}

func TestPasskeysThatCannotMoveStay(t *testing.T) {
	eachBackend(t, func(t *testing.T, r rig, s *Store) {
		if r.name != File {
			t.Skip("one backend is enough")
		}
		e := addPasskey(t, s, "owner", "http://localhost:3000")
		s.name, s.open = "native", func(string, config.Profile) backend { return refuses{} }
		if err := s.Choose(context.Background(), "native"); err == nil {
			t.Error("they moved to a store that takes nothing")
		}
		if got := s.passkey(t, e.ID); got.Key.Reveal() != passkeyKey {
			t.Errorf("it is %v", got)
		}
	})
	s := Open(config.Profile{Name: config.DefaultProfile, Dir: filepath.Join(t.TempDir(), "p")})
	_ = os.MkdirAll(s.profile.Dir, 0o700)
	_ = os.WriteFile(s.profile.PasskeysPath(), []byte(`{"version":2,"entries":[]}`), 0o600)
	if _, err := s.Passkeys(); err == nil || !strings.Contains(err.Error(), "newer poimo-agent") {
		t.Errorf("a newer file: %v", err)
	}
}

// refuses is a backend that works and keeps nothing.
type refuses struct{ fake }

func (refuses) write(context.Context, string, string, []byte) error {
	return errors.New("the disk is full")
}
