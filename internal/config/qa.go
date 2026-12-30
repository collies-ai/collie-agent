package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// QAAccount is the test account QA sessions sign in to an app with: of one codebase, or of the whole project when
// Codebase is "". The username and the password never leave this machine: they are not in Settings nor in anything sent
// to the server, and neither JSON nor a log line of this struct has them (qaEntry is what qa.json holds).
type QAAccount struct {
	Project  string `json:"project"`
	Codebase string `json:"codebase,omitempty"`
	AppURL   string `json:"-"`
	Username string `json:"-"`
	Password string `json:"-"`
}

// String and GoString keep the account out of anything printed with %v, %+v or %#v.
func (q QAAccount) String() string {
	if q.Codebase == "" {
		return q.Project + " (whole project)"
	}
	return q.Project + "/" + q.Codebase
}

func (q QAAccount) GoString() string { return "config.QAAccount{" + q.String() + "}" }

// qaEntry is an account as qa.json has it.
type qaEntry struct {
	Project  string `json:"project"`
	Codebase string `json:"codebase,omitempty"`
	AppURL   string `json:"app_url"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type qaAccounts struct {
	Accounts []qaEntry `json:"accounts"`
}

// Validate says what is wrong with the account, never quoting the password.
func (q QAAccount) Validate() error {
	if q.Project == "" {
		return errors.New("the test account needs a project")
	}
	u, err := url.Parse(q.AppURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return errors.New("the app's address must be an http or https URL, e.g. https://staging.example.com")
	}
	if u.User != nil {
		return errors.New("the app's address must not have a user or a password in it")
	}
	if q.Username == "" {
		return errors.New("the test account needs a user")
	}
	if q.Password == "" {
		return errors.New("the test account needs a password")
	}
	if strings.ContainsAny(q.Username+q.Password, "\r\n\x00") {
		return errors.New("the user and the password must be one line each")
	}
	return nil
}

// LoadQAAccounts reads the test accounts; a missing file is none.
func (p Profile) LoadQAAccounts() ([]QAAccount, error) {
	b, err := os.ReadFile(p.QAPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f qaAccounts
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("reading %s: it is not valid JSON", p.QAPath()) // the parser's error can quote the file
	}
	var out []QAAccount
	for _, e := range f.Accounts {
		out = append(out, QAAccount(e))
	}
	return out, nil
}

func (p Profile) saveQAAccounts(accounts []QAAccount) error {
	if err := p.EnsureDir(); err != nil {
		return err
	}
	f := qaAccounts{Accounts: []qaEntry{}}
	for _, a := range accounts {
		f.Accounts = append(f.Accounts, qaEntry(a))
	}
	return writePrivate(p.QAPath(), f)
}

// SetQAAccount stores the account, replacing the one of the same project and codebase.
func (p Profile) SetQAAccount(q QAAccount) error {
	if err := q.Validate(); err != nil {
		return err
	}
	accounts, err := p.LoadQAAccounts()
	if err != nil {
		return err
	}
	for i, a := range accounts {
		if a.Project == q.Project && a.Codebase == q.Codebase {
			accounts[i] = q
			return p.saveQAAccounts(accounts)
		}
	}
	return p.saveQAAccounts(append(accounts, q))
}

// RemoveQAAccount forgets the account of exactly this project and codebase, and says whether there was one.
func (p Profile) RemoveQAAccount(project, codebase string) (bool, error) {
	accounts, err := p.LoadQAAccounts()
	if err != nil {
		return false, err
	}
	for i, a := range accounts {
		if a.Project == project && a.Codebase == codebase {
			return true, p.saveQAAccounts(append(accounts[:i], accounts[i+1:]...))
		}
	}
	return false, nil
}

// QAAccountFor is the account to test a codebase of a project with: the codebase's own, or else the project's.
func QAAccountFor(accounts []QAAccount, project, codebase string) (QAAccount, bool) {
	var whole QAAccount
	found := false
	for _, a := range accounts {
		if a.Project != project {
			continue
		}
		if a.Codebase == codebase {
			return a, true
		}
		if a.Codebase == "" {
			whole, found = a, true
		}
	}
	return whole, found
}
