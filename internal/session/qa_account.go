package session

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/site"
)

// The names a QA session types for this machine's test account.
const (
	qaUsernameName = "QA_USERNAME"
	qaPasswordName = "QA_PASSWORD"
)

// QAValue is what poimo-agent types in place of a name the agent typed.
type QAValue struct {
	Name, Value string
	// Password is one that goes only in a password field, and never in a screenshot.
	Password bool
	// Sites are the only ones it is typed on.
	Sites []site.Site
	// Allow is the command with which a person allows another site, but for the site, its last word.
	Allow string
}

// String and GoString keep the value out of anything printed.
func (v QAValue) String() string   { return v.Name }
func (v QAValue) GoString() string { return "session.QAValue{" + v.Name + "}" }

// QAValues looks up what a session may type. It is asked before every call to the browser, and an error stops the call.
type QAValues interface {
	Values(ctx context.Context) ([]QAValue, error)
}

// QAProfileAccount is the test account qa.json has for exactly this project and codebase.
type QAProfileAccount struct {
	Profile           config.Profile
	Project, Codebase string

	account *config.QAAccount
}

// Values reads the account once: the redaction of the session's transcript knows only the one it started with. The sites
// a person allows count at once.
func (a *QAProfileAccount) Values(context.Context) ([]QAValue, error) {
	if a.account == nil {
		accounts, err := a.Profile.LoadQAAccounts()
		if err != nil {
			return nil, errors.New("the test accounts of this machine cannot be read")
		}
		i := slices.IndexFunc(accounts, func(q config.QAAccount) bool { return q.Project == a.Project && q.Codebase == a.Codebase })
		if i < 0 {
			return nil, errors.New("the test account is no longer on this machine")
		}
		if err := accounts[i].Validate(); err != nil {
			return nil, errors.New("the test account on this machine is not valid: " + err.Error())
		}
		a.account = &accounts[i]
	}
	own, err := site.Of(a.account.AppURL)
	if err != nil {
		return nil, errors.New("the test account's address on this machine is not valid")
	}
	sites, err := a.Profile.QASites(*a.account)
	if err != nil {
		return nil, errors.New("the sites allowed for the test account of this machine cannot be read")
	}
	sites = append([]site.Site{own}, slices.DeleteFunc(sites, func(s site.Site) bool { return s == own })...)
	allow := QAAllowSiteCommand(a.Profile, *a.account)
	return []QAValue{
		{Name: qaUsernameName, Value: a.account.Username, Sites: sites, Allow: allow},
		{Name: qaPasswordName, Value: a.account.Password, Password: true, Sites: sites, Allow: allow},
	}, nil
}

// QAAllowSiteCommand is how a person of this machine lets the account be typed on another site, which goes at its end.
func QAAllowSiteCommand(p config.Profile, q config.QAAccount) string {
	command := "poimo-agent qa allow-site"
	if !p.IsDefault() {
		command += " --profile " + p.Name
	}
	command += " --project " + shellWord(q.Project)
	if q.Codebase != "" {
		command += " --codebase " + shellWord(q.Codebase)
	}
	return command + " --site"
}

// shellWord is s as one word of a command a person copies.
func shellWord(s string) string {
	plain := func(c rune) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._-/:@", c)
	}
	if s != "" && !strings.ContainsFunc(s, func(c rune) bool { return !plain(c) }) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
