package main

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
)

const hashRounds = 600_000

// account is one sign-up. The password itself is never kept.
type account struct {
	Rule string `json:"rule,omitempty"` // empty: signed up with a passkey and never had a password
	Salt []byte `json:"salt,omitempty"`
	Hash []byte `json:"hash,omitempty"` // empty: no password works until a reset

	UserHandle []byte    `json:"user_handle,omitempty"` // what its passkeys call it
	Passkeys   []passkey `json:"passkeys,omitempty"`
}

// withPassword returns the account with a new password, and its passkeys as they were.
func (a account) withPassword(rule, password string) account {
	a.Rule, a.Salt = rule, randomBytes(16)
	a.Hash = hashPassword(password, a.Salt)
	return a
}

// hasPassword also says so of one that was stopped.
func (a account) hasPassword() bool { return a.Rule != "" }

func (a account) accepts(password string) bool {
	return len(a.Hash) > 0 && subtle.ConstantTimeCompare(a.Hash, hashPassword(password, a.Salt)) == 1
}

func hashPassword(password string, salt []byte) []byte {
	hash, err := pbkdf2.Key(sha256.New, password, salt, hashRounds, sha256.Size)
	if err != nil {
		panic(err) // only for key sizes that are not ours
	}
	return hash
}

// store keeps the accounts, by email, in one file. The site's lock guards it.
type store struct {
	path     string
	accounts map[string]account
}

func openStore(path string) (*store, error) {
	s := &store{path: path, accounts: map[string]account{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, s.save(s.accounts) // now rather than at the first sign-up, to find out that it cannot be written
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &s.accounts); err != nil || s.accounts == nil {
		return nil, fmt.Errorf("%s does not hold this site's accounts: move it away to start with none", path)
	}
	return s, nil
}

// put saves the account before anyone can see it: when the file cannot be written, nothing changed. So a must not share
// a changed slice with the account it replaces.
func (s *store) put(email string, a account) error {
	next := maps.Clone(s.accounts)
	next[email] = a
	return s.replace(next)
}

func (s *store) remove(email string) error {
	next := maps.Clone(s.accounts)
	delete(next, email)
	return s.replace(next)
}

func (s *store) replace(next map[string]account) error {
	if err := s.save(next); err != nil {
		return err
	}
	s.accounts = next
	return nil
}

func (s *store) save(accounts map[string]account) error {
	raw, err := json.MarshalIndent(accounts, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".accounts-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(raw)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}
