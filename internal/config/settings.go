package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const settingsFile = "config.json"

// Settings is the profile's local config file (config.json). The machine has the last word: these override what
// collie sends.
type Settings struct {
	// RootFolders are the only places poimo-agent looks for repos and the only places a binding's folder may be.
	RootFolders []string `json:"root_folders"`
	// Discover lists where else repos are found, by the person's consent at pairing: "claude" (the folders Claude Code
	// trusts) and "codex" (the projects Codex trusts). Those exact repo folders are then allowed like root folders,
	// never their children. Absent (nil) means the person was never asked; an empty list means they said no.
	Discover *[]string `json:"discover,omitempty"`
	// MaxConcurrency is the machine-wide limit of sessions at once (0: the default).
	MaxConcurrency int `json:"max_concurrency,omitempty"`
	// PermissionMode, when set, is the permission mode of every binding on this machine, whatever collie says: auto,
	// full or plan. A binding's pin can still set its own.
	PermissionMode string `json:"permission_mode,omitempty"`
	// SessionSetup runs a command in a session's worktree before its agent starts, by the dispatch's purpose (code,
	// research, reviewer, qa-browser): e.g. give the reviewer its own git and GitHub identity. A command that fails
	// stops the session before the agent runs.
	SessionSetup map[string]string `json:"session_setup,omitempty"`
	// RepoSetup turns on, for every repo or for some, the setup command a repo has in its own .poimo/agent.json: it runs
	// in a session's worktree after SessionSetup and before the agent starts. It is the repo's code, run as this user
	// outside the agent's sandbox, so it is off until the machine's owner turns it on here.
	RepoSetup RepoSetup `json:"repo_setup,omitzero"`
	// CloneRepos lets poimo-agent use this machine's GitHub login on the repositories poimo shares with it, all of them or
	// those of some owners. nil (absent) is off. Only commands the owner runs here write it, never an update.
	CloneRepos *CloneRepos `json:"clone_repos,omitempty"`
	// PhoneNotifications lets Claude Code sessions push to the person's phone (Remote Control). Off by default: every
	// session collie starts would otherwise notify, and the person follows them in collie.
	PhoneNotifications bool `json:"phone_notifications,omitempty"`
	// RemoteControl starts Claude Code sessions with Remote Control (--remote-control), so they show in
	// claude.ai/code and the mobile app and collie gets each session's link. Off by default.
	RemoteControl bool `json:"remote_control,omitempty"`
	// Bindings pins or overrides collie's bindings, matched by runner_id or by project + codebase (+ purpose).
	Bindings []PinnedBinding `json:"bindings,omitempty"`
}

// PinnedBinding overrides the fields it sets on the matching binding from collie. Disabled turns that binding off on
// this machine whatever collie says. Purpose and Environment only narrow a match by project + codebase (an ops
// binding is one per codebase × environment); they are never overridden.
type PinnedBinding struct {
	RunnerID    int64  `json:"runner_id,omitempty"`
	Project     string `json:"project,omitempty"`
	Codebase    string `json:"codebase,omitempty"`
	Purpose     string `json:"purpose,omitempty"`
	Environment string `json:"environment,omitempty"`
	Folder      string `json:"folder,omitempty"`
	// Agents pins the agents of each purpose this binding may run (claude, codex, grok, agy): one agent ("code": "codex")
	// or a list ("code": ["codex", "claude"]). The first is the one it runs when collie names none, or names one the pin
	// leaves out.
	Agents         map[string]AgentPin `json:"agents,omitempty"`
	PermissionMode string              `json:"permission_mode,omitempty"`
	MaxConcurrency int                 `json:"max_concurrency,omitempty"`
	Disabled       bool                `json:"disabled,omitempty"`
}

// AgentPin is the agents a pin allows for one purpose, first the one it prefers. In config.json it is a string (one
// agent, as before lists were allowed) or an array of strings. An empty string (or an empty array) is an explicit
// override that allows no agent: the binding declines that purpose, as an empty agent did before lists. It decodes
// to an empty, non-nil AgentPin, so it is told apart from a purpose the pin does not name.
type AgentPin []string

// UnmarshalJSON reads a string or an array of strings.
func (p *AgentPin) UnmarshalJSON(data []byte) error {
	var one string
	if err := json.Unmarshal(data, &one); err == nil {
		if one == "" {
			*p = AgentPin{}
		} else {
			*p = AgentPin{one}
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return fmt.Errorf("an agents pin is an agent name or a list of them: %w", err)
	}
	out := AgentPin{}
	for _, a := range many {
		if a != "" && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	*p = out
	return nil
}

// MarshalJSON writes a single agent, or none, as a string, so a config written before lists were allowed keeps its
// shape.
func (p AgentPin) MarshalJSON() ([]byte, error) {
	switch len(p) {
	case 0:
		return json.Marshal("")
	case 1:
		return json.Marshal(p[0])
	}
	return json.Marshal([]string(p))
}

// Primary is the agent the pin prefers ("" for an empty pin).
func (p AgentPin) Primary() string {
	if len(p) == 0 {
		return ""
	}
	return p[0]
}

// RepoSetup is the repos whose own setup command may run on this machine. In config.json it is true (all of them) or a
// list of GitHub repos ("owner/name"); absent, false or an empty list is none.
type RepoSetup struct {
	All   bool
	Repos []string // lowercase
}

// UnmarshalJSON reads a boolean or an array of "owner/name". Anything else is an error rather than a silent off.
func (r *RepoSetup) UnmarshalJSON(data []byte) error {
	var all bool
	if err := json.Unmarshal(data, &all); err == nil {
		*r = RepoSetup{All: all}
		return nil
	}
	var repos []string
	if err := json.Unmarshal(data, &repos); err != nil {
		return errors.New(`repo_setup is true, false or a list of repos ("owner/name")`)
	}
	var out RepoSetup
	for _, repo := range repos {
		name := strings.ToLower(strings.TrimSpace(repo))
		owner, rest, ok := strings.Cut(name, "/")
		if !ok || owner == "" || rest == "" || strings.ContainsAny(rest, "/:") || strings.Contains(owner, ":") {
			return fmt.Errorf("repo_setup: %q is not a GitHub repo as \"owner/name\"", repo)
		}
		if !slices.Contains(out.Repos, name) {
			out.Repos = append(out.Repos, name)
		}
	}
	*r = out
	return nil
}

// MarshalJSON writes what UnmarshalJSON reads.
func (r RepoSetup) MarshalJSON() ([]byte, error) {
	if r.All || len(r.Repos) == 0 {
		return json.Marshal(r.All)
	}
	return json.Marshal(r.Repos)
}

// IsZero says whether it is off for every repo.
func (r RepoSetup) IsZero() bool { return !r.All && len(r.Repos) == 0 }

// Equal says whether both turn on the same repos.
func (r RepoSetup) Equal(o RepoSetup) bool { return r.All == o.All && slices.Equal(r.Repos, o.Repos) }

// For says whether it is on for a repo ("owner/name"; "" is a clone whose origin is no GitHub repo, on only with All).
func (r RepoSetup) For(repo string) bool {
	return r.All || (repo != "" && slices.Contains(r.Repos, strings.ToLower(repo)))
}

// DiscoverSources are the sources Discover accepts.
var DiscoverSources = []string{"claude", "codex"}

// DiscoverFrom returns the discovery sources the person allowed (none when never asked or answered no).
func (s *Settings) DiscoverFrom() []string {
	if s == nil || s.Discover == nil {
		return nil
	}
	return *s.Discover
}

// ParseDiscover reads a --discover value: a comma-separated list of DiscoverSources, or "none".
func ParseDiscover(v string) ([]string, error) {
	v = strings.TrimSpace(v)
	if v == "none" {
		return []string{}, nil
	}
	out := []string{}
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if !slices.Contains(DiscoverSources, part) {
			return nil, fmt.Errorf("discover %q is not one of %s, or none", part, strings.Join(DiscoverSources, ", "))
		}
		if !slices.Contains(out, part) {
			out = append(out, part)
		}
	}
	return out, nil
}

// PermissionModes are the modes a binding can run in: auto (the agent works on its own inside the worktree and asks
// before anything risky), full (no prompts and no sandbox) and plan (read-only).
var PermissionModes = []string{"auto", "full", "plan"}

// validPermissionMode reports whether mode is empty (not set) or one of PermissionModes. A typo is an error rather
// than a silent default: the local config is where the person narrows what agents may do.
func validPermissionMode(mode string) bool {
	return mode == "" || slices.Contains(PermissionModes, mode)
}

// SettingsPath is the profile's config.json.
func (p Profile) SettingsPath() string { return filepath.Join(p.Dir, settingsFile) }

// LoadSettings reads config.json; a missing file is empty settings. Root folders are expanded (~) and made absolute.
func (p Profile) LoadSettings() (*Settings, error) {
	b, err := os.ReadFile(p.SettingsPath())
	if errors.Is(err, os.ErrNotExist) {
		return &Settings{}, nil
	}
	if err != nil {
		return nil, err
	}
	var s Settings
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("reading %s: %w", p.SettingsPath(), err)
	}
	if s.CloneRepos == nil {
		// encoding/json reads a null like a missing key, and only a missing one is an owner who was never asked.
		var raw struct {
			CloneRepos json.RawMessage `json:"clone_repos"`
		}
		if err := json.Unmarshal(b, &raw); err == nil && raw.CloneRepos != nil {
			s.CloneRepos = &CloneRepos{Invalid: raw.CloneRepos}
		}
	}
	if s.MaxConcurrency < 0 {
		return nil, fmt.Errorf("%s: max_concurrency must not be negative", p.SettingsPath())
	}
	if !validPermissionMode(s.PermissionMode) {
		return nil, fmt.Errorf("%s: permission_mode %q is not one of %s", p.SettingsPath(), s.PermissionMode, strings.Join(PermissionModes, ", "))
	}
	for _, b := range s.Bindings {
		if !validPermissionMode(b.PermissionMode) {
			return nil, fmt.Errorf("%s: binding permission_mode %q is not one of %s", p.SettingsPath(), b.PermissionMode, strings.Join(PermissionModes, ", "))
		}
	}
	for _, d := range s.DiscoverFrom() {
		if !slices.Contains(DiscoverSources, d) {
			return nil, fmt.Errorf("%s: discover %q is not one of %s", p.SettingsPath(), d, strings.Join(DiscoverSources, ", "))
		}
	}
	roots := make([]string, 0, len(s.RootFolders))
	for _, r := range s.RootFolders {
		abs, err := ExpandPath(r)
		if err != nil {
			return nil, fmt.Errorf("%s: root folder %q: %w", p.SettingsPath(), r, err)
		}
		roots = append(roots, abs)
	}
	s.RootFolders = roots
	return &s, nil
}

// SaveSettings writes config.json (0600).
func (p Profile) SaveSettings(s *Settings) error {
	if err := p.EnsureDir(); err != nil {
		return err
	}
	return writePrivate(p.SettingsPath(), s)
}

// ExpandPath turns ~ and relative paths into a clean absolute path.
func ExpandPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("empty path")
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~"))
	}
	return filepath.Abs(path)
}
