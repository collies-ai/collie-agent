// Package clones reaches the GitHub repositories poimo shares with this machine, using the machine's own GitHub login,
// when its owner allows it (config.json's clone_repos).
//
// Gate.Allow is the only place that decides whether a repository may be used. Every git and gh command and every GitHub
// request that checks or clones one takes the Repo only it can make, and asks the gate again right before it runs. The
// commands a session's start runs in a finished clone (Fetch) go by the clone's marker: the gate was asked when the
// session was accepted.
package clones

import (
	"errors"
	"regexp"
	"strings"
	"sync"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// Reasons a repository cannot be read or pushed to, as poimo knows them.
const (
	ReasonOff             = "off"
	ReasonOwnerNotAllowed = "owner_not_allowed"
	ReasonNoGh            = "no_gh"
	ReasonNoGhLogin       = "no_gh_login"
	ReasonNoAccess        = "no_access"
	ReasonReadOnly        = "read_only"
	ReasonArchived        = "archived"
	ReasonSSORequired     = "sso_required"
	ReasonNetwork         = "network"
	ReasonTimeout         = "timeout"
	ReasonNoDisk          = "no_disk"     // clones only
	ReasonInterrupted     = "interrupted" // clones only
	ReasonOther           = "other"
)

// errNotAllowed is what a command or request of a repository the gate does not allow (any more) returns.
var errNotAllowed = errors.New("the repository is not allowed on this machine")

// repoName is a GitHub repository name; validName also refuses "..", which it lets through.
var repoName = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]{0,99}$`)

// Gate knows the owner's setting and the codebases in poimo's latest answer. The zero Gate allows nothing.
type Gate struct {
	mu        sync.RWMutex
	setting   *config.CloneRepos
	codebases map[int64]string // codebase id → repo_full_name
}

// Repo is a repository Gate.Allow allowed. Its fields are private and the zero Repo is refused everywhere, so there is
// no other way to get one that works.
type Repo struct {
	gate        *Gate
	codebaseID  int64
	owner, name string
}

// SetSetting replaces the owner's setting.
func (g *Gate) SetSetting(s *config.CloneRepos) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.setting = s
}

// With is a gate with the same codebases and another setting, to ask about one that may not be in use yet.
func (g *Gate) With(s *config.CloneRepos) *Gate {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return &Gate{setting: s, codebases: g.codebases}
}

// SetCodebases replaces the shared codebases with poimo's latest answer.
func (g *Gate) SetCodebases(list []machine.Codebase) {
	codebases := make(map[int64]string, len(list))
	for _, c := range list {
		codebases[c.CodebaseID] = c.RepoFullName
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.codebases = codebases
}

// Allow says whether the repository of a codebase may be used now: the setting is on for its owner, and poimo still
// shares it. Otherwise it returns the zero Repo and the reason.
func (g *Gate) Allow(codebaseID int64) (repo Repo, reason string) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if !g.setting.Enabled() {
		return Repo{}, ReasonOff
	}
	fullName, shared := g.codebases[codebaseID]
	if !shared {
		return Repo{}, ReasonOther
	}
	owner, name, ok := splitName(fullName)
	if !ok {
		return Repo{}, ReasonOther
	}
	if !g.setting.Allows(owner) {
		return Repo{}, ReasonOwnerNotAllowed
	}
	return Repo{gate: g, codebaseID: codebaseID, owner: owner, name: name}, ""
}

// splitName splits "owner/name", refusing whatever could not be a GitHub repository: the parts go into URLs, git
// arguments and, for clones, paths.
func splitName(fullName string) (owner, name string, ok bool) {
	owner, name, ok = strings.Cut(fullName, "/")
	if !ok || !config.ValidGitHubOwner(owner) || !repoName.MatchString(name) || name == "." || strings.Contains(name, "..") ||
		strings.HasSuffix(strings.ToLower(name), ".git") {
		return "", "", false
	}
	return owner, name, true
}

// check asks the gate again: the setting or the codebases may have changed since it allowed r.
func (r Repo) check() error {
	if r.gate == nil {
		return errNotAllowed
	}
	if now, reason := r.gate.Allow(r.codebaseID); reason != "" || now != r {
		return errNotAllowed
	}
	return nil
}

// FullName is "owner/name".
func (r Repo) FullName() string { return r.owner + "/" + r.name }

// httpsURL and sshURL are the repository's addresses on github.com, built here and never taken from poimo.
func (r Repo) httpsURL() string { return httpsURL(r.FullName()) }
func (r Repo) sshURL() string   { return sshURL(r.FullName()) }

func httpsURL(fullName string) string { return "https://github.com/" + fullName + ".git" }
func sshURL(fullName string) string   { return "git@github.com:" + fullName + ".git" }
