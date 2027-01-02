package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/secrets"
	"github.com/collies-ai/collie-agent/internal/site"
)

// Who hands out a password: the running poimo-agent, over a private socket for each QA session. `qa-mcp browser` keeps
// none and is told none in its arguments; it asks here for each one it types.

// QAService is what `qa-mcp browser` asks. An error is for the agent, with no value in it.
type QAService interface {
	Ask(ctx context.Context, r QARequest) (QAReply, error)
}

// What a QARequest asks for.
const (
	qaStart  = "start"  // the browser to run
	qaNames  = "names"  // the names the session types
	qaFill   = "fill"   // the value of Name, to type in a page of Origin
	qaCreate = "create" // a new password for Account, on the site of Origin
	qaResult = "result" // whether the app took the password of Account typed last
)

// QARequest is one line of JSON.
type QARequest struct {
	Op      string `json:"op"`
	Name    string `json:"name,omitempty"`
	Account string `json:"account,omitempty"`
	// Origin is the one of the field's frame, as the browser has it. Room is the field's maxlength, less than 0 for none.
	Origin    string   `json:"origin,omitempty"`
	Room      int      `json:"room"`
	Pattern   string   `json:"pattern,omitempty"`
	MustMatch []string `json:"must_match,omitempty"`
	Accepted  bool     `json:"accepted,omitempty"`
	// Origins are, for a passkey, the ones of the tab's page and of its frames, as the browser has them, the page's first.
	Origins []string   `json:"origins,omitempty"`
	Passkey *QAPasskey `json:"passkey,omitempty"`
}

// QAReply is one line of JSON.
type QAReply struct {
	Error   string `json:"error,omitempty"`
	Browser struct {
		Node, Server, Executable string
	} `json:"browser"`
	// Values are for the answers' cleaning, and for a fill the one to type, alone.
	Values []QAValue `json:"values,omitempty"`
	Names  []string  `json:"names,omitempty"`
	// Passkey is the one to load in the tab.
	Passkey *QAPasskey `json:"passkey,omitempty"`
	// Said is what the agent is told.
	Said string `json:"said,omitempty"`
}

// QASocket is the service of the session that has this socket.
type QASocket string

func (s QASocket) Ask(ctx context.Context, r QARequest) (QAReply, error) {
	var reply QAReply
	gone := errors.New("poimo-agent did not answer on this machine. Try again; if it stays so, call pass_task and say so")
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", string(s))
	if err != nil {
		return reply, gone
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if json.NewEncoder(conn).Encode(r) != nil || json.NewDecoder(conn).Decode(&reply) != nil {
		return QAReply{}, gone
	}
	if reply.Error != "" {
		return QAReply{}, errors.New(reply.Error)
	}
	return reply, nil
}

// accountsAPI says which test accounts a session holds now.
type accountsAPI interface {
	TestAccounts(ctx context.Context, sessionID int64) ([]machine.TestAccount, error)
}

// qaStore is what a session uses of secrets.Store.
type qaStore interface {
	Entries() ([]secrets.Entry, error)
	Get(ctx context.Context, id string) (secrets.Record, error)
	Prepare(ctx context.Context) (chosen string, err error)
	Update(ctx context.Context, pick func([]secrets.Entry) (secrets.Entry, error), change func(*secrets.Record) error) (secrets.Entry, error)
	Passkeys() ([]secrets.Passkey, error)
	AddPasskey(ctx context.Context, r secrets.PasskeyRecord) (secrets.Passkey, error)
	UpdatePasskey(ctx context.Context, id string, change func(*secrets.PasskeyRecord)) (secrets.PasskeyRecord, error)
	RemovePasskeys(ctx context.Context, pick func([]secrets.Passkey) []secrets.Passkey) ([]secrets.Passkey, error)
}

// qaService is the service of one session.
type qaService struct {
	api     accountsAPI
	session int64
	project string // its slug
	start   QAReply
	own     *QAProfileAccount // this machine's account for the project, nil for none
	store   qaStore
	// teach keeps a value out of all the session logs and sends, from before it is handed out, and teachKey a passkey's key.
	teach, teachKey func(value string)
	logf            func(format string, args ...any)

	program  string // the only one that is answered
	listener *net.UnixListener
	folder   string        // made for the socket, "" when it is in the session's
	ready    chan struct{} // closed once process is known
	process  process

	mu       sync.Mutex        // one request at a time
	made     map[string]string // by account, the id of the pending one this session made last
	typed    map[string]typedPassword
	rejected map[rejection]bool
	passkeys qaPasskeys
}

// typedPassword is the last password of an account a page got.
type typedPassword struct {
	entry string
	value secrets.Secret
	site  site.Site
	host  string
	at    time.Time
}

type rejection struct {
	account string
	value   secrets.Secret
}

func newQAService(api accountsAPI, session int64, project string, store *secrets.Store) *qaService {
	return &qaService{api: api, session: session, project: project, store: store, teach: func(string) {}, teachKey: func(string) {},
		passkeys: qaPasskeys{refused: map[refusedPasskey]bool{}, given: map[string]givenPasskey{}}, logf: func(string, ...any) {},
		made: map[string]string{}, typed: map[string]typedPassword{}, rejected: map[rejection]bool{}}
}

// socketPathMax is the longest path a socket can have on every system.
const socketPathMax = 100

// requestLimit bounds one request, with what poimo and the store take.
const requestLimit = 60 * time.Second

// listen opens the socket in dir, the session's own private folder, or in a new one when that path is too long.
func (q *qaService) listen(dir string) (socket string, err error) {
	socket = filepath.Join(dir, "qa.sock")
	if len(socket) > socketPathMax {
		if q.folder, err = os.MkdirTemp("", "poimo-qa-"); err != nil { // 0700
			return "", err
		}
		socket = filepath.Join(q.folder, "qa.sock")
	}
	q.program, q.ready = resolved(q.program), make(chan struct{})
	if q.listener, err = net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"}); err != nil {
		q.close()
		return "", err
	}
	go func() {
		for {
			conn, err := q.listener.AcceptUnix()
			if err != nil {
				return
			}
			go q.serve(conn)
		}
	}()
	return socket, nil
}

// began says which process the session is: who does not descend from it gets nothing.
func (q *qaService) began(pid int) {
	p, err := processOf(pid)
	if err != nil {
		q.logf("session %d: its process could not be read, so its browser is refused: %v", q.session, err)
		return
	}
	q.process = p
	close(q.ready)
}

func (q *qaService) close() {
	if q.listener != nil {
		q.listener.Close()
	}
	if q.folder != "" {
		os.RemoveAll(q.folder)
	}
}

func (q *qaService) serve(conn *net.UnixConn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(requestLimit))
	ctx, cancel := context.WithTimeout(context.Background(), requestLimit)
	defer cancel()
	var r QARequest
	if json.NewDecoder(io.LimitReader(conn, 64<<10)).Decode(&r) != nil {
		return
	}
	select {
	case <-q.ready:
	case <-ctx.Done():
		return
	}
	reply, err := QAReply{}, error(nil)
	again, err := checkCaller(conn, q.program, q.process)
	if err == nil {
		if reply, err = q.Ask(ctx, r); err == nil {
			err = again()
		}
	}
	if err != nil {
		reply = QAReply{Error: err.Error()}
	}
	_ = json.NewEncoder(conn).Encode(reply)
}

// Ask answers one request of the session's.
func (q *qaService) Ask(ctx context.Context, r QARequest) (QAReply, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if r.Op == qaStart {
		reply := q.start
		if q.own != nil {
			// The page can show them before they are typed. That they are typed is asked for each time, as any other.
			values, err := q.own.Values(ctx)
			if err != nil {
				return QAReply{}, err
			}
			reply.Values = values
		}
		return reply, nil
	}
	if r.Passkey != nil && r.Passkey.Key != "" {
		q.teachKey(r.Passkey.Key) // whether it is saved or not
	}
	if r.Op == qaPasskeyUsed {
		return q.passkeyUsed(ctx, r)
	}
	ask := q.accounts
	switch r.Op {
	case qaPasskeyReady, qaPasskeyLoad, qaPasskeySave, qaPasskeyResult:
		ask = q.heldAccounts
	}
	accounts, err := ask(ctx)
	if err != nil {
		return QAReply{}, err
	}
	switch r.Op {
	case qaNames:
		return QAReply{Names: namesOf(accounts)}, nil
	case qaFill:
		if len(accounts) == 0 {
			return q.fillOwn(ctx, r)
		}
		return q.fill(ctx, r, accounts)
	case qaCreate:
		return q.create(ctx, r, accounts)
	case qaResult:
		return q.result(ctx, r, accounts)
	case qaPasskeyReady:
		return q.passkeyReady(ctx, r, accounts)
	case qaPasskeyLoad:
		return q.passkeyLoad(ctx, r, accounts)
	case qaPasskeySave:
		return q.passkeySave(ctx, r, accounts)
	case qaPasskeyResult:
		return q.passkeyResult(ctx, r, accounts)
	}
	return QAReply{}, errors.New("poimo-agent was updated while this session ran. Call pass_task and say so")
}

// accounts are the named ones the session holds now, none when its task names none or poimo does not know of them.
func (q *qaService) accounts(ctx context.Context) ([]machine.TestAccount, error) {
	accounts, err := q.heldAccounts(ctx)
	if errors.Is(err, machine.ErrNoTestAccounts) {
		return nil, nil
	}
	return accounts, err
}

// heldAccounts are the same ones, also none, but only when poimo confirmed that the session holds its task. A poimo that
// does not know of named accounts confirms nothing: that is an error here, and it is machine.ErrNoTestAccounts.
func (q *qaService) heldAccounts(ctx context.Context) ([]machine.TestAccount, error) {
	accounts, err := q.api.TestAccounts(ctx, q.session)
	var status *machine.StatusError
	switch {
	case errors.Is(err, machine.ErrNoTestAccounts):
		return nil, fmt.Errorf("poimo did not confirm that this session holds its task, and passkeys need that. Call pass_task and say so (%w)", err)
	case errors.As(err, &status) && status.Code != "":
		return nil, fmt.Errorf("poimo says this session does not hold its task now (%s). Claim it, or renew its lease with report_progress, and try again", status.Code)
	case err != nil:
		return nil, errors.New("poimo did not say which test accounts this session holds. Try again in a moment; if it stays so, call pass_task and say so")
	}
	return accounts, nil
}

var notInName = regexp.MustCompile(`[^A-Z0-9]`)

// namesOf are the names typed for the accounts' passwords, in their order: OWNER_PASSWORD for owner. Two that would have
// the same one have their id in it.
func namesOf(accounts []machine.TestAccount) []string {
	plain := func(a machine.TestAccount) string { return notInName.ReplaceAllString(strings.ToUpper(a.Name), "_") }
	var names []string
	for _, a := range accounts {
		name, same := plain(a), 0
		for _, other := range accounts {
			if plain(other) == name {
				same++
			}
		}
		if same > 1 {
			name = fmt.Sprintf("%s_%d", name, a.ID)
		}
		names = append(names, name+"_PASSWORD")
	}
	return names
}

func listed(accounts []machine.TestAccount) string {
	var all []string
	for i, name := range namesOf(accounts) {
		all = append(all, name+" ("+accounts[i].Name+")")
	}
	return strings.Join(all, ", ")
}

// pageOf is the site and the exact host of a page, when it is one to type in.
func pageOf(origin, name string) (site.Site, string, error) {
	here, err := site.OfPage(origin)
	if errors.Is(err, site.ErrNotSecure) {
		return "", "", errors.New(name + " is typed only in https pages, and in http ones of this machine (localhost).")
	}
	host, errHost := site.Host(origin)
	if err != nil || errHost != nil {
		return "", "", errors.New("the field is not in a web page with an address of its own.")
	}
	return here, host, nil
}

func tooLong(name string, room int) error {
	return fmt.Errorf("%s is longer than the field takes (its maxlength is %d).", name, room)
}

// fillOwn is the value of this machine's own account.
func (q *qaService) fillOwn(ctx context.Context, r QARequest) (QAReply, error) {
	if r.Name != qaUsernameName && r.Name != qaPasswordName {
		return QAReply{}, fmt.Errorf("%s would be the password of a test account the task names, and it names none. To type that very text, write it in another way.", r.Name)
	}
	if q.own == nil {
		return QAReply{}, fmt.Errorf("this session has no value for %s: this machine has no test account for this project. If the check needs one to sign in, call pass_task and say so.", r.Name)
	}
	values, err := q.own.Values(ctx)
	if err != nil {
		return QAReply{}, fmt.Errorf("%w. Call pass_task and say so.", err)
	}
	v := values[slices.IndexFunc(values, func(v QAValue) bool { return v.Name == r.Name })]
	here, _, err := pageOf(r.Origin, r.Name)
	if err != nil {
		return QAReply{}, err
	}
	if !slices.Contains(v.Sites, here) {
		var sites []string
		for _, s := range v.Sites {
			sites = append(sites, string(s))
		}
		return QAReply{}, fmt.Errorf("this field is on the site %s, and %s is typed only on %s. If the app really signs in there, a person allows it on this machine with:\n%s %s\nDo not look for another way: call pass_task and quote that command.",
			here, r.Name, strings.Join(sites, ", "), v.Allow, shellWord(string(here)))
	}
	if r.Room >= 0 && utf16Len(v.Value) > r.Room {
		return QAReply{}, tooLong(r.Name, r.Room)
	}
	return QAReply{Values: []QAValue{v}}, nil
}

// storeProblem is an error of the store for the agent: only a person can do something about it.
func storeProblem(err error) error {
	return fmt.Errorf("%s Call pass_task and quote this", strings.TrimSuffix(err.Error(), ".")+".")
}

// saved is a password that can be typed.
type saved struct {
	entry   secrets.Entry
	pending string // its id, "" for the confirmed one
	value   secrets.Secret
}

// entries are the ones of an account on a site, the ones that worked on this exact host first. Of those, first the one
// that is of no other host.
func (q *qaService) entries(all []secrets.Entry, a machine.TestAccount, s site.Site, host string) []secrets.Entry {
	all = slices.DeleteFunc(slices.Clone(all), func(e secrets.Entry) bool {
		// With another address it is the password of an account that is no more.
		return e.Kind != secrets.Login || e.Project != q.project || e.Account != a.Name || e.Site != s || e.Email != "" && !strings.EqualFold(e.Email, a.Address)
	})
	rank := func(e secrets.Entry) int {
		if slices.Contains(e.Hosts, host) {
			return len(e.Hosts)
		}
		return 1 << 20
	}
	slices.SortStableFunc(all, func(x, y secrets.Entry) int { return rank(x) - rank(y) })
	return all
}

// choose finds what to type for an account. In an entry: the password this session made, then the ones that were typed
// and never confirmed, since the app may have taken one, the last first, then the confirmed one. One that was made and
// never typed is not known to any app. any says whether there was one at all, refused in this session or not.
func (q *qaService) choose(ctx context.Context, a machine.TestAccount, s site.Site, host string) (found *saved, any bool, err error) {
	all, err := q.store.Entries()
	if err != nil {
		return nil, false, storeProblem(err)
	}
	for _, e := range q.entries(all, a, s, host) {
		r, err := q.store.Get(ctx, e.ID)
		if errors.Is(err, secrets.ErrNotFound) {
			continue // somebody deleted it in the system's own app
		}
		if err != nil {
			return nil, false, storeProblem(err)
		}
		pending := slices.DeleteFunc(slices.Clone(r.Pending), func(p secrets.Pending) bool { return p.TypedAt.IsZero() && p.ID != q.made[a.Name] })
		slices.SortStableFunc(pending, func(x, y secrets.Pending) int {
			if made := q.made[a.Name]; made != "" && (x.ID == made) != (y.ID == made) {
				if x.ID == made {
					return -1
				}
				return 1
			}
			return y.TypedAt.Compare(x.TypedAt)
		})
		var options []saved
		for _, p := range pending {
			options = append(options, saved{e, p.ID, p.Value})
		}
		if r.Confirmed.Reveal() != "" {
			options = append(options, saved{e, "", r.Confirmed})
		}
		for _, o := range options {
			any = true
			if !q.rejected[rejection{a.Name, o.value}] {
				return &o, true, nil
			}
		}
	}
	return nil, any, nil
}

func byID(id string) func([]secrets.Entry) (secrets.Entry, error) {
	return func(all []secrets.Entry) (secrets.Entry, error) {
		if i := slices.IndexFunc(all, func(e secrets.Entry) bool { return e.ID == id }); i >= 0 {
			return all[i], nil
		}
		return secrets.Entry{}, errors.New("the saved password was removed from this machine meanwhile")
	}
}

const resetByEmail = "Reset it in the app with an email to the account's own address, and call create_password on the field for the new password."

// fill is the password of a named account.
func (q *qaService) fill(ctx context.Context, r QARequest, accounts []machine.TestAccount) (QAReply, error) {
	i := slices.Index(namesOf(accounts), r.Name)
	if i < 0 {
		return QAReply{}, fmt.Errorf("%s is not one of this session's names. Its task names test accounts, and only their passwords are typed: %s. An account's address is typed as it is.", r.Name, listed(accounts))
	}
	a := accounts[i]
	here, host, err := pageOf(r.Origin, r.Name)
	if err != nil {
		return QAReply{}, err
	}
	found, any, err := q.choose(ctx, a, here, host)
	switch {
	case err != nil:
		return QAReply{}, err
	case found == nil && any:
		return QAReply{}, fmt.Errorf("the app took none of the passwords this machine has for %s on the site %s. %s", a.Name, here, resetByEmail)
	case found == nil:
		return QAReply{}, fmt.Errorf("this machine has no saved password for the account %s on the site %s. If the account is new in the app, sign up and call create_password on the form's password field. If it exists there, reset its password by email.", a.Name, here)
	case r.Room >= 0 && utf16Len(found.value.Reveal()) > r.Room:
		return QAReply{}, tooLong(r.Name, r.Room)
	}
	now := time.Now().UTC()
	if found.pending != "" {
		// Before it is typed: from then on the app may have it.
		if _, err := q.store.Update(ctx, byID(found.entry.ID), func(rec *secrets.Record) error {
			i := slices.IndexFunc(rec.Pending, func(p secrets.Pending) bool { return p.ID == found.pending })
			if i < 0 {
				return errors.New("the saved password was removed from this machine meanwhile")
			}
			if rec.Pending[i].TypedAt.IsZero() {
				rec.Pending[i].TypedAt = now
			}
			return nil
		}); err != nil {
			return QAReply{}, storeProblem(err)
		}
	}
	q.teach(found.value.Reveal())
	q.typed[a.Name] = typedPassword{entry: found.entry.ID, value: found.value, site: here, host: host, at: now}
	return QAReply{Values: []QAValue{{Name: r.Name, Value: found.value.Reveal(), Password: true}}, Names: namesOf(accounts)}, nil
}

// account is the one the agent means, by its name or by the name of its password.
func account(accounts []machine.TestAccount, named, tool string) (machine.TestAccount, string, error) {
	if len(accounts) == 0 {
		return machine.TestAccount{}, "", errors.New(tool + " is for the test accounts a task names, and the task of this session names none.")
	}
	names := namesOf(accounts)
	for i, a := range accounts {
		if a.Name == named || names[i] == named {
			return a, names[i], nil
		}
	}
	return machine.TestAccount{}, "", fmt.Errorf("the task does not name that account. It names: %s.", listed(accounts))
}

// oldUntyped is when a password nobody typed is dropped: another session may still be about to type a newer one.
const oldUntyped = time.Hour

func (q *qaService) create(ctx context.Context, r QARequest, accounts []machine.TestAccount) (QAReply, error) {
	a, name, err := account(accounts, r.Account, "create_password")
	if err != nil {
		return QAReply{}, err
	}
	here, host, err := pageOf(r.Origin, name)
	if err != nil {
		return QAReply{}, err
	}
	value, err := newPassword(r.Pattern, r.MustMatch)
	if err != nil {
		return QAReply{}, fmt.Errorf("%w.", err)
	}
	if n := len(value.Reveal()); r.Room >= 0 && n > r.Room {
		return QAReply{}, fmt.Errorf("the pattern gives %d characters and the field takes only %d (its maxlength).", n, r.Room)
	}
	chosen, err := q.store.Prepare(ctx)
	if err != nil {
		return QAReply{}, storeProblem(err)
	}
	if chosen != "" {
		q.logf("passwords of named test accounts are kept in this machine's %s from now on", secrets.Spoken(chosen))
	}
	var made secrets.Pending
	var shared []secrets.Entry // of this host and others
	if _, err := q.store.Update(ctx, func(all []secrets.Entry) (secrets.Entry, error) {
		shared = nil
		for _, e := range q.entries(all, a, here, host) {
			switch {
			case len(e.Hosts) == 1 && e.Hosts[0] == host:
				return e, nil
			case slices.Contains(e.Hosts, host):
				shared = append(shared, e)
			}
		}
		// Two hosts that shared a password no longer do: each has an entry, or this one would take the other's.
		return secrets.Entry{Project: q.project, Account: a.Name, Email: a.Address, Site: here, Hosts: []string{host}}, nil
	}, func(rec *secrets.Record) error {
		now := time.Now()
		rec.Pending = slices.DeleteFunc(rec.Pending, func(p secrets.Pending) bool {
			return p.TypedAt.IsZero() && (p.ID == q.made[a.Name] || now.Sub(p.CreatedAt) > oldUntyped)
		})
		made = rec.AddPending(value, now)
		return nil
	}); err != nil {
		return QAReply{}, storeProblem(err)
	}
	q.leaveHost(ctx, shared, host)
	q.teach(value.Reveal())
	q.made[a.Name] = made.ID
	q.logf("session %d: made a password for the test account %s on %s", q.session, a.Name, host)
	return QAReply{Names: namesOf(accounts), Said: fmt.Sprintf("Made and saved a password for %s on %s. You do not see it: type %s as the whole value of this field, and of the one that repeats it if there is one. "+
		"Then sign in with it and call password_result.", a.Name, host, name)}, nil
}

// leaveHost takes a host out of entries. When it cannot, they are only tried later than they should.
func (q *qaService) leaveHost(ctx context.Context, entries []secrets.Entry, host string) {
	for _, e := range entries {
		if _, err := q.store.Update(ctx, byID(e.ID), func(r *secrets.Record) error {
			r.Hosts = slices.DeleteFunc(r.Hosts, func(h string) bool { return h == host })
			return nil
		}); err != nil {
			q.logf("session %d: %s still counts as a host of another saved password: %v", q.session, host, err)
		}
	}
}

func (q *qaService) result(ctx context.Context, r QARequest, accounts []machine.TestAccount) (QAReply, error) {
	a, name, err := account(accounts, r.Account, "password_result")
	if err != nil {
		return QAReply{}, err
	}
	last, ok := q.typed[a.Name]
	if !ok {
		return QAReply{}, fmt.Errorf("no password of %s was typed in this session.", a.Name)
	}
	refused := rejection{a.Name, last.value}
	reply := QAReply{Names: namesOf(accounts)}
	if !r.Accepted {
		q.rejected[refused] = true
		next, _, err := q.choose(ctx, a, last.site, last.host)
		switch {
		case err != nil:
			return QAReply{}, err
		case next != nil:
			reply.Said = fmt.Sprintf("This machine has another saved password for %s: type %s again and sign in.", a.Name, name)
		default:
			reply.Said = fmt.Sprintf("This machine has no other password for %s on this site. If a form refused it for its rules, call create_password again with those rules. If the app does not let the account in: %s", a.Name, resetByEmail)
		}
		return reply, nil
	}
	var others []secrets.Entry
	if _, err := q.store.Update(ctx, func(all []secrets.Entry) (secrets.Entry, error) {
		others = slices.DeleteFunc(q.entries(all, a, last.site, last.host), func(e secrets.Entry) bool {
			return e.ID == last.entry || !slices.Contains(e.Hosts, last.host)
		})
		return byID(last.entry)(all)
	}, func(rec *secrets.Record) error {
		// One made after this one was typed is for a change that is still to come.
		later := slices.DeleteFunc(slices.Clone(rec.Pending), func(p secrets.Pending) bool { return p.Value == last.value || !p.CreatedAt.After(last.at) })
		rec.Confirm(last.value)
		rec.Pending = later
		rec.WorkedOn(last.host)
		return nil
	}); err != nil {
		return QAReply{}, fmt.Errorf("whether the password works was not saved: %w", storeProblem(err))
	}
	q.leaveHost(ctx, others, last.host)
	delete(q.rejected, refused)
	q.logf("session %d: the password of the test account %s works on %s", q.session, a.Name, last.host)
	reply.Said = fmt.Sprintf("Saved: the password of %s works on %s. The next sessions on this machine sign in with %s.", a.Name, last.host, name)
	return reply, nil
}
