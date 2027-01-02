package cli

import (
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/collies-ai/collie-agent/internal/agent"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/version"
)

// statusReport is what `status --json` prints. Every field is always there, null when it does not apply. It is built
// field by field, never from the credentials or the pending pairing as a whole, so neither's secret can end up in it.
type statusReport struct {
	Version string         `json:"version"`
	Paired  bool           `json:"paired"`
	Server  *string        `json:"server"`
	Machine *statusMachine `json:"machine"`
	Running bool           `json:"running"`
	// Revoked is whether collie rejected this pairing's token: only `pair --force` helps.
	Revoked       bool       `json:"revoked"`
	LastHeartbeat *time.Time `json:"last_heartbeat"`
	Roots         []string   `json:"roots"`
	// Repos is how many repos matching a codebase the last inventory reported.
	Repos int `json:"repos"`
	// Cloning is whether clone_repos lets poimo-agent clone repositories, and Clones its own clones.
	Cloning bool           `json:"cloning"`
	Clones  []statusClone  `json:"clones"`
	Agents  []statusAgent  `json:"agents"`
	Browser *statusBrowser `json:"browser"`
	// QAAccounts says which projects and codebases have a test account, never the account.
	QAAccounts []statusQAAccount `json:"qa_accounts"`
	// QAPasskeys are the saved passkeys of the named ones.
	QAPasskeys []statusQAPasskey `json:"qa_passkeys"`
	// QAStore is where the passwords and passkeys of the named ones are.
	QAStore *statusQAStore `json:"qa_store"`
	Service *statusService `json:"service"`
}

type statusMachine struct {
	// ID is collie's machine id: a number, as collie sends it.
	ID   any    `json:"id"`
	Name string `json:"name"`
}

// statusClone is one of poimo-agent's own clones: State is cloning, ready or failed, Reason why it failed or is being
// tried again, and Folder where it is once ready.
type statusClone struct {
	Repo   string    `json:"repo"`
	State  string    `json:"state"`
	Reason *string   `json:"reason"`
	Folder *string   `json:"folder"`
	At     time.Time `json:"at"`
	// RepoSetupUnder is the earlier name config.json's repo_setup still has for it, null when there is none.
	RepoSetupUnder *string `json:"repo_setup_under"`
}

type statusAgent struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Version   string `json:"version,omitempty"`
	// Login is ok, failed or unknown.
	Login   string `json:"login"`
	Message string `json:"message,omitempty"`
	Blocked string `json:"blocked,omitempty"`
}

// statusBrowser is the QA browser: the fields the heartbeat carries, and what the check said.
type statusBrowser struct {
	Status    string     `json:"status"`
	Reason    *string    `json:"reason"`
	Engine    string     `json:"engine"`
	CheckedAt *time.Time `json:"checked_at"`
	Message   string     `json:"message,omitempty"`
}

type statusQAAccount struct {
	Project string `json:"project"`
	// Codebase is null for the whole project's account.
	Codebase *string `json:"codebase"`
	// Account is the name in poimo of a project's named account, Site the one its password is for and Hosts the ones it
	// worked on, which tell two of one site apart. They are null for an account of this machine (qa set without --account).
	Account *string  `json:"account"`
	Site    *string  `json:"site"`
	Hosts   []string `json:"hosts"`
	// Readable is whether its password can be read now, and Reason why not.
	Readable bool    `json:"readable"`
	Reason   *string `json:"reason"`
}

// statusQAPasskey is a saved passkey: Origin is the address it was made at, and Readable and Reason as for an account.
type statusQAPasskey struct {
	Project    string     `json:"project"`
	Account    string     `json:"account"`
	Origin     string     `json:"origin"`
	RPID       string     `json:"rp_id"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	Readable   bool       `json:"readable"`
	Reason     *string    `json:"reason"`
}

// statusQAStore is where the passwords of named accounts are kept: Backend is null until one is chosen, and State ok,
// locked, denied, unavailable, not_chosen or error, with a Message unless it is ok.
type statusQAStore struct {
	Backend *string `json:"backend"`
	State   string  `json:"state"`
	Message *string `json:"message"`
}

type statusService struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Running   bool   `json:"running"`
	Detail    string `json:"detail,omitempty"`
	Warning   string `json:"warning,omitempty"`
}

// statusJSON prints the profile's state as JSON. It exits 0 whenever the state could be read, paired or not.
func (a *App) statusJSON(p config.Profile) int {
	creds, err := p.LoadCredentials()
	if err != nil && !errors.Is(err, config.ErrNotPaired) {
		return a.fail(err)
	}
	st, err := p.LoadState()
	if err != nil {
		return a.fail(err)
	}
	settings, err := p.LoadSettings()
	if err != nil {
		return a.fail(err)
	}
	out := statusReport{Version: version.Version, Running: agent.IsLocked(p), Roots: settings.RootFolders, Agents: []statusAgent{}, Cloning: settings.CloneRepos.Enabled(), Clones: []statusClone{}}
	if out.Roots == nil {
		out.Roots = []string{}
	}
	if creds != nil {
		out.Paired, out.Server = true, &creds.Server
		out.Machine = &statusMachine{ID: creds.MachineID, Name: creds.Name}
		if id, err := strconv.ParseInt(creds.MachineID, 10, 64); err == nil {
			out.Machine.ID = id
		}
		// The state file outlives a pairing: what it says about an earlier machine is not about this one.
		if st.MachineID == creds.MachineID {
			out.Revoked, out.Repos = st.Revoked, st.Repos
			orNull := func(s string) *string {
				if s == "" {
					return nil
				}
				return &s
			}
			for _, c := range st.Clones {
				out.Clones = append(out.Clones, statusClone{Repo: c.Repo, State: c.State, Reason: orNull(c.Reason), Folder: orNull(c.Folder), At: c.At.UTC(), RepoSetupUnder: orNull(staleRepoSetup(settings, c))})
			}
			if !st.LastHeartbeatAt.IsZero() {
				at := st.LastHeartbeatAt.UTC()
				out.LastHeartbeat = &at
			}
		}
	}
	agents, _ := a.agentStates(out.Running, st)
	for _, ag := range agents {
		login := ag.Login
		if login == "" {
			login = "unknown"
		}
		out.Agents = append(out.Agents, statusAgent{Name: ag.Name, Installed: ag.Installed, Version: ag.Version, Login: login, Message: ag.Message, Blocked: ag.Blocked})
	}
	accounts, err := p.LoadQAAccounts()
	if err != nil {
		return a.fail(err)
	}
	out.QAAccounts = []statusQAAccount{}
	for _, acc := range accounts {
		q := statusQAAccount{Project: acc.Project, Readable: true}
		if acc.Codebase != "" {
			q.Codebase = &acc.Codebase
		}
		out.QAAccounts = append(out.QAAccounts, q)
	}
	store, named := a.namedAccounts(p)
	out.QAStore = &statusQAStore{State: stateCode(store.Err)}
	if store.Backend != "" {
		out.QAStore.Backend = &store.Backend
	}
	if store.Err != nil {
		text := store.Err.Error()
		out.QAStore.Message = &text
	}
	for _, n := range named {
		where := string(n.Site)
		q := statusQAAccount{Project: n.Project, Account: &n.Account, Site: &where, Hosts: append([]string{}, n.Hosts...), Readable: n.err == nil}
		if n.err != nil {
			reason := stateCode(n.err)
			q.Reason = &reason
		}
		out.QAAccounts = append(out.QAAccounts, q)
	}
	passkeys, err := a.namedPasskeys(p, store)
	if err != nil {
		return a.fail(err)
	}
	out.QAPasskeys = []statusQAPasskey{}
	for _, k := range passkeys {
		q := statusQAPasskey{Project: k.Project, Account: k.Account, Origin: k.Origin, RPID: k.RPID, CreatedAt: k.CreatedAt, Readable: k.err == nil}
		if !k.LastUsedAt.IsZero() {
			q.LastUsedAt = &k.LastUsedAt
		}
		if k.err != nil {
			reason := stateCode(k.err)
			q.Reason = &reason
		}
		out.QAPasskeys = append(out.QAPasskeys, q)
	}
	bst, _ := a.browserState(p, out.Running, st)
	bs := agent.BrowserStatusOf(bst, agent.BrowserEngine(p.OwnChrome()), time.Now())
	out.Browser = &statusBrowser{Status: bs.Status, Reason: bs.Reason, Engine: bs.Engine, CheckedAt: bs.CheckedAt}
	if bst != nil {
		out.Browser.Message = bst.Message
	}
	if m, err := a.serviceManagerFor(p); err == nil {
		s, _ := m.Status()
		out.Service = &statusService{Name: m.Name(), Installed: s.Installed, Running: s.Running, Detail: s.Detail, Warning: s.Warning}
	}
	enc := json.NewEncoder(a.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return a.fail(err)
	}
	return exitOK
}
