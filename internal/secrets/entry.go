// Package secrets keeps the passwords of a project's named test accounts in this machine's own secret store: the macOS
// keychain, the Secret Service of a Linux desktop, or a private file where there is none.
//
// Three rules hold for every backend. A change is read, made and written under one lock, in one write. Only ErrNotFound
// means there is no password: a store that is locked, refuses or is not there stops with its own error, or a new password
// would replace one that is still good. And where they are kept never changes by itself.
package secrets

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/collies-ai/collie-agent/internal/site"
)

// Secret is a value that is written nowhere by accident: printed, logged or in JSON it is "[hidden]".
type Secret struct{ value string }

// NewSecret wraps a value.
func NewSecret(value string) Secret { return Secret{value} }

// Reveal is the value itself.
func (s Secret) Reveal() string { return s.value }

const hidden = "[hidden]"

func (s Secret) String() string               { return hidden }
func (s Secret) GoString() string             { return hidden }
func (s Secret) Format(f fmt.State, _ rune)   { _, _ = io.WriteString(f, hidden) }
func (s Secret) MarshalJSON() ([]byte, error) { return json.Marshal(hidden) }

// Kind is what an entry is. There is only one now; an entry of a kind this version does not know is left alone.
type Kind string

// Login is an account of an app: a user and a password.
const Login Kind = "login"

// Entry is what is known of a saved password but for the password: one account of a project on one site. An account can
// have more than one on a site, as staging and production of an app do.
type Entry struct {
	ID      string    `json:"id"`
	Kind    Kind      `json:"kind"`
	Project string    `json:"project"` // its slug
	Account string    `json:"account"`
	Email   string    `json:"email"`
	Site    site.Site `json:"site"`
	// Hosts are the exact hosts (site.Host) it worked on, the last one first.
	Hosts []string `json:"hosts,omitempty"`
}

// Record is an entry with its passwords.
type Record struct {
	Entry
	// Confirmed is the one that works, as far as is known.
	Confirmed Secret
	// Pending are the ones made for a sign-up or a reset that has not been seen to work yet, the oldest first.
	Pending []Pending
}

// Pending is a password nobody has confirmed.
type Pending struct {
	ID        string
	Value     Secret
	CreatedAt time.Time
	// TypedAt is when it was typed in the app, zero if it never was. One that was typed may be the good one.
	TypedAt time.Time
}

// stored is a record as a backend keeps it: the only place where a password is written.
type stored struct {
	Version int `json:"version"`
	Entry
	Confirmed string          `json:"confirmed,omitempty"`
	Pending   []storedPending `json:"pending,omitempty"`
}

type storedPending struct {
	ID        string    `json:"id"`
	Value     string    `json:"value"`
	CreatedAt time.Time `json:"created_at"`
	TypedAt   time.Time `json:"typed_at,omitzero"`
}

const storedVersion = 1

func (r Record) encode() ([]byte, error) {
	s := stored{Version: storedVersion, Entry: r.Entry, Confirmed: r.Confirmed.value}
	for _, p := range r.Pending {
		s.Pending = append(s.Pending, storedPending{p.ID, p.Value.value, p.CreatedAt, p.TypedAt})
	}
	return json.Marshal(s)
}

func decode(b []byte) (Record, error) {
	var s stored
	if json.Unmarshal(b, &s) != nil { // its error can quote the value
		return Record{}, errors.New("a saved password is not in a form poimo-agent knows")
	}
	if s.Version != storedVersion || s.Kind != Login {
		return Record{}, errors.New("a saved password is from a newer poimo-agent: update this one")
	}
	r := Record{Entry: s.Entry, Confirmed: Secret{s.Confirmed}}
	for _, p := range s.Pending {
		r.Pending = append(r.Pending, Pending{p.ID, Secret{p.Value}, p.CreatedAt, p.TypedAt})
	}
	return r, nil
}
