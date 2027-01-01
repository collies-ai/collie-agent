package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
	"unicode/utf8"
)

// Codebase is a codebase of a project granted to this machine (GET /machine/v1/codebases).
type Codebase struct {
	CodebaseID   int64  `json:"codebase_id"`
	Codebase     string `json:"codebase"`
	Project      string `json:"project"`
	RepoFullName string `json:"repo_full_name"`
	// FormerRepoFullNames are the names the repo had before it was renamed on GitHub: a clone's remote may still have
	// one. Missing when it had none, and from an older collie.
	FormerRepoFullNames []string `json:"former_repo_full_names,omitempty"`
}

// InventoryRepo is a codebase found on this machine: the clone poimo-agent chose for it and the other clones
// (Alternatives, best first). Source is where the clone was found (root, claude, codex or scan) and Remote the name of
// the remote that matched (origin, or e.g. upstream for a fork). A collie that does not know the newer keys reads only
// codebase_id and path.
type InventoryRepo struct {
	CodebaseID   int64            `json:"codebase_id"`
	Path         string           `json:"path"`
	Source       string           `json:"source,omitempty"`
	Remote       string           `json:"remote,omitempty"`
	Alternatives []InventoryClone `json:"alternatives,omitempty"`
}

// InventoryClone is another clone of an InventoryRepo's codebase.
type InventoryClone struct {
	Path   string `json:"path"`
	Source string `json:"source,omitempty"`
	Remote string `json:"remote,omitempty"`
}

// Binding is a machine runner: a folder of this machine bound to a project's codebase (GET /machine/v1/bindings).
type Binding struct {
	RunnerID     int64  `json:"runner_id"`
	Project      string `json:"project"`
	Codebase     string `json:"codebase"`
	CodebaseID   int64  `json:"codebase_id"`
	RepoFullName string `json:"repo_full_name"`
	Purpose      string `json:"purpose"`
	Folder       string `json:"folder"`
	// Agents is the primary agent of each purpose (the first of AgentOrder). It stays one string per purpose:
	// older poimo-agents decode it as map[string]string.
	Agents map[string]string `json:"agents"`
	// AgentOrder is every agent listed for each purpose, in collie's order (absent from an older collie). collie
	// picks the agent of each dispatch from it and names it in Dispatch.Agent.
	AgentOrder     map[string][]string `json:"agent_order,omitempty"`
	PermissionMode string              `json:"permission_mode"`
	MaxConcurrency int                 `json:"max_concurrency"`
	// Environment is the one environment of the codebase an ops binding operates (production, staging...): collie
	// binds ops per purpose × codebase × environment. Empty for the other purposes and from an older collie.
	Environment string `json:"environment,omitempty"`
	// FolderSource is FolderManaged for a use that leaves its folder to poimo-agent: Folder is then empty, and it works in
	// poimo-agent's own clone of the repository. CloneAttempt says which try at cloning poimo waits for: it goes up when a
	// person asks to try again.
	FolderSource string `json:"folder_source,omitempty"`
	CloneAttempt int64  `json:"clone_attempt,omitempty"`
}

// FolderManaged is the FolderSource of a managed use.
const FolderManaged = "managed"

// Dispatch is an offer of work to this machine, pushed over MachineChannel or served by the long-poll. It is only a
// job reference, never instructions.
type Dispatch struct {
	Type        string          `json:"type"`
	DispatchID  int64           `json:"dispatch_id"`
	SessionID   int64           `json:"session_id"`
	RunnerID    int64           `json:"runner_id"`
	Kind        string          `json:"kind"`
	Purpose     string          `json:"purpose"`
	Reference   Ref             `json:"reference"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Project     string          `json:"project"`
	Codebase    string          `json:"codebase"`
	MCPURL      string          `json:"mcp_url"`
	AckDeadline time.Time       `json:"ack_deadline"`
	// LoopWorkspace says where a loop session runs (kind and purpose loop): "codebase" in a fresh checkout of the
	// codebase's default branch, with shell and files; "repoless" or absent (an older collie) in a scratch dir with
	// collie's MCP only. RepoFullName and DefaultBranch come with "codebase".
	LoopWorkspace string `json:"loop_workspace,omitempty"`
	RepoFullName  string `json:"repo_full_name,omitempty"`
	DefaultBranch string `json:"default_branch,omitempty"`
	// PullRequest is what a review session reviews (purpose reviewer): poimo-agent starts the session's worktree at
	// its head. Absent for other purposes, when collie knows no PR, and from an older collie.
	PullRequest *PullRequest `json:"pull_request,omitempty"`
	// GoalID is the goal a coordinator run is for (purpose coordinator; 0 from an older collie). ResumeAgentSession is
	// the agent session id this goal's previous coordinator run reported from this machine and agent: collie sends it
	// only while that run ended recently, and poimo-agent resumes it only when its own allow-list says it started that
	// session for the same project and goal (session.CoordinatorSessions).
	GoalID             int64  `json:"goal_id,omitempty"`
	ResumeAgentSession string `json:"resume_agent_session,omitempty"`
	// Environment is the environment an ops session acts on (purpose ops, job reference "collie ops #N"), exported to
	// the session as COLLIE_ENVIRONMENT. Empty for the other purposes and from an older collie.
	Environment string `json:"environment,omitempty"`
	// Agent is the agent CLI collie chose for this session ("claude", "codex"). poimo-agent runs it when this
	// machine can and the local config's agents pin allows it; otherwise the binding's agent for the purpose.
	// Empty from an older collie, or one that saw no dispatch_agent capability: then the binding's agent runs.
	Agent string `json:"agent,omitempty"`
}

// PullRequest names a pull request: its repo ("owner/name"), number and, when collie knows it, its head commit.
type PullRequest struct {
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
	HeadSHA string `json:"head_sha,omitempty"`
	// FormerRepos are the names Repo had before it was renamed on GitHub: the clone's remote, or a binding synced
	// before the rename, may still have one. Missing when it had none, and from an older collie.
	FormerRepos []string `json:"former_repos,omitempty"`
}

// Ref is a dispatch's reference: collie sends it as a number (a goal or task id), older or hand-made messages as a
// string. Both decode.
type Ref string

// UnmarshalJSON accepts a JSON number or string.
func (r *Ref) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*r = Ref(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("reference must be a number or a string: %w", err)
	}
	*r = Ref(n.String())
	return nil
}

// Accepted is collie's answer to an accepted offer.
type Accepted struct {
	SessionID    int64     `json:"session_id"`
	DispatchID   int64     `json:"dispatch_id"`
	MCPURL       string    `json:"mcp_url"`
	SessionToken string    `json:"session_token,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
}

// ErrGone means the offer is no longer this machine's: it expired, was redelivered, or the work stopped being
// claimable (409).
var ErrGone = errors.New("the offer is gone")

// Codebases lists the codebases of the projects granted to this machine.
func (c *Client) Codebases(ctx context.Context) ([]Codebase, error) {
	var out []Codebase
	if err := c.do(ctx, http.MethodGet, "/machine/v1/codebases", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// PutInventory replaces the machine's inventory with repos.
func (c *Client) PutInventory(ctx context.Context, repos []InventoryRepo) error {
	if repos == nil {
		repos = []InventoryRepo{}
	}
	return c.do(ctx, http.MethodPut, "/machine/v1/inventory", map[string]any{"repos": repos}, nil)
}

// Bindings lists the machine's bindings as collie sees them, the managed ones too (managed_clones=1; an older collie
// ignores it). poimo-agent still checks each one locally.
func (c *Client) Bindings(ctx context.Context) ([]Binding, error) {
	var out []Binding
	if err := c.do(ctx, http.MethodGet, "/machine/v1/bindings?managed_clones=1", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// PollDispatches is the long-poll fallback: it waits up to wait (at most 25 s) for offers.
func (c *Client) PollDispatches(ctx context.Context, wait time.Duration) ([]Dispatch, error) {
	secs := int(wait / time.Second)
	if secs < 0 {
		secs = 0
	}
	if secs > 25 {
		secs = 25
	}
	var out struct {
		Dispatches []Dispatch `json:"dispatches"`
	}
	q := url.Values{"wait": {strconv.Itoa(secs)}}
	if err := c.do(ctx, http.MethodGet, "/machine/v1/dispatches?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return out.Dispatches, nil
}

// Ack accepts or declines an offer. Accepting returns the session; declining returns (nil, nil). ErrGone means the
// offer is no longer this machine's.
// agent is the agent CLI the session will start (sent only when accepting): collie records it on the session.
func (c *Client) Ack(ctx context.Context, dispatchID int64, accept bool, reason, agent string) (*Accepted, error) {
	body := map[string]any{"accepted": accept}
	if reason != "" {
		body["reason"] = reason
	}
	if accept && agent != "" {
		body["agent"] = agent
	}
	var out Accepted
	path := fmt.Sprintf("/machine/v1/dispatches/%d/ack", dispatchID)
	if err := c.do(ctx, http.MethodPost, path, body, &out); err != nil {
		var se *StatusError
		if errors.As(err, &se) && se.Status == http.StatusConflict {
			return nil, fmt.Errorf("%w: %s", ErrGone, se.Body)
		}
		return nil, err
	}
	if !accept {
		return nil, nil
	}
	return &out, nil
}

// Usage is an agent session's cumulative usage, as collie charges it on the finished event.
type Usage struct {
	SessionID                string `json:"session_id,omitempty"`
	Model                    string `json:"model,omitempty"`
	InputTokens              int64  `json:"input_tokens"`
	CacheCreationInputTokens int64  `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64  `json:"cache_read_input_tokens"`
	OutputTokens             int64  `json:"output_tokens"`
	Billing                  string `json:"billing,omitempty"`
}

// ErrRetry means collie could not record a session event; send it again.
var ErrRetry = errors.New("collie could not record the event; send it again")

// RenewSessionToken pushes the session token's expiry. The token itself does not change. ErrGone means the session
// ended or its token already expired.
func (c *Client) RenewSessionToken(ctx context.Context, sessionID int64) (time.Time, error) {
	var out struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/machine/v1/sessions/%d/token", sessionID), map[string]any{}, &out)
	if err != nil {
		return time.Time{}, sessionError(err)
	}
	return out.ExpiresAt, nil
}

// AgentStart is what a started event tells about the agent's own session, for a coordinator session: its id, whether
// it resumed the session collie named (Dispatch.ResumeAgentSession) and, when collie named one and a fresh session
// started instead, why.
type AgentStart struct {
	AgentSessionID string
	Resumed        bool
	ResumeError    string
}

// SessionStarted reports that the agent process started, with the link to watch it when there is one, for a
// coordinator session its agent session (nil: none sent), and the GitHub login the session's gh acts as, so collie
// knows who will post its reviews ("": none sent). A collie that does not know github_login ignores it.
func (c *Client) SessionStarted(ctx context.Context, sessionID int64, sessionURL string, agent *AgentStart, githubLogin string) error {
	body := map[string]any{"event": "started"}
	if sessionURL != "" {
		body["session_url"] = sessionURL
	}
	if githubLogin != "" {
		body["github_login"] = githubLogin
	}
	if agent != nil {
		body["agent_session_id"] = agent.AgentSessionID
		body["resumed"] = agent.Resumed
		if agent.ResumeError != "" {
			body["resume_error"] = agent.ResumeError
		}
	}
	return sessionError(c.do(ctx, http.MethodPost, fmt.Sprintf("/machine/v1/sessions/%d/events", sessionID), body, nil))
}

// FinishedReasonMax is the longest reason collie takes on a finished event.
const FinishedReasonMax = 1000

// CutReason is a reason cut to FinishedReasonMax bytes, never in the middle of a character.
func CutReason(reason string) string {
	if len(reason) <= FinishedReasonMax {
		return reason
	}
	end := FinishedReasonMax
	for end > 0 && !utf8.RuneStart(reason[end]) {
		end--
	}
	return reason[:end]
}

// Failure is why a session's agent could not do its job, sent with its finished event. Kind "auth": the agent CLI
// could not log in (Agent names it), so collie sends that machine none of its work until it can again. Kind
// "usage_limit": the agent hit its plan's usage limit, which lifts at ResetsAt (nil when its output does not tell), so
// collie sends that machine none of its work until then.
type Failure struct {
	Kind     string     `json:"kind"`
	Agent    string     `json:"agent,omitempty"`
	Message  string     `json:"message,omitempty"`
	ResetsAt *time.Time `json:"resets_at,omitempty"`
}

// SessionFinished reports that the agent process ended, with its exit code and, when known, its usage, the review the
// agent answered with (a review session whose agent takes an output schema), why it failed (reason, e.g. "collie
// MCP unavailable in the session: needs auth") and what failed (failure, e.g. the agent could not log in): collie
// fails the run the session left unfinished with it. agent is the agent CLI the session ran: collie records it on the
// session. A collie that does not know reason, failure or agent ignores them.
func (c *Client) SessionFinished(ctx context.Context, sessionID int64, agent string, exitCode int, usage *Usage, review json.RawMessage, reason string, failure *Failure) error {
	body := map[string]any{"event": "finished", "exit_code": exitCode}
	if agent != "" {
		body["agent"] = agent
	}
	if failure != nil {
		f := *failure
		if len(f.Message) > FinishedReasonMax {
			f.Message = CutReason(f.Message)
		}
		body["failure"] = f
	}
	if reason != "" {
		body["reason"] = CutReason(reason)
	}
	if usage != nil {
		body["usage"] = usage
	}
	if len(review) > 0 {
		body["review"] = review
	}
	return sessionError(c.do(ctx, http.MethodPost, fmt.Sprintf("/machine/v1/sessions/%d/events", sessionID), body, nil))
}

func sessionError(err error) error {
	var se *StatusError
	if errors.As(err, &se) {
		switch se.Status {
		case http.StatusConflict, http.StatusNotFound:
			return fmt.Errorf("%w: %s", ErrGone, se.Body)
		case http.StatusServiceUnavailable:
			return ErrRetry
		}
	}
	return err
}

// Reissued is a new session token for a session poimo-agent resumes after a restart (the plaintext token is never
// kept on disk).
type Reissued struct {
	SessionID int64     `json:"session_id"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	MCPURL    string    `json:"mcp_url"`
}

// ReissueSessionToken asks for a new token for a session of this machine that collie still holds as accepted
// (suspended or not), even when the old token expired; the old token stops working. ErrGone means the session is no
// longer this machine's to resume.
func (c *Client) ReissueSessionToken(ctx context.Context, sessionID int64) (*Reissued, error) {
	var out Reissued
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/machine/v1/sessions/%d/token/reissue", sessionID), map[string]any{}, &out)
	if err != nil {
		return nil, sessionError(err)
	}
	return &out, nil
}

// SessionSuspended reports a graceful shutdown: the agent process was stopped to be resumed when poimo-agent runs
// again, and the session stays accepted.
func (c *Client) SessionSuspended(ctx context.Context, sessionID int64) error {
	return c.sessionEvent(ctx, sessionID, map[string]any{"event": "suspended"})
}

// SessionResumed reports that the agent process was resumed after a restart, with its new link when it has one.
func (c *Client) SessionResumed(ctx context.Context, sessionID int64, sessionURL string) error {
	body := map[string]any{"event": "resumed"}
	if sessionURL != "" {
		body["session_url"] = sessionURL
	}
	return c.sessionEvent(ctx, sessionID, body)
}

// ResumeReasonMax is the longest reason collie takes on a resume_failed event.
const ResumeReasonMax = 1000

// SessionResumeFailed reports that a session could not be resumed after a restart; collie finishes it with the reason.
func (c *Client) SessionResumeFailed(ctx context.Context, sessionID int64, reason string) error {
	if len(reason) > ResumeReasonMax {
		reason = reason[:ResumeReasonMax]
	}
	return c.sessionEvent(ctx, sessionID, map[string]any{"event": "resume_failed", "reason": reason})
}

// TestAccount is a test account of a project, by its name there. It never has a password.
type TestAccount struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
}

// ErrNoTestAccounts means this collie does not know of named test accounts.
var ErrNoTestAccounts = errors.New("collie has no named test accounts")

// TestAccounts are the ones the task of a QA session names, none when it names none. collie answers only while the session
// holds its task: any error but ErrNoTestAccounts says nothing about which accounts there are.
func (c *Client) TestAccounts(ctx context.Context, sessionID int64) ([]TestAccount, error) {
	var out struct {
		Accounts *[]TestAccount `json:"accounts"`
	}
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/machine/v1/sessions/%d/test_accounts", sessionID), nil, &out)
	var se *StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound && se.Code == "" {
		return nil, ErrNoTestAccounts
	}
	if err != nil {
		return nil, err
	}
	if out.Accounts == nil {
		return nil, errors.New("unexpected answer from collie: it has no accounts")
	}
	return *out.Accounts, nil
}

func (c *Client) sessionEvent(ctx context.Context, sessionID int64, body map[string]any) error {
	return sessionError(c.do(ctx, http.MethodPost, fmt.Sprintf("/machine/v1/sessions/%d/events", sessionID), body, nil))
}

// ErrStaleUpdate means collie answered 409 to an update report: that update is no longer the machine's current one
// (a newer request replaced it). Stop working on it.
var ErrStaleUpdate = errors.New("collie says this update is no longer the machine's current one")

// UpdateReport is one step of a self-update (POST /machine/v1/updates/:id): status downloading, installed or failed
// (with Error, "<reason>: <what happened>").
type UpdateReport struct {
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
	FromVersion string `json:"from_version"`
	ToVersion   string `json:"to_version"`
}

// ReportUpdate tells collie how the update it asked for is going. A 409 is ErrStaleUpdate.
func (c *Client) ReportUpdate(ctx context.Context, id int64, r UpdateReport) error {
	err := c.do(ctx, http.MethodPost, "/machine/v1/updates/"+strconv.FormatInt(id, 10), r, nil)
	var se *StatusError
	if errors.As(err, &se) && se.Status == http.StatusConflict {
		return ErrStaleUpdate
	}
	return err
}

// TranscriptGap is collie's 409 to a transcript batch: a batch before it is missing. Resend from Acked + 1.
type TranscriptGap struct{ Acked int64 }

func (e *TranscriptGap) Error() string {
	return fmt.Sprintf("collie is missing transcript batches after %d", e.Acked)
}

// ErrTranscriptRejected means collie refused a transcript batch as malformed or too large (422, 413): sending it again
// cannot help.
var ErrTranscriptRejected = errors.New("collie refused the transcript batch")

// PostTranscript sends one ordered batch of a session's transcript (POST /machine/v1/sessions/:id/transcript, schema
// v1 events) and returns the last seq collie holds. A seq collie already holds is not stored again. A gap is a
// *TranscriptGap; ErrGone means the session takes no transcript (410, or 404: not this machine's session).
func (c *Client) PostTranscript(ctx context.Context, sessionID, seq int64, events any) (int64, error) {
	var out struct {
		AckedSeq int64 `json:"acked_seq"`
	}
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/machine/v1/sessions/%d/transcript", sessionID), map[string]any{"seq": seq, "events": events}, &out)
	if err := transcriptError(err); err != nil {
		return 0, err
	}
	return out.AckedSeq, nil
}

// transcriptError maps collie's answers to a transcript batch to the errors the shipper acts on: a 409 with the acked
// seq is a *TranscriptGap, 410 and 404 are ErrGone, 413 and 422 are ErrTranscriptRejected. Any other error is
// returned as is (retried). Both transcript endpoints answer the same way (the machine one and a dispatch's transcript
// URL), so both posters use it.
func transcriptError(err error) error {
	var se *StatusError
	if errors.As(err, &se) {
		switch se.Status {
		case http.StatusConflict:
			var gap struct {
				AckedSeq *int64 `json:"acked_seq"`
			}
			if json.Unmarshal([]byte(se.Body), &gap) == nil && gap.AckedSeq != nil {
				return &TranscriptGap{Acked: *gap.AckedSeq}
			}
		case http.StatusGone, http.StatusNotFound:
			return fmt.Errorf("%w: %s", ErrGone, se.Body)
		case http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
			return fmt.Errorf("%w: %s", ErrTranscriptRejected, se.Body)
		}
	}
	return err
}
