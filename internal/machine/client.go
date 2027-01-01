// Package machine is the client of collie's machine API (/machine/v1), authenticated with the machine token.
package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// ErrRevoked means collie answered 401: the machine was revoked in collie or its token is invalid. Retrying cannot
// fix it; the machine has to be paired again.
var ErrRevoked = errors.New("collie rejected the machine token (401): the machine was revoked or its token is invalid; run `poimo-agent pair --force` to pair it again")

// Agent is a coding-agent CLI found on this machine.
type Agent struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// Heartbeat is the body of POST /machine/v1/heartbeat.
type Heartbeat struct {
	Version        string  `json:"version"`
	OS             string  `json:"os"`
	MaxConcurrency int     `json:"max_concurrency"`
	Agents         []Agent `json:"agents"`
	// SupportedAgents are the agents this version can run, installed or not: one in it and not in Agents is not
	// installed here, while one in neither needs a newer poimo-agent.
	SupportedAgents []string `json:"supported_agents"`
	// AgentPurposes are the purposes this version runs with each agent that does not take all of them: collie offers such
	// an agent no other work. Always sent; an agent that is not in it has no such limit.
	AgentPurposes map[string][]string `json:"agent_purposes"`
	Running       []string            `json:"running"`
	// RootsCount is how many root folders are configured. Always sent (no omitempty): 0 means "no roots", while
	// collie reads a missing value (an older agent) as unknown.
	RootsCount int `json:"roots_count"`
	// SelfUpdate says whether this binary can replace itself when collie asks (nil: not said, as an older agent).
	SelfUpdate *SelfUpdate `json:"self_update,omitempty"`
	// BusySessions are the running sessions whose agent stopped its turn while a background command it started still
	// runs: collie keeps the lease of the task each holds alive (up to its cap). Always sent, [] for none.
	BusySessions []BusySession `json:"busy_sessions"`
	// AgentAuth is each agent CLI's login state as poimo-agent last saw it (a session that could not log in, or a
	// login check): collie offers no work an agent with status failed would run until it reports ok again. Omitted
	// until an agent was checked.
	AgentAuth []AgentAuth `json:"agent_auth,omitempty"`
	// AgentLimits are the agents whose usage limit is in force on this machine: collie offers no work such an agent
	// would run until its resets_at. Always sent, [] for none.
	AgentLimits []AgentLimit `json:"agent_limits"`
	// Capabilities says what this poimo-agent supports, so collie only sends what it can handle. Always sent.
	Capabilities Capabilities `json:"capabilities"`
	// AllowedAgents are the binding × purpose pairs whose local agents pin narrows what collie configured, with the
	// agents this machine will run: collie dispatches only those there. Always sent, [] when nothing is narrowed.
	AllowedAgents []AllowedAgents `json:"allowed_agents"`
	// PermissionModes is the mode each binding this machine serves really runs in, after its local config. Always sent,
	// [] for none.
	PermissionModes []PermissionMode `json:"permission_modes"`
	// AgentUsage is where each agent stands against its plan on this machine (plan, near its limit, on credit) and
	// how its sessions are billed: collie moves work away from an agent on credit. Always sent, [] when unknown.
	AgentUsage []AgentUsage `json:"agent_usage"`
	// AgentAccounts is the account each agent is signed in to, as an opaque key hashed with collie's
	// account_key_salt: collie shares limits and usage across the owner's machines on the same account. nil (no salt
	// yet, an older collie) leaves the field out, which keeps collie's stored keys; [] says no agent has one.
	AgentAccounts []AgentAccount `json:"agent_accounts,omitzero"`
	// ManagedClones is config.json's clone_repos as poimo may know it: on or off, never the owners. Always sent.
	ManagedClones ManagedClones `json:"managed_clones"`
	// RepoAccess is what this machine can do in each shared repository, the full list every time. nil (nothing known yet
	// since it started) leaves the field out; a repository whose first check is not finished is left out of the list.
	RepoAccess []RepoAccess `json:"repo_access,omitzero"`
	// Clones is poimo-agent's own clone of each codebase with a managed use, the full list every time. nil (not known yet
	// since it started) leaves the field out: poimo takes a clone that is not in the list for one that is not ready.
	Clones []Clone `json:"clones,omitzero"`
	// Browser is whether the browser of this machine's QA sessions works. A heartbeat without it clears what collie
	// stored. It carries no free text, path, app address or account.
	Browser *BrowserStatus `json:"browser,omitempty"`
}

// ManagedClones is whether the machine's owner lets poimo-agent use its GitHub login on the shared repositories.
type ManagedClones struct {
	Enabled bool `json:"enabled"`
}

// RepoAccess is whether this machine can read and push to a codebase's repository: yes, no or unknown, and why one of
// them is not yes ("" when both are), as one of the clones package's reasons. RepoFullName is the name poimo gave.
type RepoAccess struct {
	CodebaseID   int64     `json:"codebase_id"`
	RepoFullName string    `json:"repo_full_name"`
	Read         string    `json:"read"`
	Push         string    `json:"push"`
	Reason       string    `json:"reason"`
	CheckedAt    time.Time `json:"checked_at"`
}

// States of a Clone. CloneFailed is final for its attempt: while poimo-agent tries again by itself it is CloneCloning.
const (
	CloneCloning = "cloning"
	CloneReady   = "ready"
	CloneFailed  = "failed"
)

// Clone is poimo-agent's own clone of a codebase's repository: the CloneAttempt of the use it answers, its state, and why
// it failed (or is being tried again), as one of the clones package's reasons. It never says where the clone is.
type Clone struct {
	CodebaseID   int64     `json:"codebase_id"`
	RepoFullName string    `json:"repo_full_name"`
	Attempt      int64     `json:"attempt"`
	State        string    `json:"state"`
	Reason       string    `json:"reason"`
	At           time.Time `json:"at"`
}

// Statuses of BrowserStatus.
const (
	BrowserOK       = "ok"
	BrowserFailed   = "failed"
	BrowserChecking = "checking"
)

// BrowserStatus is the QA browser as last checked: Status ok, failed or checking (no check yet, or the last good one is
// too old to count); Reason why it failed, one of discovery's Browser reasons, and null otherwise; Engine playwright or
// chrome; CheckedAt when it was last checked (ISO 8601 UTC, null before the first check), for display only.
type BrowserStatus struct {
	Status    string     `json:"status"`
	Reason    *string    `json:"reason"`
	Engine    string     `json:"engine"`
	CheckedAt *time.Time `json:"checked_at"`
}

// AgentAccount is an agent's account key (32 lowercase hex characters, never a raw id or email) and, for Claude, its
// plan hints: extra_usage_enabled (hasExtraUsageEnabled) and billing_type (billingType), each left out when unknown.
type AgentAccount struct {
	Agent             string `json:"agent"`
	AccountKey        string `json:"account_key"`
	ExtraUsageEnabled *bool  `json:"extra_usage_enabled,omitempty"`
	BillingType       string `json:"billing_type,omitempty"`
}

// AccountUsage is the freshest usage state another machine of the same owner reported for an account this machine
// reported (heartbeat answer's account_usage): the shape of AgentUsage, with the account key.
type AccountUsage struct {
	Agent      string        `json:"agent"`
	AccountKey string        `json:"account_key"`
	State      string        `json:"state"`
	Billing    string        `json:"billing"`
	Windows    []UsageWindow `json:"windows"`
	Until      *time.Time    `json:"until"`
	At         time.Time     `json:"at"`
}

// Usage states and billings of AgentUsage.
const (
	UsagePlan      = "plan"
	UsageNearLimit = "near_limit"
	UsageOnCredit  = "on_credit"

	BillingSubscription = "subscription"
	BillingAPI          = "api"

	UsageFromSession = "session"
	UsageFromProbe   = "probe"
	UsageFromPeer    = "peer" // another machine signed in to the same account (heartbeat answer's account_usage)
)

// AgentUsage is an agent's usage state on this machine as last seen: State plan, near_limit or on_credit; Billing
// subscription or api (what a session started now would be charged as); Windows the plan's usage windows; Until
// when a near_limit or on_credit state is expected to lift (nil when unknown or plan); Source session (a session's
// own events), probe (a check poimo-agent ran) or peer (another machine on the same account); At when it was seen.
type AgentUsage struct {
	Agent   string        `json:"agent"`
	State   string        `json:"state"`
	Billing string        `json:"billing"`
	Windows []UsageWindow `json:"windows"`
	Until   *time.Time    `json:"until"`
	Source  string        `json:"source"`
	At      time.Time     `json:"at"`
}

// UsageWindow is one of a plan's usage windows (five_hour, seven_day, primary, secondary...): how much of it is used
// (0-100) and when it resets (nil when unknown).
type UsageWindow struct {
	Name        string     `json:"name"`
	UsedPercent float64    `json:"used_percent"`
	ResetsAt    *time.Time `json:"resets_at"`
}

// AllowedAgents is the agents a local pin allows for one purpose of one binding (runner_id, as in GET
// /machine/v1/bindings).
type AllowedAgents struct {
	RunnerID int64    `json:"runner_id"`
	Purpose  string   `json:"purpose"`
	Agents   []string `json:"agents"`
}

// PermissionMode is the mode (auto, full or plan) a new session of one binding runs in and where it comes from: collie,
// machine (config.json's permission_mode) or pin (a pinned binding's). full never comes from collie.
type PermissionMode struct {
	RunnerID int64  `json:"runner_id"`
	Mode     string `json:"mode"`
	From     string `json:"from"`
}

// Capabilities are the features of this poimo-agent collie must know about. DispatchAgent: it runs the agent a
// dispatch names (Dispatch.Agent); without it, collie offers each binding only its primary agent. QABrowser: it runs
// QA sessions, on a binding with no folder; whether they can run now is the heartbeat's browser. ManagedClones: it can
// clone the repositories of the uses that leave it their folder; whether it may is in Heartbeat.ManagedClones.
type Capabilities struct {
	DispatchAgent bool `json:"dispatch_agent"`
	QABrowser     bool `json:"qa_browser"`
	ManagedClones bool `json:"managed_clones,omitempty"`
}

// CurrentCapabilities are this build's capabilities. The runner adds ManagedClones when it has a place for them.
var CurrentCapabilities = Capabilities{DispatchAgent: true, QABrowser: true}

// AgentLimit is an agent CLI that hit its usage limit on this machine: when it lifts (ResetsAt, ISO 8601 UTC; nil when
// the agent did not tell), what the agent said and when it was seen.
type AgentLimit struct {
	Agent    string     `json:"agent"`
	ResetsAt *time.Time `json:"resets_at"`
	Message  string     `json:"message,omitempty"`
	At       time.Time  `json:"at"`
}

// AgentAuth is whether an agent CLI can log in on this machine: status ok or failed, at when that was last seen
// (for failed, the latest evidence of the failure), and for failed what the agent said.
type AgentAuth struct {
	Agent   string    `json:"agent"`
	Status  string    `json:"status"`
	Message string    `json:"message,omitempty"`
	At      time.Time `json:"at"`
}

// BusySession is a session kept alive by a background command, since when it was first seen.
type BusySession struct {
	SessionID int64     `json:"session_id"`
	Since     time.Time `json:"since"`
}

// SelfUpdate is whether the agent can update itself, and why not.
type SelfUpdate struct {
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`
}

// UpdateOffer is the update collie asks for: the release tag to install. It stays in every heartbeat answer while the
// update is in progress; ID tells one request from the next.
type UpdateOffer struct {
	ID      int64  `json:"id"`
	Version string `json:"version"`
}

// HeartbeatResponse is collie's answer: the bindings version, so the agent knows when to fetch its bindings again,
// and the codebases version, so it knows when to look for repos again ("" when collie sends none).
type HeartbeatResponse struct {
	BindingsVersion  string
	CodebasesVersion string
	// Update is the poimo-agent update the machine's owner asked for, nil when there is none.
	Update *UpdateOffer
	// DoneSessionIDs are this machine's open sessions collie marked done: nothing left to do, end them once idle.
	DoneSessionIDs []int64
	// StopSessions are this machine's open sessions collie asks to stop now, mid-turn or not: their task was
	// cancelled. collie lists each one until it hears the session finished.
	StopSessions []SessionStop
	// AccountKeySalt is the salt account keys are hashed with (64 hex characters, the same for every machine of this
	// owner), "" from an older collie.
	AccountKeySalt string
	// AccountUsage is the newer usage state other machines on this machine's accounts reported, [] or nil for none.
	AccountUsage []AccountUsage
}

// SessionStop is collie asking to stop a session now: the session, its task and why (e.g. "CI failed on 14c9e34").
type SessionStop struct {
	SessionID int64  `json:"session_id"`
	TaskID    int64  `json:"task_id"`
	Reason    string `json:"reason"`
}

// VersionString turns a version as collie sends it (a number, a string or null) into a string, "" for none.
func VersionString(raw json.RawMessage) string {
	v := strings.Trim(string(raw), `"`)
	if v == "null" {
		return ""
	}
	return v
}

// Client calls the machine API.
type Client struct {
	Server    string // no trailing slash
	Token     string
	UserAgent string
	HTTP      *http.Client
}

// NewClient returns a Client with a 30-second timeout.
func NewClient(server, token, userAgent string) *Client {
	return &Client{Server: server, Token: token, UserAgent: userAgent, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// StatusError is a non-2xx answer other than 401.
type StatusError struct {
	Status int
	Body   string
	// Code is the "error" of a JSON answer when it is one of collie's codes (not_held), and not a sentence, as the "Not
	// Found" of an address the server does not have.
	Code string
}

var errorCode = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func codeOf(body []byte) string {
	var said struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(body, &said) != nil {
		return ""
	}
	if code, _ := said.Error.(string); errorCode.MatchString(code) {
		return code
	}
	return ""
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("collie answered HTTP %d: %s", e.Status, e.Body)
}

// Heartbeat tells collie the machine is online.
func (c *Client) Heartbeat(ctx context.Context, hb Heartbeat) (*HeartbeatResponse, error) {
	if hb.Agents == nil {
		hb.Agents = []Agent{}
	}
	if hb.SupportedAgents == nil {
		hb.SupportedAgents = []string{}
	}
	if hb.AgentPurposes == nil {
		hb.AgentPurposes = map[string][]string{}
	}
	if hb.Running == nil {
		hb.Running = []string{}
	}
	if hb.BusySessions == nil {
		hb.BusySessions = []BusySession{}
	}
	if hb.AgentLimits == nil {
		hb.AgentLimits = []AgentLimit{}
	}
	if hb.AllowedAgents == nil {
		hb.AllowedAgents = []AllowedAgents{}
	}
	if hb.PermissionModes == nil {
		hb.PermissionModes = []PermissionMode{}
	}
	hb.AgentUsage = append([]AgentUsage{}, hb.AgentUsage...)
	for i := range hb.AgentUsage {
		if hb.AgentUsage[i].Windows == nil {
			hb.AgentUsage[i].Windows = []UsageWindow{}
		}
	}
	var raw struct {
		BindingsVersion  json.RawMessage `json:"bindings_version"`
		CodebasesVersion json.RawMessage `json:"codebases_version"`
		Update           *UpdateOffer    `json:"update"`
		DoneSessionIDs   []int64         `json:"done_session_ids"`
		StopSessions     []SessionStop   `json:"stop_sessions"`
		AccountKeySalt   string          `json:"account_key_salt"`
		AccountUsage     []AccountUsage  `json:"account_usage"`
	}
	if err := c.do(ctx, http.MethodPost, "/machine/v1/heartbeat", hb, &raw); err != nil {
		return nil, err
	}
	resp := &HeartbeatResponse{BindingsVersion: VersionString(raw.BindingsVersion), CodebasesVersion: VersionString(raw.CodebasesVersion), DoneSessionIDs: raw.DoneSessionIDs}
	for _, st := range raw.StopSessions {
		if st.SessionID > 0 {
			resp.StopSessions = append(resp.StopSessions, st)
		}
	}
	if raw.Update != nil && raw.Update.ID > 0 && raw.Update.Version != "" {
		resp.Update = raw.Update
	}
	resp.AccountKeySalt = raw.AccountKeySalt
	for _, u := range raw.AccountUsage {
		if u.Agent != "" && u.AccountKey != "" && u.State != "" && !u.At.IsZero() {
			resp.AccountUsage = append(resp.AccountUsage, u)
		}
	}
	return resp, nil
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Server+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// The status alone says the token was rejected: decide before reading a body that may never arrive.
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrRevoked
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet := strings.TrimSpace(string(b))
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return &StatusError{Status: resp.StatusCode, Body: snippet, Code: codeOf(b)}
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("unexpected answer from collie: %w", err)
		}
	}
	return nil
}
