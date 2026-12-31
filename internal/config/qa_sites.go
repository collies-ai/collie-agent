package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/collies-ai/collie-agent/internal/site"
)

// qaSites is what qa-sites.json holds: the sites a person allowed each test account on, besides the one of its address.
// It is not in qa.json, because a poimo-agent from before it erases the fields it does not know there.
type qaSites struct {
	Accounts []qaSitesEntry `json:"accounts"`
}

type qaSitesEntry struct {
	Project  string `json:"project"`
	Codebase string `json:"codebase,omitempty"`
	// Sites are addresses as site.Of takes them.
	Sites []string `json:"sites"`
}

func (p Profile) loadQASites() (qaSites, error) {
	var f qaSites
	b, err := os.ReadFile(p.QASitesPath())
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return qaSites{}, fmt.Errorf("reading %s: it is not valid JSON", p.QASitesPath())
	}
	return f, nil
}

func (f *qaSites) entry(q QAAccount) *qaSitesEntry {
	for i, e := range f.Accounts {
		if e.Project == q.Project && e.Codebase == q.Codebase {
			return &f.Accounts[i]
		}
	}
	return nil
}

// QASites are the sites besides its own that a person allowed the account of exactly this project and codebase on.
func (p Profile) QASites(q QAAccount) ([]site.Site, error) {
	f, err := p.loadQASites()
	if err != nil {
		return nil, err
	}
	e := f.entry(q)
	if e == nil {
		return nil, nil
	}
	var out []site.Site
	for _, written := range e.Sites {
		s, err := site.Of(written)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %q is not a site", p.QASitesPath(), written)
		}
		out = append(out, s)
	}
	return out, nil
}

// AllowQASite lets the account of exactly this project and codebase be typed on another site, or no longer.
func (p Profile) AllowQASite(q QAAccount, s site.Site, allow bool) error {
	unlock, err := p.LockSecrets()
	if err != nil {
		return err
	}
	defer unlock()
	f, err := p.loadQASites()
	if err != nil {
		return err
	}
	e := f.entry(q)
	if e == nil {
		if !allow {
			return nil
		}
		f.Accounts = append(f.Accounts, qaSitesEntry{Project: q.Project, Codebase: q.Codebase})
		e = &f.Accounts[len(f.Accounts)-1]
	}
	e.Sites = slices.DeleteFunc(e.Sites, func(written string) bool { old, err := site.Of(written); return err != nil || old == s })
	if allow {
		e.Sites = append(e.Sites, string(s))
	}
	return p.saveQASites(f)
}

// forgetQASites is for an account that is gone: the next one of that project must not get its sites. Its caller holds the
// lock.
func (p Profile) forgetQASites(q QAAccount) error {
	f, err := p.loadQASites()
	if err != nil {
		return err
	}
	if f.entry(q) == nil {
		return nil
	}
	f.Accounts = slices.DeleteFunc(f.Accounts, func(e qaSitesEntry) bool { return e.Project == q.Project && e.Codebase == q.Codebase })
	return p.saveQASites(f)
}

func (p Profile) saveQASites(f qaSites) error {
	f.Accounts = slices.DeleteFunc(f.Accounts, func(e qaSitesEntry) bool { return len(e.Sites) == 0 })
	if err := p.EnsureDir(); err != nil {
		return err
	}
	return writePrivate(p.QASitesPath(), f)
}
