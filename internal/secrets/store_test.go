package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
)

// rig is a backend of this system on a throwaway store.
type rig struct {
	name string
	// lock, unlock and gone put it in those states; deny keeps this program from reading what is saved, and nil when the
	// backend cannot be made to.
	lock, unlock, gone func(t *testing.T)
	deny               func(t *testing.T, s *Store, id string) error
}

// rigs are the native backend's, in the files of each system, and the private file's.
func rigs() map[string]func(t *testing.T) rig {
	all := map[string]func(t *testing.T) rig{File: func(t *testing.T) rig {
		return rig{name: File, deny: func(t *testing.T, s *Store, id string) error {
			if os.Getuid() == 0 {
				t.Skip("root reads every file")
			}
			path := s.profile.SecretsPath()
			_ = os.Chmod(path, 0)
			t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
			_, err := s.Get(context.Background(), id)
			return err
		}}
	}}
	if nativeName != File {
		all[nativeName] = nativeRig
	}
	return all
}

func eachBackend(t *testing.T, test func(t *testing.T, r rig, s *Store)) {
	for name, make := range rigs() {
		t.Run(name, func(t *testing.T) {
			r := make(t)
			s := Open(config.Profile{Name: config.DefaultProfile, Dir: filepath.Join(t.TempDir(), "p")})
			if err := s.Choose(context.Background(), r.name); err != nil {
				t.Fatal(err)
			}
			test(t, r, s)
		})
	}
}

const value = "p'\"\\<&>é€ 1"

func newEntry(account string) func([]Entry) (Entry, error) {
	return func([]Entry) (Entry, error) {
		return Entry{Project: "shop", Account: account, Email: account + "@example.com", Site: "example.com"}, nil
	}
}

func byID(id string) func([]Entry) (Entry, error) {
	return func(all []Entry) (Entry, error) {
		for _, e := range all {
			if e.ID == id {
				return e, nil
			}
		}
		return Entry{}, ErrNotFound
	}
}

func save(t *testing.T, s *Store, account, password string) Entry {
	t.Helper()
	e, err := s.Update(context.Background(), newEntry(account), func(r *Record) error {
		r.Confirm(NewSecret(password))
		r.WorkedOn("app.example.com")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestSaveReadReplaceForget(t *testing.T) {
	eachBackend(t, func(t *testing.T, r rig, s *Store) {
		ctx := context.Background()
		owner, other := save(t, s, "owner", value), save(t, s, "other", "second")
		got, err := s.Get(ctx, owner.ID)
		if err != nil || got.Confirmed.Reveal() != value || got.Email != "owner@example.com" || got.Site != "example.com" || got.Hosts[0] != "app.example.com" || got.Kind != Login {
			t.Fatalf("saved %v, %v", got.Entry, err)
		}
		// All of an entry changes in one write: a password somebody made, typed, and then one that works.
		now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
		big := strings.Repeat("x", 60<<10)
		for _, change := range []func(*Record) error{
			func(r *Record) error { r.AddPending(NewSecret("next"), now); return nil },
			func(r *Record) error { r.Pending[0].TypedAt = now.Add(time.Minute); return nil },
		} {
			if _, err := s.Update(ctx, byID(owner.ID), change); err != nil {
				t.Fatal(err)
			}
		}
		got, err = s.Get(ctx, owner.ID)
		if err != nil || got.Confirmed.Reveal() != value || len(got.Pending) != 1 || got.Pending[0].Value.Reveal() != "next" || !got.Pending[0].TypedAt.Equal(now.Add(time.Minute)) || !got.Pending[0].CreatedAt.Equal(now) || got.Pending[0].ID == "" {
			t.Fatalf("with a pending password: %+v, %v", got, err)
		}
		if _, err := s.Update(ctx, byID(owner.ID), func(r *Record) error { r.Confirm(NewSecret(big)); return nil }); err != nil {
			t.Fatal(err)
		}
		if got, err = s.Get(ctx, owner.ID); err != nil || got.Confirmed.Reveal() != big || len(got.Pending) != 0 {
			t.Fatalf("replaced with a long one: %v", err)
		}
		// A change that says no changes nothing.
		no := errors.New("no")
		if _, err := s.Update(ctx, byID(other.ID), func(r *Record) error { r.Confirm(NewSecret("lost")); return no }); !errors.Is(err, no) {
			t.Errorf("a refused change: %v", err)
		}
		if got, _ := s.Get(ctx, other.ID); got.Confirmed.Reveal() != "second" {
			t.Error("a refused change was saved")
		}
		// Another profile has a store of its own, on the same keychain.
		p2 := Open(config.Profile{Name: "work", Dir: filepath.Join(t.TempDir(), "p2")})
		if err := p2.Choose(ctx, r.name); err != nil {
			t.Fatal(err)
		}
		if _, err := p2.Get(ctx, owner.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("another profile reads it: %v", err)
		}

		if _, err := s.Remove(ctx, byID(owner.ID)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Get(ctx, owner.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("after it was forgotten: %v", err)
		}
		if all, err := s.Entries(); err != nil || len(all) != 1 || all[0].ID != other.ID {
			t.Errorf("the entries are %v, %v", all, err)
		}
		// Only what has nothing to lose changes place.
		to := File
		if r.name == File {
			to = nativeName
		}
		if err := s.Choose(ctx, to); to != r.name && (err == nil || !strings.Contains(err.Error(), "1 passwords are saved")) {
			t.Errorf("changing place with one saved: %v", err)
		}
		if _, err := s.Remove(ctx, byID(other.ID)); err != nil {
			t.Fatal(err)
		}
		// No file outside the store has a password.
		if b, _ := os.ReadFile(s.profile.StorePath()); strings.Contains(string(b), "second") || strings.Contains(string(b), "p'") {
			t.Errorf("the index has a password: %s", b)
		}
	})
}

// changeEnv makes this test binary make one change in the store of the profile in that folder.
const changeEnv = "POIMO_TEST_STORE_CHANGE"

func TestMain(m *testing.M) {
	if dir := os.Getenv(changeEnv); dir != "" {
		s := Open(config.Profile{Name: config.DefaultProfile, Dir: dir})
		entries, _ := s.Entries()
		_, err := s.Update(context.Background(), byID(entries[0].ID), func(r *Record) error {
			r.AddPending(NewSecret(fmt.Sprint(os.Getpid())), time.Now())
			return nil
		})
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestTwentyChangesAtOnce(t *testing.T) {
	eachBackend(t, func(t *testing.T, r rig, s *Store) {
		e := save(t, s, "owner", value)
		var wg sync.WaitGroup
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				cmd := exec.Command(os.Args[0])
				cmd.Env = append(os.Environ(), changeEnv+"="+s.profile.Dir)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Errorf("a change: %v: %s", err, out)
				}
			}()
		}
		wg.Wait()
		if got, err := s.Get(context.Background(), e.ID); err != nil || len(got.Pending) != 20 || got.Confirmed.Reveal() != value {
			t.Errorf("%d of 20 changes were kept, %v", len(got.Pending), err)
		}
	})
}

// A store that cannot be read stops with its own error. None is taken for "no password", nor sends one to the file.
func TestAStoreThatCannotBeRead(t *testing.T) {
	seen, want := map[string]bool{}, 0
	eachBackend(t, func(t *testing.T, r rig, s *Store) {
		if want++; r.name != File {
			want++
		}
		ctx := context.Background()
		e := save(t, s, "owner", value)
		index, _ := os.ReadFile(s.profile.StorePath())
		stops := func(what string, kind error) {
			t.Helper()
			_, get := s.Get(ctx, e.ID)
			_, add := s.Update(ctx, newEntry("new"), func(*Record) error { t.Errorf("%s: a new password was made", what); return nil })
			_, change := s.Update(ctx, byID(e.ID), func(*Record) error { t.Errorf("%s: the entry was changed", what); return nil })
			_, prepare := s.Prepare(ctx)
			_, remove := s.Remove(ctx, byID(e.ID))
			for call, err := range map[string]error{"get": get, "add": add, "change": change, "prepare": prepare, "remove": remove, "status": s.Status(ctx).Err} {
				if !errors.Is(err, kind) || errors.Is(err, ErrNotFound) {
					t.Errorf("%s, %s: %v", what, call, err)
				}
			}
			if get != nil {
				seen[get.Error()] = true
			}
			if all, err := s.Entries(); err != nil || len(all) != 1 {
				t.Errorf("%s: the entries are %v, %v", what, all, err)
			}
			if now, _ := os.ReadFile(s.profile.StorePath()); string(now) != string(index) {
				t.Errorf("%s: the index changed: %s", what, now)
			}
			if _, err := os.Stat(s.profile.SecretsPath()); r.name != File && err == nil {
				t.Errorf("%s: a private file was made", what)
			}
		}
		if r.lock != nil {
			r.lock(t)
			stops("locked", ErrLocked)
			r.unlock(t)
			if got, err := s.Get(ctx, e.ID); err != nil || got.Confirmed.Reveal() != value {
				t.Errorf("unlocked again: %v", err)
			}
		}
		if r.gone != nil {
			r.gone(t)
			stops("gone", ErrUnavailable)
		} else if r.name == File {
			whole, _ := os.ReadFile(s.profile.SecretsPath())
			_ = os.WriteFile(s.profile.SecretsPath(), whole[:20], 0o600)
			stops("a damaged file", ErrUnavailable)
			_ = os.WriteFile(s.profile.SecretsPath(), whole, 0o600)
		}
	})
	if len(seen) != want {
		t.Errorf("%d messages, want %d: %v", len(seen), want, seen)
	}
}

func TestAStoreThatRefuses(t *testing.T) {
	eachBackend(t, func(t *testing.T, r rig, s *Store) {
		if r.deny == nil {
			t.Skip("it refuses no program of the same user")
		}
		if err := r.deny(t, s, save(t, s, "owner", value).ID); !errors.Is(err, ErrDenied) || errors.Is(err, ErrNotFound) {
			t.Errorf("it says %v", err)
		}
	})
}

// fake is a native backend in one state.
type fake struct{ err error }

func (f fake) check(context.Context) error                         { return f.err }
func (f fake) read(context.Context, string) ([]byte, error)        { return nil, ErrNotFound }
func (f fake) write(context.Context, string, string, []byte) error { return nil }
func (f fake) remove(context.Context, string) error                { return nil }

// lossy keeps what is written and then says err.
type lossy struct {
	fake
	err   error
	items map[string][]byte
}

func (l *lossy) read(_ context.Context, id string) ([]byte, error) {
	if v, ok := l.items[id]; ok {
		return v, nil
	}
	return nil, ErrNotFound
}

func (l *lossy) write(_ context.Context, id, _ string, v []byte) error {
	if l.items[id] = v; errors.Is(l.err, ErrLocked) {
		delete(l.items, id)
	}
	return l.err
}

func (l *lossy) remove(_ context.Context, id string) error { delete(l.items, id); return nil }

// An answer that is lost after the password was saved does not lose the password.
func TestAWriteThatMayHaveBeenDoneKeepsItsEntry(t *testing.T) {
	ctx := context.Background()
	b := &lossy{items: map[string][]byte{}}
	s := &Store{profile: config.Profile{Name: config.DefaultProfile, Dir: filepath.Join(t.TempDir(), "p")}, name: "native", open: func(string, config.Profile) backend { return b }}
	if _, err := s.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	confirm := func(r *Record) error { r.Confirm(NewSecret(value)); return nil }
	b.err = problem{ErrLocked, "it is locked"}
	if _, err := s.Update(ctx, newEntry("locked"), confirm); !errors.Is(err, ErrLocked) {
		t.Errorf("a refused write: %v", err)
	}
	if all, _ := s.Entries(); len(all) != 0 {
		t.Errorf("a refused write left %v", all)
	}
	b.err = problem{ErrUnavailable, "It did not answer."}
	if _, err := s.Update(ctx, newEntry("owner"), confirm); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "not known whether") || strings.Contains(err.Error(), value) {
		t.Errorf("a write with no answer: %v", err)
	}
	all, _ := s.Entries()
	if len(all) != 1 || len(b.items) != 1 {
		t.Fatalf("after it: %v, %d items", all, len(b.items))
	}
	if err := s.Choose(ctx, File); err == nil {
		t.Error("the store was changed with a password in the old one")
	}
	b.err = nil
	if got, err := s.Get(ctx, all[0].ID); err != nil || got.Confirmed.Reveal() != value {
		t.Errorf("it reads %v", err)
	}
	if _, err := s.Update(ctx, byID(all[0].ID), confirm); err != nil || len(b.items) != 1 {
		t.Errorf("saved again: %v, %d items", err, len(b.items))
	}
	if _, err := s.Remove(ctx, byID(all[0].ID)); err != nil || len(b.items) != 0 {
		t.Errorf("forgotten: %v, %d items left", err, len(b.items))
	}
}

func TestTheStoreIsChosenOnceAndNeverChangesByItself(t *testing.T) {
	ctx := context.Background()
	locked, gone := problem{ErrLocked, "it is locked"}, problem{ErrUnavailable, "it is stopped"}
	open := func(state *error) *Store {
		return &Store{profile: config.Profile{Name: config.DefaultProfile, Dir: filepath.Join(t.TempDir(), "p")}, name: "native",
			open: func(string, config.Profile) backend { return fake{*state} }}
	}
	for _, state := range []error{locked, gone} {
		s := open(&state)
		if chosen, err := s.Prepare(ctx); chosen != "" || !errors.Is(err, ErrNotChosen) || !strings.Contains(err.Error(), "poimo-agent qa store file") {
			t.Errorf("first use, %v: %q, %v", state, chosen, err)
		}
		if _, err := os.Stat(s.profile.StorePath()); err == nil {
			t.Errorf("first use, %v: something was chosen", state)
		}
		if _, err := s.Get(ctx, "x"); !errors.Is(err, ErrNotChosen) || errors.Is(err, ErrNotFound) {
			t.Errorf("reading with nothing chosen: %v", err)
		}
		if _, err := s.Update(ctx, newEntry("a"), func(*Record) error { return nil }); !errors.Is(err, ErrNotChosen) {
			t.Errorf("saving with nothing chosen: %v", err)
		}
		if err := s.Choose(ctx, "native"); err == nil {
			t.Errorf("chosen by hand, %v: it was", state)
		}
		if err := s.Choose(ctx, File); err != nil {
			t.Error(err)
		}
		if st := s.Status(ctx); st.Backend != File || st.Err != nil {
			t.Errorf("the file, chosen by hand: %+v", st)
		}
	}
	// A machine with no store at all gets the file, and keeps it when it has one later.
	var state error = errNoService
	s := open(&state)
	if chosen, err := s.Prepare(ctx); chosen != File || err != nil {
		t.Errorf("no store: %q, %v", chosen, err)
	}
	state = nil
	if chosen, err := s.Prepare(ctx); chosen != "" || err != nil || s.Status(ctx).Backend != File {
		t.Errorf("a store appeared: %q, %v, %+v", chosen, err, s.Status(ctx))
	}
	// One that works is chosen, and stays chosen when the machine loses it.
	s = open(&state)
	if chosen, err := s.Prepare(ctx); chosen != "native" || err != nil {
		t.Errorf("one that works: %q, %v", chosen, err)
	}
	state = errNoService
	if _, err := s.Prepare(ctx); !errors.Is(err, ErrUnavailable) || s.Status(ctx).Backend != "native" {
		t.Errorf("it went away: %v", err)
	}
	if err := s.Choose(ctx, "vault"); err == nil {
		t.Error("an unknown store was chosen")
	}
	// A file of a newer version is not written over.
	_ = os.WriteFile(s.profile.StorePath(), []byte(`{"version":2,"backend":"native","profile":"x","entries":[]}`), 0o600)
	if err := s.Choose(ctx, File); err == nil {
		t.Error("a newer file was written over")
	}
}

func TestASecretIsNeverPrinted(t *testing.T) {
	r := Record{Entry: Entry{ID: "1"}, Confirmed: NewSecret("hush"), Pending: []Pending{{Value: NewSecret("hush")}}}
	asJSON, _ := json.Marshal(r)
	for _, text := range []string{fmt.Sprint(r), fmt.Sprintf("%v %+v %#v %s %q %x %v", r, r, r, r, r.Confirmed, r.Confirmed, r.Pending), string(asJSON), fmt.Sprint(&r, []Record{r})} {
		if strings.Contains(text, "hush") || strings.Contains(text, "68757368") || !strings.Contains(text, hidden) {
			t.Errorf("printed as %s", text)
		}
	}
	if _, err := decode([]byte(`{"version":1,"kind":"login","confirmed":"hush`)); err == nil || strings.Contains(err.Error(), "hush") {
		t.Errorf("a damaged one: %v", err)
	}
	if _, err := decode([]byte(`{"version":1,"kind":"token","confirmed":"hush"}`)); err == nil {
		t.Error("an entry of another kind was read as a login")
	}
}
