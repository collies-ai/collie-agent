// Package agent is what `poimo-agent run` does: hold the profile's single-instance lock, keep the machine online
// with a heartbeat, report the repos it finds, keep its bindings in sync and receive dispatches over the cable (or
// the long-poll while the cable is down), acking each one.
package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/cable"
	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/session"
	"github.com/collies-ai/collie-agent/internal/version"
)

// HeartbeatInterval is how often a healthy agent reports to collie.
const HeartbeatInterval = 30 * time.Second

// MaxBackoff caps the wait between failed heartbeats.
const MaxBackoff = 5 * time.Minute

// InventoryInterval is how often the repos are scanned and reported again.
const InventoryInterval = 10 * time.Minute

// Inventory retries after a failed report: from InventoryRetryMin, doubling up to InventoryRetryMax, so a rescan collie
// asked for is not lost to one transient error until the next InventoryInterval.
const (
	InventoryRetryMin = 5 * time.Second
	InventoryRetryMax = 2 * time.Minute
)

// MaxCableBackoff caps the wait between cable reconnects; the long-poll runs meanwhile.
const MaxCableBackoff = time.Minute

// DefaultMaxConcurrency is the machine-wide limit of sessions when the local config sets none.
const DefaultMaxConcurrency = 2

// ErrAlreadyRunning means another `poimo-agent run` holds this profile's lock.
var ErrAlreadyRunning = errors.New("poimo-agent is already running for this profile (one instance per profile; use --profile for a second one)")

// Heartbeater is the part of the machine API the heartbeat needs.
type Heartbeater interface {
	Heartbeat(ctx context.Context, hb machine.Heartbeat) (*machine.HeartbeatResponse, error)
}

// Remote is the rest of the machine API: discovery, bindings and dispatches.
type Remote interface {
	Codebases(ctx context.Context) ([]machine.Codebase, error)
	PutInventory(ctx context.Context, repos []machine.InventoryRepo) error
	Bindings(ctx context.Context) ([]machine.Binding, error)
	PollDispatches(ctx context.Context, wait time.Duration) ([]machine.Dispatch, error)
	Ack(ctx context.Context, dispatchID int64, accept bool, reason, agent string) (*machine.Accepted, error)
}

// Cable is the push channel (internal/cable.Client).
type Cable interface {
	Run(ctx context.Context, onSubscribed func(), onDispatch func(machine.Dispatch), onCodebasesChanged func(version string), onUpdateRequested func(), onSessionDone func(sessionID int64), onSessionStop func(sessionID int64, reason string)) error
}

// DoneMarker is what Sessions implements (session.Manager) to hear that collie says a session has nothing left to do:
// its interactive agent is then ended as soon as it is idle instead of after the idle timeout.
type DoneMarker interface {
	MarkDone(sessionID int64)
}

// StopRequester is what Sessions implements (session.Manager) to hear that collie asks to stop a session now, mid-turn
// or not, because its task was cancelled: the heartbeat's stop_sessions and the cable's session_stop.
type StopRequester interface {
	Stop(sessionID int64, reason string)
}

// session.Manager hears collie's requests: without these a renamed method would silently drop them.
var (
	_ StopRequester = (*session.Manager)(nil)
	_ DoneMarker    = (*session.Manager)(nil)
	_ BusyReporter  = (*session.Manager)(nil)
	_ FolderAsker   = (*session.Manager)(nil)
)

// FolderAsker is what Sessions implements (session.Manager) to ask whether a folder is inside the folders allowed on this
// machine: nil, or why not.
type FolderAsker interface {
	AllowedFrom(allows func(folder string) error)
}

// BusyReporter is what Sessions implements (session.Manager) to tell which running sessions are kept alive by a
// background command their agent started: the heartbeat's busy_sessions, so collie keeps their tasks' leases.
type BusyReporter interface {
	Busy() []machine.BusySession
}

// Runner is `poimo-agent run` for one profile.
type Runner struct {
	Profile   config.Profile
	MachineID string
	API       Heartbeater
	// Remote enables discovery, bindings and dispatches. Without it the runner only sends heartbeats.
	Remote Remote
	// Cable is the push channel; without it dispatches only arrive over the long-poll.
	Cable Cable
	// Sessions runs accepted offers (step 9). Nil declines every offer.
	Sessions dispatch.Sessions
	Settings *config.Settings
	Log      *log.Logger
	// Sleep waits d or until ctx is done; tests replace it.
	Sleep func(ctx context.Context, d time.Duration) error
	Now   func() time.Time
	// FindAgents and Discover are replaced by tests. Discover finds the repos under the root folders and, for each of
	// the sources the person allowed (config.json discover), the ones Claude Code or Codex trust.
	FindAgents func(ctx context.Context) []machine.Agent
	Discover   func(roots, sources []string) ([]discovery.Repo, []discovery.Skipped)
	// CheckGit checks git as the sessions will run it, before every inventory; nil is discovery.CheckGit.
	CheckGit func(ctx context.Context) discovery.GitCheck
	// CheckGh checks gh and its stack extension as the sessions will find them, before every inventory; nil is
	// discovery.CheckGh.
	CheckGh func(ctx context.Context) discovery.GhCheck
	// ReloadSettings rereads config.json; every heartbeat calls it, so a change applies without a restart. Nil keeps
	// the Settings given at start.
	ReloadSettings func() (*config.Settings, error)
	// CheckLogin checks an agent CLI's login without a model call (discovery.CheckLogin): with it, the runner
	// re-checks the login of each agent it found, every AuthRecheckFailed while that agent is failed and every
	// AuthRecheckOK otherwise (0: the defaults), and reports it in the heartbeat's agent_auth. Nil turns that off.
	CheckLogin        func(ctx context.Context, agent string) discovery.LoginCheck
	AuthRecheckFailed time.Duration
	AuthRecheckOK     time.Duration
	// ProbeUsage reads Claude's usage state with a cheap model call (session.ProbeClaudeUsage): with it, the heartbeat
	// loop runs it in the background when Claude's cached state is older than UsageProbeEvery. Nil turns it off.
	ProbeUsage func(ctx context.Context) (machine.AgentUsage, error)
	// ReadAccounts reads the account each named agent is signed in to (discovery.ReadAccounts when nil): the
	// heartbeat hashes it into agent_accounts once collie sent an account_key_salt.
	ReadAccounts func(agents []string) []discovery.Account
	// Access finds out what this machine can do in a shared repository, where config.json's clone_repos allows it.
	Access clones.Checker
	// Clones is where poimo-agent keeps its own clones, for the uses that leave it their folder (managed.go). Nil: it takes
	// none of them. CloneRetryMin is the first wait before a clone that was cut short is tried again (0: the default).
	Clones        *clones.Store
	CloneRetryMin time.Duration
	// CheckBrowser checks the browser of the QA sessions (discovery.Browser.Check): with it, the runner checks it in the
	// background and reports it in the heartbeat's browser. Nil leaves the field out.
	CheckBrowser func(ctx context.Context, limit time.Duration) discovery.BrowserCheck
	// OwnChrome says whether this machine's owner lets QA sessions use their own Chrome now (config.Profile.OwnChrome).
	OwnChrome func() bool
	// HoldChrome takes that Chrome for one session, among all the profiles' (discovery.HoldChrome).
	HoldChrome func() (release func(), err error)
	// Updater replaces this binary with the release collie asks for (see update.go). Nil: the agent tells collie it
	// cannot update itself.
	Updater Updater

	// settingsMu guards Settings, which a reload replaces while the other loops read it.
	settingsMu sync.RWMutex
	// reloadErr is the last reload error logged (so a broken config.json is logged once, not every heartbeat), and
	// restartNoted says the settings that only apply at start were changed and that was logged.
	reloadErr    string
	restartNoted bool

	dispatcher *dispatch.Dispatcher
	// stop ends the whole Loop with err (a revocation found anywhere, including a late ack after a reconnect).
	stop    func(err error)
	stateMu sync.Mutex
	state   *config.State
	// agents are the agent CLIs found on this machine, looked for again while it runs (refreshAgents), and agentFiles
	// their files then.
	agentsMu   sync.Mutex
	agents     []machine.Agent
	agentFiles string

	// syncMu serializes bindings syncs: the heartbeat and a discovery that changed the exact folders both sync.
	syncMu sync.Mutex
	// exact are the repo folders discovery found through Claude Code, Codex or the fallback scan: allowed as binding
	// folders (exactly, never their children) only while config.json has discover.
	exactMu sync.Mutex
	exact   []string
	// resync says the last bindings sync failed after the exact folders changed: the next heartbeat or scan retries it.
	resync atomic.Bool
	// lowered are the bindings whose full from collie was already logged as lowered to auto. Guarded by syncMu.
	lowered map[int64]bool

	// rescan asks the inventory loop to look for repos now (buffer 1: a burst of signals is one rescan).
	rescan chan struct{}
	// codebasesVersion is the last codebases_version seen from collie, over the cable or the heartbeat.
	cbMu             sync.Mutex
	codebasesVersion string
	// inventoried says a report reached collie: a first codebases_version seen after it may hide a change made in
	// between, so it asks for a rescan.
	inventoried atomic.Bool

	// beat asks the heartbeat loop for a heartbeat now (buffer 1), as collie's update_requested nudge does.
	beat chan struct{}
	// sessions is what runs the accepted offers (Sessions, or a stand-in that declines them).
	sessions dispatch.Sessions
	upd      updateState
	// auth is each agent's login as last seen (a session that could not log in, or a login check).
	auth authWatch
	// limits are the agents whose usage limit is in force (a session that hit it), until it lifts.
	limits limitWatch
	// usage is each agent's last usage state (plan, near its limit, on credit), from sessions and the probe.
	usage usageWatch
	// accounts is the account key salt collie sent and the keys last reported (heartbeat loop only).
	accounts accountState
	// access is what this machine can do in the shared repositories.
	access repoAccess
	// managed is poimo-agent's own clones, as the managed uses need them.
	managed managedClones
	// browser is the QA browser as last checked.
	browser browserWatch
}

// signalRescan asks the inventory loop for a rescan without blocking; one already pending covers this one too.
func (r *Runner) signalRescan() {
	if r.rescan == nil {
		return
	}
	select {
	case r.rescan <- struct{}{}:
	default:
	}
}

// codebasesChanged records a codebases_version from collie and asks for a rescan when it is news. Over the cable the
// event itself is news unless its version is not newer than one already seen; in a heartbeat only a newer version is
// (the first one is covered by the scan at start). A heartbeat answered before a cable event can carry the older
// version: it is not a change.
func (r *Runner) codebasesChanged(version string, fromCable bool) {
	r.cbMu.Lock()
	prev := r.codebasesVersion
	news := version != "" && newerVersion(version, prev)
	if news {
		r.codebasesVersion = version
	}
	r.cbMu.Unlock()
	switch {
	case fromCable && (version == "" || news):
		r.logger().Print("collie says the codebases changed: looking for repos again")
		r.signalRescan()
	case !fromCable && news && prev != "":
		r.logger().Print("the codebases version changed: looking for repos again")
		r.signalRescan()
	case !fromCable && news && r.inventoried.Load():
		// The first version seen came after a report: a change made between the two would be absorbed silently.
		r.signalRescan()
	}
}

// newerVersion tells whether v comes after prev: by number when both are integers (collie's counter), otherwise
// when they differ.
func newerVersion(v, prev string) bool {
	if prev == "" {
		return true
	}
	a, errA := strconv.ParseInt(v, 10, 64)
	b, errB := strconv.ParseInt(prev, 10, 64)
	if errA == nil && errB == nil {
		return a > b
	}
	return v != prev
}

func (r *Runner) sleep(ctx context.Context, d time.Duration) error {
	if r.Sleep != nil {
		return r.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) logger() *log.Logger {
	if r.Log != nil {
		return r.Log
	}
	return log.New(io.Discard, "", 0)
}

func (r *Runner) settings() *config.Settings {
	r.settingsMu.RLock()
	defer r.settingsMu.RUnlock()
	if r.Settings != nil {
		return r.Settings
	}
	return &config.Settings{}
}

// reloadSettings rereads config.json and applies what changed: root folders and discovery (the allowed folders, a
// rescan and a bindings sync), the pinned bindings and permission mode (a bindings sync), and clone_repos. max_concurrency,
// session_setup, repo_setup, phone_notifications and remote_control are wired into the sessions at start: they keep
// their start values, and a change to them is logged once with a hint to restart. A config.json that does not load keeps the settings in use.
func (r *Runner) reloadSettings() {
	if r.ReloadSettings == nil {
		return
	}
	next, err := r.ReloadSettings()
	if err != nil {
		if msg := err.Error(); msg != r.reloadErr {
			r.reloadErr = msg
			r.logger().Printf("config.json: %v (keeping the settings in use)", err)
		}
		return
	}
	r.reloadErr = ""
	prev := r.settings()
	startOnly := prev.MaxConcurrency != next.MaxConcurrency || prev.PhoneNotifications != next.PhoneNotifications ||
		prev.RemoteControl != next.RemoteControl || !maps.Equal(prev.SessionSetup, next.SessionSetup) ||
		!prev.RepoSetup.Equal(next.RepoSetup)
	if startOnly && !r.restartNoted {
		r.logger().Print("config.json changed max_concurrency, session_setup, repo_setup, phone_notifications or remote_control: they apply after a restart (poimo-agent service restart)")
	}
	r.restartNoted = startOnly
	next.MaxConcurrency, next.PhoneNotifications, next.SessionSetup = prev.MaxConcurrency, prev.PhoneNotifications, prev.SessionSetup
	next.RemoteControl, next.RepoSetup = prev.RemoteControl, prev.RepoSetup
	if reflect.DeepEqual(prev, next) {
		return
	}
	if !reflect.DeepEqual(prev.CloneRepos, next.CloneRepos) {
		r.logger().Printf("config.json changed clone_repos: %s", next.CloneRepos)
		r.setCloneRepos(next.CloneRepos)
	}
	where := !slices.Equal(prev.RootFolders, next.RootFolders) || !slices.Equal(prev.DiscoverFrom(), next.DiscoverFrom())
	r.settingsMu.Lock()
	r.Settings = next
	r.settingsMu.Unlock()
	if where {
		r.logger().Printf("config.json changed: %d root folders %v, discovery %v: looking for repos again", len(next.RootFolders), next.RootFolders, next.DiscoverFrom())
		r.signalRescan()
	} else {
		r.logger().Print("config.json changed: applying it to the bindings")
	}
	if r.dispatcher != nil && r.Remote != nil {
		// The new boundary applies to offers right away; the heartbeat that follows syncs the bindings against it.
		r.applyAllowed()
		r.resync.Store(true)
	}
}

func (r *Runner) maxConcurrency() int {
	if n := r.settings().MaxConcurrency; n > 0 {
		return n
	}
	return DefaultMaxConcurrency
}

// Dispatcher is the runner's dispatcher (tests inspect it).
func (r *Runner) Dispatcher() *dispatch.Dispatcher { return r.dispatcher }

// updateState changes the state under its lock and writes it.
func (r *Runner) updateState(f func(st *config.State)) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	f(r.state)
	if err := r.Profile.SaveState(r.state); err != nil {
		r.logger().Printf("cannot write %s: %v", r.Profile.StatePath(), err)
	}
}

// noteResume records in the state what happened to a session resumed at startup, for `status`.
func (r *Runner) noteResume(id int64, status, reason string) {
	r.updateState(func(st *config.State) {
		for i := range st.Resumed {
			if st.Resumed[i].SessionID == id {
				st.Resumed[i].Status, st.Resumed[i].Reason, st.Resumed[i].At = status, reason, r.now()
				return
			}
		}
		st.Resumed = append(st.Resumed, config.ResumedSession{SessionID: id, Status: status, Reason: reason, At: r.now()})
	})
}

func (r *Runner) noteError(err error) {
	r.updateState(func(st *config.State) {
		st.LastError = err.Error()
		st.LastErrorAt = r.now()
	})
}

// Loop runs until ctx is done (nil) or collie revokes the machine (machine.ErrRevoked): every part of it stops on a
// 401. Other errors are logged and retried with backoff.
func (r *Runner) Loop(ctx context.Context) error {
	st, _ := r.Profile.LoadState()
	if st == nil || st.MachineID != r.MachineID {
		st = &config.State{MachineID: r.MachineID}
	}
	st.PID = os.Getpid()
	st.StartedAt = r.now()
	st.Revoked = false
	st.Connection = ""
	st.Running = nil
	st.Resumed = nil
	// Checked again by this run, which logs what it finds.
	st.Git = nil
	st.Skipped = nil
	st.Agents = nil
	st.RepoAccess = nil
	st.Browser = nil
	r.loadClones(st)
	r.state = st
	r.updateState(func(*config.State) {})

	sessions := r.Sessions
	if sessions == nil {
		sessions = dispatch.Unsupported{}
	}
	r.rescan = make(chan struct{}, 1)
	r.beat = make(chan struct{}, 1)
	r.access.kick = make(chan struct{}, 1)
	r.setCloneRepos(r.settings().CloneRepos)
	r.sessions = sessions
	r.dispatcher = &dispatch.Dispatcher{API: r.Remote, Sessions: sessions, Log: r.logger(), MaxConcurrency: r.maxConcurrency(),
		BrowserReady: r.browserReady, QAEnded: r.kickBrowser, CheckManaged: r.checkManaged}
	if r.Clones != nil && len(r.Clones.Folders()) > 0 {
		r.dispatcher.SetAllowed(r.allowed()) // a session resumed in one of them is asked about its folder before the first sync
	}

	// The runner waits for running sessions to be stopped (suspended) and cleaned up before it returns.
	if w, ok := sessions.(interface{ Wait() }); ok {
		defer w.Wait()
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fatal := make(chan error, 1)
	r.stop = func(err error) {
		select {
		case fatal <- err:
		default: // the first error wins
		}
		cancel()
	}
	// A 401 on a session endpoint (renewing a token, reporting an event) is a revocation like any other: stop it all.
	if rv, ok := sessions.(interface{ OnRevoked(func(error)) }); ok {
		rv.OnRevoked(r.stop)
	}
	// A session answers its agent's question about trusting a repo only for one inside the allowed folders.
	if af, ok := sessions.(FolderAsker); ok {
		af.AllowedFrom(r.dispatcher.Allows)
	}
	// A session whose agent could not log in makes that agent failed in agent_auth until a login check says it is back.
	r.auth.kick = make(chan struct{}, 1)
	if an, ok := sessions.(AuthFailureNotifier); ok {
		an.OnAuthFailure(r.authFailed)
	}
	r.browser.kick = make(chan struct{}, 1)
	// A session whose agent hit its usage limit makes that agent limited in agent_limits until the limit lifts.
	if ln, ok := sessions.(UsageLimitNotifier); ok {
		ln.OnUsageLimit(r.limitHit)
	}
	// Each session's usage state (plan, near its limit, on credit) is kept per agent and sent in agent_usage.
	if un, ok := sessions.(UsageNotifier); ok {
		un.OnAgentUsage(r.usageSeen)
		un.UsageStateFrom(r.usageOf)
	}
	// Before taking new work, sessions that keep files on disk resume what the last run left (they are in the first
	// heartbeat's running sessions) or, without resume, sweep it.
	if rs, ok := sessions.(interface {
		Resume(context.Context, session.Adopter, session.ResumeNote)
	}); ok {
		rs.Resume(ctx, r.dispatcher, r.noteResume)
	} else if sw, ok := sessions.(interface{ Sweep(context.Context) }); ok {
		sw.Sweep(ctx)
	}
	var wg sync.WaitGroup
	start := func(f func(context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f(ctx); err != nil {
				r.stop(err)
			}
		}()
	}

	if r.Remote != nil {
		if len(r.settings().RootFolders) == 0 && len(r.settings().DiscoverFrom()) == 0 {
			r.logger().Print("no root folders configured and discovery is off: no repos are reported, and only the uses that work in poimo-agent's own clones are served (poimo-agent roots add <folder> for the others)")
		}
		r.refreshAgents(ctx)
	}
	bound := make(chan struct{})
	start(func(ctx context.Context) error { return r.heartbeatLoop(ctx, bound) })
	if r.CheckLogin != nil {
		start(r.authLoop)
	}
	if r.CheckBrowser != nil {
		start(r.browserLoop)
	}
	if r.Remote != nil {
		start(r.inventoryLoop)
		start(r.accessLoop)
		if r.Clones != nil {
			start(r.cloneLoop)
		}
		start(func(ctx context.Context) error {
			// Offers before the first bindings sync would all be declined: wait for it.
			select {
			case <-bound:
			case <-ctx.Done():
				return nil
			}
			return r.connectionLoop(ctx)
		})
	}
	wg.Wait()
	select {
	case err := <-fatal:
		if errors.Is(err, ErrRestartForUpdate) {
			r.logger().Print("stopped to restart on the new poimo-agent")
			r.updateState(func(st *config.State) { st.Connection = "" })
			return err
		}
		if errors.Is(err, machine.ErrRevoked) {
			r.logger().Printf("stopping: %v", err)
			r.updateState(func(st *config.State) {
				st.Revoked = true
				st.Connection = ""
				st.LastError = err.Error()
				st.LastErrorAt = r.now()
			})
		}
		return err
	default:
		r.updateState(func(st *config.State) { st.Connection = "" })
		return nil
	}
}

// refreshAgents looks for the agent CLIs again, so one installed, updated or removed while poimo-agent runs needs no
// restart. A new one gets its login checked right away.
func (r *Runner) refreshAgents(ctx context.Context) {
	files := discovery.AgentFiles()
	find := r.FindAgents
	if find == nil {
		find = discovery.FindAgents
	}
	found := find(ctx)
	if ctx.Err() != nil {
		return
	}
	r.agentsMu.Lock()
	before, first := r.agents, r.agentFiles == ""
	r.agents, r.agentFiles = found, files+"\n" // never "" once looked for
	r.agentsMu.Unlock()
	has := func(list []machine.Agent, name string) bool {
		return slices.ContainsFunc(list, func(a machine.Agent) bool { return a.Name == name })
	}
	for _, a := range found {
		if !has(before, a.Name) {
			if !first {
				r.logger().Printf("found %s on this machine: %s", a.Name, a.Version)
			}
			r.auth.watch(a.Name)
			r.kickAuth()
		}
	}
	for _, a := range before {
		if !has(found, a.Name) {
			r.logger().Printf("%s is no longer installed on this machine", a.Name)
		}
	}
}

// agentsChanged says whether the agents' files are not the ones last looked at. It runs nothing, so every heartbeat
// asks it.
func (r *Runner) agentsChanged() bool {
	files := discovery.AgentFiles() + "\n"
	r.agentsMu.Lock()
	defer r.agentsMu.Unlock()
	return r.agentFiles != "" && r.agentFiles != files
}

// foundAgents are the agent CLIs on this machine.
func (r *Runner) foundAgents() []machine.Agent {
	r.agentsMu.Lock()
	defer r.agentsMu.Unlock()
	return slices.Clone(r.agents)
}

// AgentBlocker is what Sessions implements (session.Manager) to tell why it runs no session of an installed agent.
type AgentBlocker interface {
	Blocked(agent string) string
}

// agentStates are the agents this version can run, for `status`.
func (r *Runner) agentStates(auth []machine.AgentAuth) []config.AgentState {
	found := r.foundAgents()
	out := make([]config.AgentState, 0, len(discovery.KnownAgents))
	for _, name := range discovery.KnownAgents {
		st := config.AgentState{Name: name}
		for _, a := range found {
			if a.Name == name {
				st.Installed, st.Version = true, a.Version
			}
		}
		for _, a := range auth {
			if a.Agent == name {
				st.Login, st.Message = a.Status, a.Message
			}
		}
		if b, ok := r.Sessions.(AgentBlocker); ok && st.Installed {
			st.Blocked = b.Blocked(name)
		}
		out = append(out, st)
	}
	return out
}

// heartbeatLoop sends heartbeats and syncs the bindings whenever collie's bindings_version changes. bound is closed
// after the first successful sync (or the first heartbeat when there is no Remote).
func (r *Runner) heartbeatLoop(ctx context.Context, bound chan struct{}) error {
	var once sync.Once
	markBound := func() { once.Do(func() { close(bound) }) }
	backoff := time.Duration(0)
	failures := 0
	synced := ""
	for {
		r.reloadSettings()
		if r.agentsChanged() {
			r.refreshAgents(ctx)
		}
		hb := machine.Heartbeat{
			SupportedAgents: discovery.KnownAgents,
			AgentPurposes:   session.AgentPurposes(),
			Version:         version.Version,
			OS:              runtime.GOOS + "/" + runtime.GOARCH,
			MaxConcurrency:  r.maxConcurrency(),
			Agents:          r.foundAgents(),
			RootsCount:      len(r.settings().RootFolders),
			SelfUpdate:      r.selfUpdateSupport(),
			Capabilities:    machine.CurrentCapabilities,
		}
		if r.dispatcher != nil {
			hb.Running = r.dispatcher.Running()
			hb.AllowedAgents = r.dispatcher.AllowedAgents()
			hb.PermissionModes = r.dispatcher.PermissionModes()
		}
		if br, ok := r.Sessions.(BusyReporter); ok {
			hb.BusySessions = br.Busy()
		}
		// The accounts are resolved first: a state or limit seen on an account the agent left is not reported.
		accts := r.readAccounts()
		r.resolveAccounts(accts)
		hb.AgentAuth = r.auth.snapshot()
		states := r.agentStates(hb.AgentAuth)
		r.updateState(func(st *config.State) { st.Agents = states })
		hb.AgentLimits = r.limits.snapshot(r.now())
		hb.AgentUsage = r.usageSnapshot(r.now())
		hb.AgentAccounts = r.agentAccounts(accts)
		hb.ManagedClones, hb.RepoAccess = r.heartbeatAccess()
		hb.Capabilities.ManagedClones = r.Clones != nil && r.Remote != nil
		hb.Clones = r.heartbeatClones()
		hb.Browser = r.browserStatus()
		resp, err := r.API.Heartbeat(ctx, hb)
		switch {
		case err == nil:
			if failures > 0 {
				r.logger().Printf("connected to collie again after %d failed heartbeats", failures)
			}
			failures, backoff = 0, 0
			r.updateState(func(st *config.State) {
				st.LastHeartbeatAt = r.now()
				st.BindingsVersion = resp.BindingsVersion
				st.LastError = ""
				st.Running = hb.Running
			})
			r.codebasesChanged(resp.CodebasesVersion, false)
			// The probe is decided after the answer: a peer's fresh state for the same account makes it unneeded. Not
			// while the keys of a new salt are still to be sent: that heartbeat goes out now, and its answer decides.
			if !r.accountsAnswered(resp) {
				r.maybeProbe(ctx)
			}
			for _, id := range resp.DoneSessionIDs {
				r.markDone(id)
			}
			for _, st := range resp.StopSessions {
				r.stopSession(st.SessionID, st.Reason)
			}
			r.offerUpdate(ctx, resp.Update)
			if r.Remote == nil {
				markBound()
			} else if resp.BindingsVersion != synced || synced == "" || r.resync.Load() {
				if err := r.syncBindings(ctx); err != nil {
					if errors.Is(err, machine.ErrRevoked) || ctx.Err() != nil {
						return ignoreCanceled(ctx, err)
					}
					r.logger().Printf("syncing bindings: %v", err)
					r.noteError(err)
				} else {
					synced = resp.BindingsVersion
					markBound()
				}
			}
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, machine.ErrRevoked):
			return err
		default:
			r.maybeProbe(ctx) // collie cannot tell about peers now: the cached state alone decides
			failures++
			backoff = nextBackoff(backoff)
			r.logger().Printf("heartbeat failed (retrying in %s): %v", backoff, err)
			r.noteError(err)
		}
		wait := HeartbeatInterval
		if backoff > 0 {
			wait = backoff
		}
		if err := r.waitSignal(ctx, wait, r.beat); err != nil {
			return nil
		}
	}
}

// markDone passes collie's "this session has nothing left to do" (the cable's session_done or the heartbeat's
// done_session_ids) to the sessions, when they can act on it.
func (r *Runner) markDone(sessionID int64) {
	if dm, ok := r.Sessions.(DoneMarker); ok {
		dm.MarkDone(sessionID)
	}
}

// stopSession passes collie's "stop this session now" (the cable's session_stop or the heartbeat's stop_sessions) to
// the sessions, when they can act on it.
func (r *Runner) stopSession(sessionID int64, reason string) {
	if sr, ok := r.Sessions.(StopRequester); ok {
		sr.Stop(sessionID, reason)
	}
}

func ignoreCanceled(ctx context.Context, err error) error {
	if ctx.Err() != nil && !errors.Is(err, machine.ErrRevoked) {
		return nil
	}
	return err
}

// allowed is where binding folders may be: inside the root folders, or exactly a discovered repo when discovery is on. A
// managed use may only be in poimo-agent's own clones.
func (r *Runner) allowed() bindings.Allowed {
	a := bindings.Allowed{Roots: r.settings().RootFolders}
	if len(r.settings().DiscoverFrom()) > 0 {
		r.exactMu.Lock()
		a.Exact = slices.Clone(r.exact)
		r.exactMu.Unlock()
	}
	if r.Clones != nil {
		a.Own, a.Store = r.Clones.Folders(), r.Clones.Dir
	}
	return a
}

// setExact records the exact folders of the latest discovery and reports whether they changed.
func (r *Runner) setExact(repos []discovery.Repo) bool {
	var exact []string
	for _, repo := range repos {
		if repo.Source != discovery.SourceRoot {
			exact = append(exact, repo.Path)
		}
	}
	slices.Sort(exact)
	r.exactMu.Lock()
	defer r.exactMu.Unlock()
	if slices.Equal(exact, r.exact) {
		return false
	}
	r.exact = exact
	return true
}

// applyAllowed gives the dispatcher the current allowed folders, keeping its bindings. It holds syncMu so a sync in
// flight cannot put back the folders it read before.
func (r *Runner) applyAllowed() {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	r.dispatcher.SetAllowed(r.allowed())
}

// syncBindings fetches collie's bindings, applies the local config and hands them to the dispatcher.
func (r *Runner) syncBindings(ctx context.Context) error {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	server, err := r.Remote.Bindings(ctx)
	if err != nil {
		return err
	}
	allowed := r.allowed() // read under syncMu: a discovery that changes it after this point syncs again
	managed, served := r.resolveManaged(server)
	allowed.Managed = managed
	resolved := bindings.Resolve(server, r.settings(), allowed)
	before := r.dispatcher.PermissionModes()
	r.dispatcher.SetBindings(resolved, allowed)
	served()
	r.resync.Store(false)
	if !slices.Equal(before, r.dispatcher.PermissionModes()) {
		r.signalBeat() // collie learns the new modes now, not at the next heartbeat interval
	}
	r.logLowered(resolved)
	r.noteQABindings(resolved)
	states := make([]config.BindingState, 0, len(resolved))
	for _, b := range resolved {
		if !b.Usable() {
			r.logger().Printf("refusing binding %d (%s/%s): %s", b.RunnerID, b.Project, b.Codebase, b.Refused)
		}
		states = append(states, config.BindingState{RunnerID: b.RunnerID, Project: b.Project, Codebase: b.Codebase, Folder: b.Folder,
			Purpose: b.Purpose, Environment: b.Environment, Pinned: b.Pinned, Managed: b.Managed, Refused: b.Refused, PermissionMode: b.PermissionMode, PermissionFrom: b.PermissionFrom, FullLowered: b.FullLowered})
	}
	r.updateState(func(st *config.State) { st.Bindings = states })
	return nil
}

// logLowered logs each binding whose full from collie runs in auto, once until that changes. It runs under syncMu.
func (r *Runner) logLowered(bs []bindings.Binding) {
	lowered := map[int64]bool{}
	for _, b := range bs {
		if !b.FullLowered {
			continue
		}
		lowered[b.RunnerID] = true
		if !r.lowered[b.RunnerID] {
			r.logger().Printf("binding %d (%s/%s): poimo asked for permission mode full; it runs in %s, only this machine's config.json can set full", b.RunnerID, b.Project, b.Codebase, b.PermissionMode)
		}
	}
	r.lowered = lowered
}

// inventoryLoop looks for repos and reports the ones that match a codebase: now, every InventoryInterval, and right
// away when collie says the codebases changed (a rescan signal).
func (r *Runner) inventoryLoop(ctx context.Context) error {
	retry := time.Duration(0)
	for {
		wait := InventoryInterval
		if err := r.reportInventory(ctx); err != nil {
			if errors.Is(err, machine.ErrRevoked) {
				return err
			}
			if ctx.Err() != nil {
				return nil
			}
			// The refresh stays pending: retry soon, backing off, instead of waiting for the next interval.
			retry = min(max(retry*2, InventoryRetryMin), InventoryRetryMax)
			wait = retry
			r.logger().Printf("reporting repos (retrying in %s): %v", wait, err)
			r.noteError(err)
		} else {
			retry = 0
			r.inventoried.Store(true)
		}
		if err := r.waitSignal(ctx, wait, r.rescan); err != nil {
			return nil
		}
	}
}

// waitSignal waits d (through the injectable sleep) or a signal on ch (a rescan, a heartbeat now), whichever comes
// first. It returns an error only when ctx is done.
func (r *Runner) waitSignal(ctx context.Context, d time.Duration, ch <-chan struct{}) error {
	sleepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.sleep(sleepCtx, d) }()
	select {
	case <-ch:
		cancel()
		<-done
		return ctx.Err()
	case <-done:
		return ctx.Err()
	}
}

func (r *Runner) reportInventory(ctx context.Context) error {
	discover := r.Discover
	if discover == nil {
		discover = func(roots, sources []string) ([]discovery.Repo, []discovery.Skipped) {
			home, _ := os.UserHomeDir()
			return discovery.DiscoverAll(home, sources, roots)
		}
	}
	r.checkGit(ctx)
	r.checkGh(ctx)
	r.refreshAgents(ctx)
	repos, skipped := discover(r.settings().RootFolders, r.settings().DiscoverFrom())
	r.noteSkipped(skipped)
	// Discovered folders are allowed binding folders. When they change, the dispatcher's boundary changes right away
	// (a repo no longer trusted is refused from the next offer, whatever collie answers), and the bindings are synced
	// again so the ones refused for lack of a folder are checked again. A failed sync is retried by the next heartbeat
	// or scan.
	if changed := r.setExact(repos); len(r.settings().DiscoverFrom()) > 0 && r.dispatcher != nil && (changed || r.resync.Load()) {
		if changed {
			r.applyAllowed()
		}
		if err := r.syncBindings(ctx); err != nil {
			r.resync.Store(true)
			if errors.Is(err, machine.ErrRevoked) {
				return err
			}
			r.logger().Printf("syncing bindings after discovery: %v", err)
		}
	}
	codebases, err := r.Remote.Codebases(ctx)
	if err != nil {
		return err
	}
	changed := r.setCodebases(codebases)
	inv := discovery.Inventory(discovery.Match(repos, codebases))
	err = r.Remote.PutInventory(ctx, inv)
	if changed || err == nil { // not at every retry of a report that fails
		r.access.signal()
	}
	if err != nil {
		return err
	}
	r.updateState(func(st *config.State) { st.Repos = len(inv) })
	return nil
}

// connectionLoop keeps the cable up, reconnecting with backoff, and long-polls while it is down.
func (r *Runner) connectionLoop(ctx context.Context) error {
	backoff := time.Second
	for {
		if r.Cable != nil {
			subscribedAt := time.Time{}
			cableCtx, stopCable := context.WithCancel(ctx)
			err := r.Cable.Run(cableCtx, func() {
				subscribedAt = r.now()
				r.updateState(func(st *config.State) { st.Connection = "cable" })
				r.logger().Print("connected to collie over the cable")
			}, func(d machine.Dispatch) {
				// Ack outside the read loop: an ack is an HTTP call and the cable must keep reading pings.
				// The ack runs on the runner's context, so it can outlive this socket: a revocation it finds stops the
				// whole runner, not just this connection.
				go func() {
					if err := r.dispatcher.Handle(ctx, d); err != nil {
						r.stop(err)
					}
				}()
			}, func(version string) { r.codebasesChanged(version, true) }, func() {
				r.logger().Print("collie asks to update poimo-agent: sending a heartbeat now")
				r.signalBeat()
			}, r.markDone, r.stopSession)
			stopCable()
			if ctx.Err() != nil {
				return nil
			}
			// collie refused the machine token on the cable (a 401 on the upgrade, or disconnect: unauthorized): the
			// machine was revoked, like any other 401. Stop instead of falling back to the long-poll.
			if errors.Is(err, cable.ErrUnauthorized) {
				return fmt.Errorf("%w (%v)", machine.ErrRevoked, err)
			}
			if !subscribedAt.IsZero() && r.now().Sub(subscribedAt) > time.Minute {
				backoff = time.Second // it was healthy for a while: reconnect quickly
			}
			r.logger().Printf("cable down (%v): long-polling, reconnecting in %s", err, backoff)
		}
		r.updateState(func(st *config.State) { st.Connection = "long-poll" })
		if err := r.pollFor(ctx, backoff); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if r.Cable == nil {
			continue
		}
		backoff *= 2
		if backoff > MaxCableBackoff {
			backoff = MaxCableBackoff
		}
	}
}

// pollFor long-polls GET /machine/v1/dispatches for about d (at least one poll), handling each offer.
func (r *Runner) pollFor(ctx context.Context, d time.Duration) error {
	deadline := r.now().Add(d)
	for {
		wait := deadline.Sub(r.now())
		if wait < time.Second {
			wait = time.Second
		}
		if wait > 25*time.Second {
			wait = 25 * time.Second
		}
		offers, err := r.Remote.PollDispatches(ctx, wait)
		switch {
		case errors.Is(err, machine.ErrRevoked):
			return err
		case ctx.Err() != nil:
			return nil
		case err != nil:
			r.logger().Printf("long-poll: %v", err)
			if err := r.sleep(ctx, 5*time.Second); err != nil {
				return nil
			}
		}
		for _, o := range offers {
			if err := r.dispatcher.Handle(ctx, o); err != nil {
				return err
			}
		}
		if !r.now().Before(deadline) {
			return nil
		}
	}
}

func nextBackoff(d time.Duration) time.Duration {
	if d == 0 {
		return 5 * time.Second
	}
	d *= 2
	if d > MaxBackoff {
		return MaxBackoff
	}
	return d
}

// Lock takes the profile's single-instance lock. The returned function releases it. The OS releases it too if the
// process dies, so a crash never leaves a stale lock.
func Lock(p config.Profile) (func(), error) {
	if err := p.EnsureDir(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p.LockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrAlreadyRunning
		}
		return nil, fmt.Errorf("locking %s: %w", p.LockPath(), err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// IsLocked reports whether a `run` of the profile holds the lock right now.
func IsLocked(p config.Profile) bool {
	f, err := os.OpenFile(p.LockPath(), os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}
