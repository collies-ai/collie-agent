package secrets

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
)

// Why a password cannot be read or saved, for errors.Is. What the error says is for a person, and each backend has its own.
var (
	ErrLocked      = errors.New("the secret store is locked")
	ErrUnavailable = errors.New("the secret store is not available")
	ErrDenied      = errors.New("the secret store does not let this program read it")
	// ErrNotChosen is a machine where nothing says yet where to keep passwords, and poimo-agent cannot tell by itself.
	ErrNotChosen = errors.New("nothing is chosen to keep passwords in")
	// ErrNotFound is the only one that means there is no such password.
	ErrNotFound = errors.New("there is no such saved password")
)

// problem is one of those errors in words for a person.
type problem struct {
	kind error
	text string
}

func (p problem) Error() string { return p.text }
func (p problem) Unwrap() error { return p.kind }

// errNoService is a machine without a secret store of its own, not one that is stopped or locked.
var errNoService = problem{ErrUnavailable, "this machine has no secret store of its own"}

// The backends' names, as secret-store.json and `qa store` have them. One for Windows would be a new name and a file that
// adds it to native.
const (
	Keychain      = "keychain"
	SecretService = "secret-service"
	File          = "file"
)

// backend keeps values by id. None opens a dialog: a session runs where nobody would answer it.
type backend interface {
	// check says whether it can be used now.
	check(ctx context.Context) error
	// read's error is ErrNotFound only when the value is not there for sure.
	read(ctx context.Context, id string) ([]byte, error)
	// write saves a value, in place of the one it had, in one step. After ErrLocked and ErrDenied nothing was saved; after
	// any other error it may have been.
	write(ctx context.Context, id, label string, value []byte) error
	remove(ctx context.Context, id string) error
}

// Store is a profile's saved passwords.
type Store struct {
	profile config.Profile
	// name and open are this system's own backend; tests replace them.
	name string
	open func(profileID string, p config.Profile) backend
}

// Open is the store of a profile. It reads nothing yet.
func Open(p config.Profile) *Store { return &Store{profile: p, name: nativeName, open: openNative} }

// index is what secret-store.json holds: the backend, once it is chosen, and the entries, with no password. The backend has
// the same entries whole. The index is there to say which there are when it is locked or refuses.
type index struct {
	Version int    `json:"version"`
	Backend string `json:"backend"`
	// Profile tells this profile's items from others': profiles share the keychain and the Secret Service.
	Profile string  `json:"profile"`
	Entries []Entry `json:"entries"`
}

const indexVersion = 1

func (s *Store) load() (index, error) {
	b, err := os.ReadFile(s.profile.StorePath())
	if errors.Is(err, os.ErrNotExist) {
		return index{}, nil
	}
	if err != nil {
		return index{}, err
	}
	var x index
	if json.Unmarshal(b, &x) != nil || x.Backend == "" || x.Profile == "" {
		return index{}, fmt.Errorf("reading %s: it is not a file poimo-agent wrote", s.profile.StorePath())
	}
	if x.Version != indexVersion || x.Backend != File && x.Backend != s.name {
		return index{}, fmt.Errorf("%s is from a newer poimo-agent or another system: this one cannot use it", s.profile.StorePath())
	}
	return x, nil
}

func (s *Store) save(x index) error {
	if err := s.profile.EnsureDir(); err != nil {
		return err
	}
	if x.Entries == nil {
		x.Entries = []Entry{}
	}
	return config.WritePrivate(s.profile.StorePath(), x)
}

func (s *Store) backend(x index) backend {
	if x.Backend == File {
		return fileBackend{s.profile.SecretsPath()}
	}
	return s.open(x.Profile, s.profile)
}

// use is the backend that was chosen.
func (s *Store) use() (index, backend, error) {
	x, err := s.load()
	if err != nil {
		return x, nil, err
	}
	if x.Backend == "" {
		return x, nil, problem{ErrNotChosen, "This machine has no saved passwords, and nothing is chosen yet to keep them in."}
	}
	return x, s.backend(x), nil
}

// Status is where passwords are kept and whether they can be read now.
type Status struct {
	Backend string // "" until one is chosen
	Err     error  // nil when it works
}

// Status looks without changing anything.
func (s *Store) Status(ctx context.Context) Status {
	x, b, err := s.use()
	if err == nil {
		err = b.check(ctx)
	}
	return Status{x.Backend, err}
}

// Prepare makes sure a password can be saved. The first time it chooses where, and keeps to that: this system's own store,
// or the file when the system has none. When it has one that is locked or was never set up, a person decides. chosen is the
// backend it chose now, "" when there was one.
func (s *Store) Prepare(ctx context.Context) (chosen string, err error) {
	unlock, err := s.profile.LockSecrets()
	if err != nil {
		return "", err
	}
	defer unlock()
	x, b, err := s.use()
	if !errors.Is(err, ErrNotChosen) {
		if err == nil {
			err = b.check(ctx)
		}
		return "", err
	}
	name := s.name
	switch err := s.open("", s.profile).check(ctx); {
	case errors.Is(err, errNoService):
		name = File
	case err != nil:
		return "", problem{ErrNotChosen, fmt.Sprintf("This machine's %s is locked or not set up, so nothing was chosen to keep passwords in (%v). Unlock it and try again, or run `%s file` to use a private file.", Spoken(s.name), err, storeCommand(s.profile))}
	}
	x = index{Version: indexVersion, Backend: name, Profile: rand.Text()}
	return name, s.save(x)
}

// Choose changes where passwords and passkeys are kept. It moves the passkeys and no password, so the old place must have
// no password.
func (s *Store) Choose(ctx context.Context, name string) error {
	if name != File && name != s.name {
		return fmt.Errorf("%q is not a place this system can keep passwords in: use %s", name, s.Choices())
	}
	unlock, err := s.profile.LockSecrets()
	if err != nil {
		return err
	}
	defer unlock()
	x, err := s.load()
	if err != nil || x.Backend == name {
		return err
	}
	if n := len(x.Entries); n > 0 {
		return fmt.Errorf("%d passwords are saved in the %s: forget them with qa remove first. Nothing was changed", n, Spoken(x.Backend))
	}
	next := index{Version: indexVersion, Backend: name, Profile: x.Profile}
	if next.Profile == "" {
		next.Profile = rand.Text()
	}
	to := s.backend(next)
	if err := to.check(ctx); err != nil {
		return err
	}
	passkeys, err := s.loadPasskeys()
	if err != nil {
		return err
	}
	if x.Backend == "" || len(passkeys.Entries) == 0 {
		return s.save(next)
	}
	from := s.backend(x)
	if err := from.check(ctx); err != nil {
		return fmt.Errorf("the saved passkeys could not be moved, so nothing was changed: %w", err)
	}
	if err := copyPasskeys(ctx, from, to, passkeys.Entries); err != nil {
		return err
	}
	if err := s.save(next); err != nil {
		removePasskeys(ctx, to, passkeys.Entries)
		return err
	}
	if left := removePasskeys(ctx, from, passkeys.Entries); left > 0 {
		return fmt.Errorf("the passkeys are in the %s now, but %d could not be deleted from the %s", Spoken(name), left, Spoken(x.Backend))
	}
	return nil
}

// Native is this system's own backend, File when it has none.
func (s *Store) Native() string { return s.name }

// Choices are the backends of this system.
func (s *Store) Choices() string {
	if s.name == File {
		return File
	}
	return s.name + " or " + File
}

// Spoken is a backend's name in a sentence.
func Spoken(name string) string {
	return map[string]string{Keychain: "keychain", SecretService: "keyring (Secret Service)", File: "private file"}[name]
}

func storeCommand(p config.Profile) string {
	if p.IsDefault() {
		return "poimo-agent qa store"
	}
	return "poimo-agent qa store --profile " + p.Name
}

// Entries are the saved ones, with no password, also while the store is locked.
func (s *Store) Entries() ([]Entry, error) {
	x, err := s.load()
	return x.Entries, err
}

// Readable says whether the password of an entry can be read now.
func (s *Store) Readable(ctx context.Context, id string) error {
	_, err := s.Get(ctx, id)
	return err
}

// Get reads an entry with its passwords.
func (s *Store) Get(ctx context.Context, id string) (Record, error) {
	_, b, err := s.use()
	if err != nil {
		return Record{}, err
	}
	return get(ctx, b, id)
}

func get(ctx context.Context, b backend, id string) (Record, error) {
	value, err := b.read(ctx, id)
	if err != nil {
		return Record{}, err
	}
	r, err := decode(value)
	if err == nil && r.ID != id {
		err = errors.New("a saved password is not the one of its entry")
	}
	return r, err
}

// Update changes one entry or adds one. Under the lock, pick chooses it among the saved ones: one of them, or a new one,
// with no ID. change gets the record as it is saved, which it can read to decide; its error stops the change. An entry that
// cannot be read is not changed.
func (s *Store) Update(ctx context.Context, pick func([]Entry) (Entry, error), change func(*Record) error) (Entry, error) {
	unlock, err := s.profile.LockSecrets()
	if err != nil {
		return Entry{}, err
	}
	defer unlock()
	x, b, err := s.use()
	if err != nil {
		return Entry{}, err
	}
	if err := b.check(ctx); err != nil {
		return Entry{}, err
	}
	e, err := pick(slices.Clone(x.Entries))
	if err != nil {
		return Entry{}, err
	}
	r := Record{Entry: e}
	at := slices.IndexFunc(x.Entries, func(old Entry) bool { return old.ID == e.ID })
	switch {
	case e.ID == "":
		r.ID, r.Kind = rand.Text(), Login
	case at < 0:
		return Entry{}, ErrNotFound
	default:
		saved, err := get(ctx, b, e.ID)
		if err == nil {
			r = saved
		} else if !errors.Is(err, ErrNotFound) {
			return Entry{}, err
		} // else somebody deleted it in the system's own app: it starts again
	}
	id := r.ID
	if err := change(&r); err != nil {
		return Entry{}, err
	}
	r.ID = id
	value, err := r.encode()
	if err != nil {
		return Entry{}, errors.New("the password could not be written")
	}
	if at < 0 {
		// The index first: an item it does not have would be left in the keychain for good.
		x.Entries = append(x.Entries, r.Entry)
		if err := s.save(x); err != nil {
			return Entry{}, err
		}
	}
	if err := b.write(ctx, id, "poimo-agent: "+r.Project+"/"+r.Account+" on "+string(r.Site), value); err != nil {
		if !errors.Is(err, ErrLocked) && !errors.Is(err, ErrDenied) {
			// The answer may be all that was lost. The entry stays in the index, the only place that knows of the item.
			return Entry{}, fmt.Errorf("%w It is not known whether the password was saved: save it again, or forget it with qa remove", err)
		}
		if at < 0 {
			x.Entries = x.Entries[:len(x.Entries)-1]
			_ = s.save(x) // what stays without an item can still be removed
		}
		return Entry{}, err
	}
	if at >= 0 {
		x.Entries[at] = r.Entry
		if err := s.save(x); err != nil {
			return Entry{}, err
		}
	}
	return r.Entry, nil
}

// Remove forgets an entry, also one this program cannot read. pick chooses it as in Update.
func (s *Store) Remove(ctx context.Context, pick func([]Entry) (Entry, error)) (Entry, error) {
	unlock, err := s.profile.LockSecrets()
	if err != nil {
		return Entry{}, err
	}
	defer unlock()
	x, b, err := s.use()
	if err != nil {
		return Entry{}, err
	}
	e, err := pick(slices.Clone(x.Entries))
	if err != nil {
		return Entry{}, err
	}
	if err := b.check(ctx); err != nil {
		return Entry{}, err
	}
	if err := b.remove(ctx, e.ID); err != nil && !errors.Is(err, ErrNotFound) {
		return Entry{}, err
	}
	x.Entries = slices.DeleteFunc(x.Entries, func(old Entry) bool { return old.ID == e.ID })
	return e, s.save(x)
}

// AddPending keeps a new password for an entry until it is known whether the app took it.
func (r *Record) AddPending(value Secret, now time.Time) Pending {
	p := Pending{ID: rand.Text(), Value: value, CreatedAt: now.UTC()}
	r.Pending = append(r.Pending, p)
	return p
}

// Confirm makes a password the one that works. The others go: they are older or were never taken.
func (r *Record) Confirm(value Secret) { r.Confirmed, r.Pending = value, nil }

// WorkedOn puts a host first among the ones it worked on.
func (r *Record) WorkedOn(host string) {
	r.Hosts = append([]string{host}, slices.DeleteFunc(slices.Clone(r.Hosts), func(h string) bool { return h == host })...)
}
