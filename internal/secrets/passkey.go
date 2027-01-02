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

// Passkeys have an index of their own. In the passwords' one, a poimo-agent from before them could no longer change nor
// forget the password of an account that has one. They share its backend and its lock.

// Passkey is what is known of a saved passkey but for its key. An account can have several, also for one rpId: that has no
// port and can cover several hosts, so the origin is what tells two apps apart.
type Passkey struct {
	ID        string `json:"id"`
	Project   string `json:"project"`    // its slug
	AccountID int64  `json:"account_id"` // poimo's
	Account   string `json:"account"`
	Email     string `json:"email"`
	RPID      string `json:"rp_id"`
	// Origin is the scheme, host and port of the page, or the frame, that made it. Empty when the browser did not tell which
	// of several it was: then it is nobody's, and never a reason to drop another passkey.
	Origin       string    `json:"origin"`
	CredentialID string    `json:"credential_id"`
	UserHandle   string    `json:"user_handle,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	LastUsedAt   time.Time `json:"last_used_at,omitzero"`
}

// MadeAt is the origin, in a sentence.
func (p Passkey) MadeAt() string {
	if p.Origin == "" {
		return "an unknown address"
	}
	return p.Origin
}

// PasskeyRecord is a passkey with its key.
type PasskeyRecord struct {
	Passkey
	Key Secret // PKCS#8, in base64
	// Counter is one no app has seen a higher one of. It never goes down: an app refuses a passkey whose counter does.
	Counter uint32
}

type passkeyIndex struct {
	Version int       `json:"version"`
	Entries []Passkey `json:"entries"`
}

const passkeyIndexVersion = 1

// storedPasskey is the value a backend keeps: the only place where a passkey's key is written.
type storedPasskey struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
	Key     string `json:"private_key"`
	Counter uint32 `json:"counter"`
}

func (s *Store) loadPasskeys() (passkeyIndex, error) {
	x := passkeyIndex{Version: passkeyIndexVersion, Entries: []Passkey{}}
	b, err := os.ReadFile(s.profile.PasskeysPath())
	if errors.Is(err, os.ErrNotExist) {
		return x, nil
	}
	if err != nil {
		return x, err
	}
	var saved passkeyIndex
	if json.Unmarshal(b, &saved) != nil || saved.Version == 0 {
		return x, fmt.Errorf("reading %s: it is not a file poimo-agent wrote", s.profile.PasskeysPath())
	}
	if saved.Version != passkeyIndexVersion {
		return x, fmt.Errorf("%s is from a newer poimo-agent: this one cannot use it", s.profile.PasskeysPath())
	}
	x.Entries = append(x.Entries, saved.Entries...)
	return x, nil
}

func (s *Store) savePasskeys(x passkeyIndex) error {
	return config.WritePrivate(s.profile.PasskeysPath(), x)
}

// Passkeys are the saved ones, with no key, also while the store is locked.
func (s *Store) Passkeys() ([]Passkey, error) {
	x, err := s.loadPasskeys()
	return x.Entries, err
}

// PasskeyReadable says whether the key of a passkey can be read now.
func (s *Store) PasskeyReadable(ctx context.Context, id string) error {
	_, b, err := s.use()
	if err == nil {
		_, err = readPasskey(ctx, b, Passkey{ID: id})
	}
	return err
}

func readPasskey(ctx context.Context, b backend, e Passkey) (PasskeyRecord, error) {
	value, err := b.read(ctx, e.ID)
	if err != nil {
		return PasskeyRecord{}, err
	}
	var v storedPasskey
	if json.Unmarshal(value, &v) != nil || v.ID != e.ID || v.Key == "" { // its error can quote the key
		return PasskeyRecord{}, errors.New("a saved passkey is not in a form poimo-agent knows")
	}
	if v.Version != passkeyIndexVersion {
		return PasskeyRecord{}, errors.New("a saved passkey is from a newer poimo-agent: update this one")
	}
	return PasskeyRecord{Passkey: e, Key: Secret{v.Key}, Counter: v.Counter}, nil
}

func writePasskey(ctx context.Context, b backend, r PasskeyRecord) error {
	value, err := json.Marshal(storedPasskey{Version: passkeyIndexVersion, ID: r.ID, Key: r.Key.value, Counter: r.Counter})
	if err != nil {
		return errors.New("the passkey could not be written")
	}
	return b.write(ctx, r.ID, "poimo-agent: passkey of "+r.Project+"/"+r.Account+" on "+r.MadeAt(), value)
}

// changePasskeys runs change under the lock, with a backend that works.
func (s *Store) changePasskeys(ctx context.Context, change func(x *passkeyIndex, b backend) error) error {
	unlock, err := s.profile.LockSecrets()
	if err != nil {
		return err
	}
	defer unlock()
	_, b, err := s.use()
	if err != nil {
		return err
	}
	if err := b.check(ctx); err != nil {
		return err
	}
	x, err := s.loadPasskeys()
	if err != nil {
		return err
	}
	return change(&x, b)
}

// AddPasskey saves a new one, whose ID it makes.
func (s *Store) AddPasskey(ctx context.Context, r PasskeyRecord) (Passkey, error) {
	r.ID = rand.Text()
	err := s.changePasskeys(ctx, func(x *passkeyIndex, b backend) error {
		// The index first, as in Update.
		x.Entries = append(x.Entries, r.Passkey)
		if err := s.savePasskeys(*x); err != nil {
			return err
		}
		err := writePasskey(ctx, b, r)
		if errors.Is(err, ErrLocked) || errors.Is(err, ErrDenied) {
			x.Entries = x.Entries[:len(x.Entries)-1]
			_ = s.savePasskeys(*x)
		}
		return err
	})
	if err != nil {
		return Passkey{}, err
	}
	return r.Passkey, nil
}

// UpdatePasskey changes one. Whatever change does, its counter does not go down and its ID stays. It returns the passkey as
// it is saved now.
func (s *Store) UpdatePasskey(ctx context.Context, id string, change func(*PasskeyRecord)) (PasskeyRecord, error) {
	var r PasskeyRecord
	err := s.changePasskeys(ctx, func(x *passkeyIndex, b backend) error {
		at := slices.IndexFunc(x.Entries, func(e Passkey) bool { return e.ID == id })
		if at < 0 {
			return ErrNotFound
		}
		was, err := readPasskey(ctx, b, x.Entries[at])
		if err != nil {
			return err
		}
		r = was
		change(&r)
		r.ID, r.Counter = was.ID, max(r.Counter, was.Counter)
		if r.Counter != was.Counter || r.Key != was.Key {
			if err := writePasskey(ctx, b, r); err != nil {
				return err
			}
		}
		if r.Passkey == was.Passkey {
			return nil
		}
		x.Entries[at] = r.Passkey
		return s.savePasskeys(*x)
	})
	if err != nil {
		return PasskeyRecord{}, err
	}
	return r, nil
}

// RemovePasskeys forgets the ones pick chooses, also those this program cannot read.
func (s *Store) RemovePasskeys(ctx context.Context, pick func([]Passkey) []Passkey) (gone []Passkey, err error) {
	err = s.changePasskeys(ctx, func(x *passkeyIndex, b backend) error {
		for _, e := range pick(slices.Clone(x.Entries)) {
			if err := b.remove(ctx, e.ID); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			x.Entries = slices.DeleteFunc(x.Entries, func(old Passkey) bool { return old.ID == e.ID })
			if err := s.savePasskeys(*x); err != nil {
				return err
			}
			gone = append(gone, e)
		}
		return nil
	})
	return gone, err
}

// copyPasskeys writes every passkey of one backend in another, all or none. Unlike a password, nobody can type one again.
// One somebody deleted in the system's own app stays as it is: an entry with no key.
func copyPasskeys(ctx context.Context, from, to backend, entries []Passkey) error {
	for i, e := range entries {
		r, err := readPasskey(ctx, from, e)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err == nil {
			err = writePasskey(ctx, to, r)
		}
		if err != nil {
			removePasskeys(ctx, to, entries[:i+1])
			return fmt.Errorf("the saved passkeys could not be moved, so nothing was changed: %w", err)
		}
	}
	return nil
}

func removePasskeys(ctx context.Context, b backend, entries []Passkey) (left int) {
	for _, e := range entries {
		if err := b.remove(ctx, e.ID); err != nil && !errors.Is(err, ErrNotFound) {
			left++
		}
	}
	return left
}
