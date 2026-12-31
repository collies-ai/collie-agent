package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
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
	if err := q.ValidateAppURL(); err != nil {
		return err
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

// ValidateAppURL says what is wrong with the app's address, never quoting it.
func (q QAAccount) ValidateAppURL() error {
	u, err := url.Parse(q.AppURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return errors.New("the app's address must be an http or https URL, e.g. https://staging.example.com")
	}
	if u.User != nil {
		return errors.New("the app's address must not have a user or a password in it")
	}
	return nil
}

// ownChrome is what qa-chrome.json holds: when the person confirmed, after the warning, that QA sessions may use their
// own Chrome. It has a file of its own so that nothing that saves other settings, maybe read before the person took it
// back, can write it again.
type ownChrome struct {
	ConfirmedAt time.Time `json:"confirmed_at"`
}

// OwnChromeSince is when the person let QA sessions use their own Chrome, or zero when they did not: also without a
// confirmation. It is read every time, so a change needs no restart, and nothing the server sends is part of it.
func (p Profile) OwnChromeSince() (time.Time, error) {
	b, err := os.ReadFile(p.OwnChromePath())
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	var c ownChrome
	if err := json.Unmarshal(b, &c); err != nil {
		return time.Time{}, fmt.Errorf("reading %s: %w", p.OwnChromePath(), err)
	}
	return c.ConfirmedAt, nil
}

// OwnChrome says whether QA sessions use the person's own Chrome. With a file that cannot be read they do not.
func (p Profile) OwnChrome() bool {
	since, err := p.OwnChromeSince()
	return err == nil && !since.IsZero()
}

// SetOwnChrome turns that on, as confirmed at a time, or off with the zero time.
func (p Profile) SetOwnChrome(confirmed time.Time) error {
	if confirmed.IsZero() {
		if err := os.Remove(p.OwnChromePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := p.EnsureDir(); err != nil {
		return err
	}
	return writePrivate(p.OwnChromePath(), ownChrome{ConfirmedAt: confirmed.UTC().Truncate(time.Second)})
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
	unlock, err := p.LockSecrets()
	if err != nil {
		return err
	}
	defer unlock()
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

// RemoveQAAccount forgets the account of exactly this project and codebase, with the sites it was allowed on, and says
// whether there was one.
func (p Profile) RemoveQAAccount(project, codebase string) (bool, error) {
	unlock, err := p.LockSecrets()
	if err != nil {
		return false, err
	}
	defer unlock()
	accounts, err := p.LoadQAAccounts()
	if err != nil {
		return false, err
	}
	for i, a := range accounts {
		if a.Project == project && a.Codebase == codebase {
			// The sites first: if that fails, the account is still there to try again.
			if err := p.forgetQASites(a); err != nil {
				return true, err
			}
			return true, p.saveQAAccounts(append(accounts[:i], accounts[i+1:]...))
		}
	}
	return false, nil
}

// Serves says whether checks of a QA use can sign in with the account. A use with no codebase takes checks of any codebase
// of its project, so an account of one codebase serves it too.
func (q QAAccount) Serves(project, codebase string) bool {
	return q.Project == project && (q.Codebase == "" || codebase == "" || q.Codebase == codebase)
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
