// Package config resolves where a profile keeps its files and reads and writes them: the credentials from pairing
// (0600) and the state the running service leaves for `poimo-agent status`.
//
// Every profile is isolated: its own directory, credential and service name. The default profile is the one
// instance per OS user; `--profile <name>` is the opt-in second instance.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// DefaultServer is the collie instance poimo-agent pairs with unless --server says otherwise. A machine paired before
// keeps the server it paired with (credentials.json); collies.sh still serves it.
const DefaultServer = "https://poimo.ai"

// DefaultProfile is the profile used when --profile is not given.
const DefaultProfile = "default"

// AppName is the base name of directories and services.
const AppName = "poimo-agent"

// LegacyAppName is the name before the rename to poimo-agent (goal 255). A profile directory made by collie-agent is
// still used where it is (see Resolve), and its environment variables are still read (see Getenv).
const LegacyAppName = "collie-agent"

// Getenv reads one of poimo-agent's own settings from the environment: POIMO_AGENT_<key>, or the COLLIE_AGENT_<key> an
// older install or service set. key is e.g. "CONFIG_DIR".
func Getenv(key string) string {
	if v := os.Getenv("POIMO_AGENT_" + key); v != "" {
		return v
	}
	return os.Getenv("COLLIE_AGENT_" + key)
}

const (
	credentialsFile = "credentials.json"
	pendingFile     = "pairing.json"
	pairLockFile    = "pair.lock"
	stateFile       = "state.json"
	lockFile        = "run.lock"
	qaFile          = "qa.json"
	qaSitesFile     = "qa-sites.json"
	ownChromeFile   = "qa-chrome.json"
	storeFile       = "secret-store.json"
	passkeysFile    = "passkeys.json"
	secretsFile     = "secrets.json"
	secretsLockFile = "secrets.lock"
	browserDir      = "browser"
)

var profileFormat = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ValidateProfile accepts lowercase letters, digits and dashes (at most 32), so the name is safe in paths and
// service names.
func ValidateProfile(name string) error {
	if !profileFormat.MatchString(name) {
		return fmt.Errorf("invalid profile %q: use lowercase letters, digits and dashes (at most 32)", name)
	}
	return nil
}

// Profile is a named, isolated instance of poimo-agent.
type Profile struct {
	Name string
	// Dir holds the credentials, the state and the run lock. Created 0700.
	Dir string
	// ReposDir is where poimo-agent keeps its own clones: outside Dir, because they are data and can be big.
	ReposDir string
}

// IsDefault reports whether this is the default profile.
func (p Profile) IsDefault() bool { return p.Name == DefaultProfile }

// Suffix is "" for the default profile and "-<name>" otherwise, appended to directory and service names.
func (p Profile) Suffix() string {
	if p.IsDefault() {
		return ""
	}
	return "-" + p.Name
}

// CredentialsPath is the 0600 file with the machine id and token.
func (p Profile) CredentialsPath() string { return filepath.Join(p.Dir, credentialsFile) }

// PendingPairingPath is the 0600 file with the pairing request waiting for the person's approval.
func (p Profile) PendingPairingPath() string { return filepath.Join(p.Dir, pendingFile) }

// PairLockPath is the file `pair` locks so only one of them polls for a profile's request.
func (p Profile) PairLockPath() string { return filepath.Join(p.Dir, pairLockFile) }

// StatePath is where `run` records its last heartbeat and error.
func (p Profile) StatePath() string { return filepath.Join(p.Dir, stateFile) }

// LockPath is the file `run` locks so only one instance of a profile runs.
func (p Profile) LockPath() string { return filepath.Join(p.Dir, lockFile) }

// QAPath is the 0600 file with the test accounts of the QA sessions.
func (p Profile) QAPath() string { return filepath.Join(p.Dir, qaFile) }

// QASitesPath is the 0600 file with the other sites each test account may be typed on.
func (p Profile) QASitesPath() string { return filepath.Join(p.Dir, qaSitesFile) }

// StorePath is the 0600 file that says where the passwords of named accounts are kept and which there are, with no password.
func (p Profile) StorePath() string { return filepath.Join(p.Dir, storeFile) }

// PasskeysPath is the 0600 file that says which passkeys of named accounts there are, with no key.
func (p Profile) PasskeysPath() string { return filepath.Join(p.Dir, passkeysFile) }

// SecretsPath is the 0600 file with those passwords and keys, on a machine that keeps them in a file.
func (p Profile) SecretsPath() string { return filepath.Join(p.Dir, secretsFile) }

// OwnChromePath is the 0600 file with the person's consent to QA sessions in their own Chrome.
func (p Profile) OwnChromePath() string { return filepath.Join(p.Dir, ownChromeFile) }

// BrowserDir is where `browser install` puts the QA browser.
func (p Profile) BrowserDir() string { return filepath.Join(p.Dir, browserDir) }

// ChromeLockPath is the file a QA session in the person's Chrome locks: there is one Chrome for every profile.
func ChromeLockPath() (string, error) {
	base, err := baseDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, ".poimo-agent-chrome.lock"), nil
}

// Resolve returns the profile's paths. The base directory is $POIMO_AGENT_CONFIG_DIR (or $COLLIE_AGENT_CONFIG_DIR)
// when set, otherwise $XDG_CONFIG_HOME or ~/.config. The default profile lives in <base>/poimo-agent, another in
// <base>/poimo-agent-<name>. A profile collie-agent made before the rename (<base>/collie-agent[-<name>]) stays where
// it is, with no poimo-agent one next to it: it is not moved, because a suspended session's working directory, which
// its transcript is keyed by, lives inside it.
func Resolve(name string) (Profile, error) {
	if name == "" {
		name = DefaultProfile
	}
	if err := ValidateProfile(name); err != nil {
		return Profile{}, err
	}
	base, err := baseDir()
	if err != nil {
		return Profile{}, err
	}
	p := Profile{Name: name}
	p.Dir = filepath.Join(base, AppName+p.Suffix())
	if legacy := filepath.Join(base, LegacyAppName+p.Suffix()); !exists(p.Dir) && exists(legacy) {
		p.Dir = legacy
	}
	if p.ReposDir, err = reposDir(p, base); err != nil {
		return Profile{}, err
	}
	return p, nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// BaseDir is the directory profiles live in: $POIMO_AGENT_CONFIG_DIR (or $COLLIE_AGENT_CONFIG_DIR) when set, otherwise
// $XDG_CONFIG_HOME or ~/.config. Commands that need no profile (`ship`) keep their state under <base>/poimo-agent.
func BaseDir() (string, error) { return baseDir() }

func baseDir() (string, error) {
	if d := Getenv("CONFIG_DIR"); d != "" {
		return filepath.Abs(d)
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" && filepath.IsAbs(d) {
		return d, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot find the home directory: %w", err)
	}
	return filepath.Join(home, ".config"), nil
}

// reposDir is <data>/poimo-agent[-<profile>]/repos, where <data> is $POIMO_AGENT_DATA_DIR when set, otherwise
// $XDG_DATA_HOME or ~/.local/share. Every config directory has a "default" profile, so one that is not ~/.config adds a
// short hash of its path: two agents never share a clone.
func reposDir(p Profile, base string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot find the home directory: %w", err)
	}
	data := filepath.Join(home, ".local", "share")
	if d := Getenv("DATA_DIR"); d != "" {
		if data, err = filepath.Abs(d); err != nil {
			return "", err
		}
	} else if d := os.Getenv("XDG_DATA_HOME"); d != "" && filepath.IsAbs(d) {
		data = filepath.Clean(d)
	}
	name := AppName + p.Suffix()
	if filepath.Clean(base) != filepath.Join(home, ".config") {
		sum := sha256.Sum256([]byte(filepath.Clean(base)))
		name += "." + hex.EncodeToString(sum[:4]) // no profile name has a dot
	}
	return filepath.Join(data, name, "repos"), nil
}

// EnsureDir creates the profile directory with 0700 and tightens it if it already existed.
func (p Profile) EnsureDir() error {
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(p.Dir, 0o700)
}

// NormalizeServer checks a collie URL and strips its trailing slash. It must be https, except for a local server
// (localhost, 127.0.0.1, ::1) used in development.
func NormalizeServer(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid server URL %q", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if h := u.Hostname(); h != "localhost" && h != "127.0.0.1" && h != "::1" {
			return "", fmt.Errorf("server URL %q must use https", raw)
		}
	default:
		return "", fmt.Errorf("server URL %q must use https", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("server URL %q must not have a query or fragment", raw)
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/"), nil
}

// Credentials is what pairing returns: the machine and its long-lived token, plus the server they belong to.
type Credentials struct {
	Server       string    `json:"server"`
	MachineID    string    `json:"machine_id"`
	MachineToken string    `json:"machine_token"`
	Name         string    `json:"name,omitempty"`
	PairedAt     time.Time `json:"paired_at"`
}

// ErrNotPaired means the profile has no credentials yet.
var ErrNotPaired = errors.New("not paired: run `poimo-agent pair` first")

// LoadCredentials reads the profile's credentials, or returns ErrNotPaired.
func (p Profile) LoadCredentials() (*Credentials, error) {
	b, err := os.ReadFile(p.CredentialsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotPaired
	}
	if err != nil {
		return nil, err
	}
	var c Credentials
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("reading %s: %w", p.CredentialsPath(), err)
	}
	if c.MachineToken == "" || c.Server == "" {
		return nil, ErrNotPaired
	}
	return &c, nil
}

// SaveCredentials writes the credentials with 0600, atomically, so the token is never readable by other users,
// not even for a moment.
func (p Profile) SaveCredentials(c *Credentials) error {
	if err := p.EnsureDir(); err != nil {
		return err
	}
	return writePrivate(p.CredentialsPath(), c)
}

// DeleteCredentials forgets the pairing. A missing file is not an error.
func (p Profile) DeleteCredentials() error {
	err := os.Remove(p.CredentialsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// PendingPairing is a pairing request the person has not answered yet. `pair` saves it so that running it again, after
// it was stopped while it waited, goes on with the same link and code. DeviceCode is a secret: whoever has it gets the
// machine's token once the request is approved.
type PendingPairing struct {
	Server string `json:"server"`
	// Name is the machine name the request was made with.
	Name                    string `json:"name"`
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete,omitempty"`
	// ExpiresAt is when the code stops being valid (zero when the server did not say).
	ExpiresAt time.Time `json:"expires_at"`
	// IntervalSeconds and NextPollAt are the polling schedule: a `pair` that goes on with the request keeps to it, since
	// the server counts the polls of all of them together.
	IntervalSeconds int       `json:"interval_seconds"`
	NextPollAt      time.Time `json:"next_poll_at"`
	// CloneRepos is what `pair --clone` said, nil without it: the person was told that before the link, so a `pair` that
	// goes on with the request saves it too.
	CloneRepos *CloneRepos `json:"clone_repos,omitempty"`
}

// LoadPendingPairing reads the saved pairing request; nil when there is none.
func (p Profile) LoadPendingPairing() (*PendingPairing, error) {
	b, err := os.ReadFile(p.PendingPairingPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r PendingPairing
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("reading %s: %w", p.PendingPairingPath(), err)
	}
	return &r, nil
}

// SavePendingPairing writes the pairing request with 0600, atomically.
func (p Profile) SavePendingPairing(r *PendingPairing) error {
	if err := p.EnsureDir(); err != nil {
		return err
	}
	return writePrivate(p.PendingPairingPath(), r)
}

// DeletePendingPairing forgets the saved pairing request. A missing file is not an error.
func (p Profile) DeletePendingPairing() error {
	err := os.Remove(p.PendingPairingPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// State is what `run` leaves behind for `status`: when it last reached collie and what went wrong.
type State struct {
	PID             int       `json:"pid,omitempty"`
	StartedAt       time.Time `json:"started_at,omitempty"`
	LastHeartbeatAt time.Time `json:"last_heartbeat_at,omitempty"`
	BindingsVersion string    `json:"bindings_version,omitempty"`
	LastError       string    `json:"last_error,omitempty"`
	LastErrorAt     time.Time `json:"last_error_at,omitempty"`
	// Revoked is set when collie answered 401: the machine was revoked or its token is invalid.
	Revoked bool `json:"revoked,omitempty"`
	// MachineID is the machine the state is about, so a new pairing does not inherit an old "revoked".
	MachineID string `json:"machine_id,omitempty"`
	// Connection is how dispatches arrive now: "cable", "long-poll" or "" (not connected).
	Connection string `json:"connection,omitempty"`
	// Bindings are the bindings as this machine serves them, with why one is refused.
	Bindings []BindingState `json:"bindings,omitempty"`
	// Repos is how many repos matching a codebase the last inventory reported.
	Repos int `json:"repos,omitempty"`
	// Skipped are the folders the last inventory left out and why (blocked, git config unreadable, root missing).
	Skipped []SkippedFolder `json:"skipped,omitempty"`
	// Git is the last check of git as the running agent's sessions use it (nil before the first one).
	Git *GitState `json:"git,omitempty"`
	// Gh is the last check of gh and its stack extension, as the running agent's sessions use them (nil before the
	// first one).
	Gh *GhState `json:"gh,omitempty"`
	// Agents are the agent CLIs this version can run, as the running agent last saw each one.
	Agents []AgentState `json:"agents,omitempty"`
	// RepoAccess is what the running agent last found it can do in each shared repository, for `clones`.
	RepoAccess []RepoAccessState `json:"repo_access,omitempty"`
	// Clones are poimo-agent's own clones for the managed uses, for `clones` and `status`.
	Clones []CloneState `json:"clones,omitempty"`
	// FailedClones are the attempts given up on, for the next run: they wait for a newer one. They are apart from Clones,
	// which only has what poimo wants now.
	FailedClones []FailedClone `json:"failed_clones,omitempty"`
	// Browser is the running agent's last check of the QA browser (nil before the first one).
	Browser *BrowserState `json:"browser,omitempty"`
	// Running are the sessions running now.
	Running []string `json:"running,omitempty"`
	// Resumed are the sessions the last run left that this one resumed, or could not.
	Resumed []ResumedSession `json:"resumed,omitempty"`
}

// SkippedFolder is a folder discovery left out: Source is where it came from (root, claude, codex, scan).
type SkippedFolder struct {
	Path   string `json:"path"`
	Source string `json:"source,omitempty"`
	Reason string `json:"reason"`
}

// GitState is the running agent's last git check: Error is "" when git works.
type GitState struct {
	Path      string    `json:"path,omitempty"`
	Version   string    `json:"version,omitempty"`
	Error     string    `json:"error,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// GhState is the running agent's last gh check: Error is "" when gh runs, Stack whether github/gh-stack is installed.
type GhState struct {
	Path      string    `json:"path,omitempty"`
	Version   string    `json:"version,omitempty"`
	Stack     bool      `json:"stack,omitempty"`
	Error     string    `json:"error,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// BrowserState is the running agent's last check of the QA browser: Reason is "" when it works, Message what the check
// said. Like the rest of the state it stays on this machine.
type BrowserState struct {
	Reason    string    `json:"reason,omitempty"`
	Message   string    `json:"message,omitempty"`
	Engine    string    `json:"engine"`
	Version   string    `json:"version,omitempty"`
	Node      string    `json:"node,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// AgentState is one agent CLI on this machine: whether it is installed, whether it can log in ("ok", "failed" or "" while
// unknown, with what it said) and why poimo-agent runs no session of it though it is installed (Blocked).
type AgentState struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Version   string `json:"version,omitempty"`
	Login     string `json:"login,omitempty"`
	Message   string `json:"message,omitempty"`
	Blocked   string `json:"blocked,omitempty"`
}

// RepoAccessState is one shared repository in the state file: Read and Push are yes, no or unknown, and Reason why one of
// them is not yes. SSOLink, GitHub's link to authorize the login for the organization, works for one hour and is only for
// the person at this machine: it is never sent to poimo.
type RepoAccessState struct {
	CodebaseID int64     `json:"codebase_id"`
	Repo       string    `json:"repo"`
	Read       string    `json:"read"`
	Push       string    `json:"push"`
	Reason     string    `json:"reason,omitempty"`
	CheckedAt  time.Time `json:"checked_at"`
	SSOLink    string    `json:"sso_link,omitempty"`
}

// CloneState is poimo-agent's own clone of a codebase's repository: State is cloning, ready or failed, and Reason why it
// failed or is being tried again. Folder (once ready) and Former, the repository's earlier names on GitHub, stay on this
// machine.
type CloneState struct {
	CodebaseID int64     `json:"codebase_id"`
	Repo       string    `json:"repo"`
	Attempt    int64     `json:"attempt"`
	State      string    `json:"state"`
	Reason     string    `json:"reason,omitempty"`
	At         time.Time `json:"at"`
	Folder     string    `json:"folder,omitempty"`
	Former     []string  `json:"former,omitempty"`
}

// FailedClone is an attempt to clone a codebase's repository that failed for good.
type FailedClone struct {
	CodebaseID int64  `json:"codebase_id"`
	Repo       string `json:"repo"`
	Attempt    int64  `json:"attempt"`
	Reason     string `json:"reason"`
}

// ResumedSession is a session found at startup: Status is resuming, resumed or failed (with the Reason).
type ResumedSession struct {
	SessionID int64     `json:"session_id"`
	Status    string    `json:"status"`
	Reason    string    `json:"reason,omitempty"`
	At        time.Time `json:"at"`
}

// BindingState is one binding in the state file.
type BindingState struct {
	RunnerID int64  `json:"runner_id"`
	Project  string `json:"project"`
	Codebase string `json:"codebase"`
	Folder   string `json:"folder"`
	Purpose  string `json:"purpose,omitempty"`
	// Environment is the environment an ops binding operates (empty for the other purposes).
	Environment string `json:"environment,omitempty"`
	Pinned      bool   `json:"pinned,omitempty"`
	// Managed says it works in poimo-agent's own clone.
	Managed bool   `json:"managed,omitempty"`
	Refused string `json:"refused,omitempty"`
	// PermissionMode is the mode the binding runs in, and PermissionFrom where it comes from (collie, machine, pin).
	PermissionMode string `json:"permission_mode,omitempty"`
	PermissionFrom string `json:"permission_from,omitempty"`
	// FullLowered says poimo asked for full and the binding runs in auto: only config.json can set full.
	FullLowered bool `json:"full_lowered,omitempty"`
}

// LoadState reads the state; a missing file is an empty state.
func (p Profile) LoadState() (*State, error) {
	b, err := os.ReadFile(p.StatePath())
	if errors.Is(err, os.ErrNotExist) {
		return &State{}, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return &State{}, nil //nolint:nilerr // a corrupt state file is rewritten by the next heartbeat
	}
	return &s, nil
}

// SaveState writes the state (0600, atomically).
func (p Profile) SaveState(s *State) error {
	if err := p.EnsureDir(); err != nil {
		return err
	}
	return writePrivate(p.StatePath(), s)
}

// WritePrivate writes v as JSON with 0600, atomically.
func WritePrivate(path string, v any) error { return writePrivate(path, v) }

func writePrivate(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
