package session

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/secrets"
	"github.com/collies-ai/collie-agent/internal/site"
)

// The service's side of use_passkey: which passkey a page gets, and what is saved of it. Each request but qaPasskeyUsed
// asks poimo first which accounts the session holds, as one for a password does.

// What a QARequest asks for about passkeys.
const (
	qaPasskeyReady  = "passkey_ready"  // whether one may be made, or cancelled, for Account on Origin
	qaPasskeyLoad   = "passkey_load"   // the one to sign in with as Account on Origin
	qaPasskeySave   = "passkey_save"   // Passkey, which a page made
	qaPasskeyUsed   = "passkey_used"   // the browser signed with Passkey
	qaPasskeyResult = "passkey_result" // whether the app took the one used last
)

// counterMargin is how far a passkey's saved counter goes ahead before a page can use it. A page that asks in a loop was
// measured to get up to 3 answers before the key is gone.
const counterMargin = 1000

// QAPasskey is a passkey on its way between the service and the browser. An empty Key is one that is only named.
type QAPasskey struct {
	Credential string `json:"credential"` // its id, in base64
	RPID       string `json:"rp_id,omitempty"`
	User       string `json:"user,omitempty"` // the user handle, in base64
	Key        string `json:"key,omitempty"`
	Counter    uint32 `json:"counter"`
	// Origin is where it was made, empty when the browser did not tell which of several addresses it was.
	Origin string `json:"origin,omitempty"`
}

// Format keeps the key out of anything printed.
func (p QAPasskey) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "passkey "+p.Credential) }

// qaPasskeys is what the service remembers of a session's passkeys.
type qaPasskeys struct {
	own     []secrets.PasskeyRecord // the ones of no account: they are saved nowhere
	refused map[refusedPasskey]bool
	given   map[string]givenPasskey // by credential id: the ones its browser has or had
	last    *givenPasskey           // the one used last, until the agent says what the app did with it
}

type refusedPasskey struct {
	account int64 // 0 for none
	page    string
	id      string
}

// givenPasskey is a passkey and where it was given: the origins of the page and of its frames, the page's first.
type givenPasskey struct {
	secrets.Passkey
	origins []string
	made    bool // in this session
}

// of is whose a passkey is, in a sentence.
func (g givenPasskey) of() string { return passkeyOf(g.Account) }

func passkeyOf(account string) string {
	if account == "" {
		return "the passkey of this session"
	}
	return "the passkey of " + account
}

// passkeyAccount is the account the agent names, or one with no id for none.
func passkeyAccount(accounts []machine.TestAccount, named string) (machine.TestAccount, error) {
	if named == "" {
		return machine.TestAccount{}, nil
	}
	a, _, err := account(accounts, named, qaPasskeyTool)
	if err == nil && a.ID == 0 { // it would pass for no account
		err = errors.New("poimo did not say which account that is.")
	}
	return a, err
}

// passkeyPage says why a page cannot have passkeys.
func passkeyPage(origins []string) error {
	if len(origins) == 0 || origins[0] == "" {
		return errors.New("the tab has no web page open. Open the app's page first.")
	}
	u, err := url.Parse(origins[0])
	if err != nil || !site.Secure(origins[0]) {
		return errors.New("browsers have passkeys only in https pages, and in http ones of this machine (localhost).")
	}
	if net.ParseIP(u.Hostname()) != nil {
		return errors.New("browsers have no passkeys in a page whose address is an IP number. If the app also answers at localhost, open it there.")
	}
	return nil
}

// rpIDFits says whether a page of origin can use a passkey of rpID. The browser checks it again.
func rpIDFits(rpID, origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && rpID != "" && (u.Hostname() == rpID || strings.HasSuffix(u.Hostname(), "."+rpID))
}

// passkeysFor are the passkeys a page can use as an account, in the order they are tried: first the ones made at its exact
// origin, then at a frame's, then any other whose rpId is valid there. Of each, the newest first.
func (q *qaService) passkeysFor(accountID int64, origins []string) ([]secrets.Passkey, error) {
	var all []secrets.Passkey
	if accountID == 0 {
		for _, r := range q.passkeys.own {
			all = append(all, r.Passkey)
		}
	} else {
		saved, err := q.store.Passkeys()
		if err != nil {
			return nil, storeProblem(err)
		}
		all = slices.DeleteFunc(saved, func(e secrets.Passkey) bool { return e.Project != q.project || e.AccountID != accountID })
	}
	all = slices.DeleteFunc(all, func(e secrets.Passkey) bool {
		return !slices.ContainsFunc(origins, func(o string) bool { return rpIDFits(e.RPID, o) })
	})
	rank := func(e secrets.Passkey) int {
		switch at := slices.Index(origins, e.Origin); {
		case at < 0 || e.Origin == "":
			return 2
		case at == 0:
			return 0
		}
		return 1
	}
	slices.SortStableFunc(all, func(x, y secrets.Passkey) int {
		if d := rank(x) - rank(y); d != 0 {
			return d
		}
		return y.CreatedAt.Compare(x.CreatedAt)
	})
	return all, nil
}

// nextPasskey is the first of passkeysFor the app has not refused in this session. any says whether there was one at all.
func (q *qaService) nextPasskey(accountID int64, origins []string) (next *secrets.Passkey, any bool, err error) {
	all, err := q.passkeysFor(accountID, origins)
	for _, e := range all {
		if !q.passkeys.refused[refusedPasskey{accountID, origins[0], e.ID}] {
			return &e, true, err
		}
	}
	return nil, len(all) > 0, err
}

// changePasskey raises the counter of one, and more, wherever it is kept.
func (q *qaService) changePasskey(ctx context.Context, e secrets.Passkey, change func(*secrets.PasskeyRecord)) (secrets.PasskeyRecord, error) {
	if e.AccountID != 0 {
		return q.store.UpdatePasskey(ctx, e.ID, change)
	}
	for i := range q.passkeys.own {
		if r := &q.passkeys.own[i]; r.ID == e.ID {
			was := r.Counter
			change(r)
			r.Counter = max(r.Counter, was)
			return *r, nil
		}
	}
	return secrets.PasskeyRecord{}, secrets.ErrNotFound
}

const noPasskeyLeft = "Get in another way (a password, an email), and make a new passkey in the app with action create. That is not an error of the app. If there is no other way in, call pass_task and say so."

func (q *qaService) passkeyReady(ctx context.Context, r QARequest, accounts []machine.TestAccount) (QAReply, error) {
	a, err := passkeyAccount(accounts, r.Account)
	if err != nil {
		return QAReply{}, err
	}
	if err := passkeyPage(r.Origins); err != nil {
		return QAReply{}, err
	}
	if a.ID != 0 {
		// Before the app has it: one that cannot be saved is lost for good.
		chosen, err := q.store.Prepare(ctx)
		if err != nil {
			return QAReply{}, storeProblem(err)
		}
		if chosen != "" {
			q.logf("passwords and passkeys of named test accounts are kept in this machine's %s from now on", secrets.Spoken(chosen))
		}
		if _, err := q.store.Passkeys(); err != nil {
			return QAReply{}, storeProblem(err)
		}
	}
	return QAReply{}, nil
}

func (q *qaService) passkeyLoad(ctx context.Context, r QARequest, accounts []machine.TestAccount) (QAReply, error) {
	a, err := passkeyAccount(accounts, r.Account)
	if err != nil {
		return QAReply{}, err
	}
	if err := passkeyPage(r.Origins); err != nil {
		return QAReply{}, err
	}
	whose := "the account " + a.Name
	if a.ID == 0 {
		whose = "this session, which has to make one first when it names no account,"
	}
	for {
		next, any, err := q.nextPasskey(a.ID, r.Origins)
		switch {
		case err != nil:
			return QAReply{}, err
		case next == nil && any:
			return QAReply{}, fmt.Errorf("no saved passkey is left for %s on this page: each one this machine has was refused, or its key is gone. %s", whose, noPasskeyLeft)
		case next == nil:
			return QAReply{}, fmt.Errorf("this machine has no saved passkey for %s on this page. %s", whose, noPasskeyLeft)
		}
		// Before the key leaves: a session that dies after using it leaves no counter behind that the app has seen.
		var from uint32
		rec, err := q.changePasskey(ctx, *next, func(rec *secrets.PasskeyRecord) {
			from = rec.Counter
			rec.Counter += counterMargin
		})
		if errors.Is(err, secrets.ErrNotFound) { // somebody deleted it meanwhile, or in the system's own app
			q.passkeys.refused[refusedPasskey{a.ID, r.Origins[0], next.ID}] = true
			continue
		}
		if err != nil {
			return QAReply{}, storeProblem(err)
		}
		q.teachKey(rec.Key.Reveal())
		q.passkeys.given[rec.CredentialID] = givenPasskey{Passkey: rec.Passkey, origins: r.Origins, made: q.passkeys.given[rec.CredentialID].made}
		return QAReply{Passkey: &QAPasskey{Credential: rec.CredentialID, RPID: rec.RPID, User: rec.UserHandle, Key: rec.Key.Reveal(), Counter: from, Origin: rec.Origin}}, nil
	}
}

// passkeySave keeps one a page made. Its key was taught before poimo was asked.
func (q *qaService) passkeySave(ctx context.Context, r QARequest, accounts []machine.TestAccount) (QAReply, error) {
	a, err := passkeyAccount(accounts, r.Account)
	if err != nil {
		return QAReply{}, err
	}
	p := r.Passkey
	if p == nil || p.Key == "" || p.Credential == "" || p.RPID == "" {
		return QAReply{}, errors.New("the browser did not say all of the new passkey.")
	}
	rec := secrets.PasskeyRecord{
		Passkey: secrets.Passkey{Project: q.project, AccountID: a.ID, Account: a.Name, Email: a.Address, RPID: p.RPID, Origin: p.Origin,
			CredentialID: p.Credential, UserHandle: p.User, CreatedAt: time.Now().UTC()},
		Key: secrets.NewSecret(p.Key),
		// The page may have signed in with it before the browser let go of it.
		Counter: p.Counter + counterMargin,
	}
	app := "The app at " + p.Origin
	if p.Origin == "" {
		app = "An app in this page (the browser did not say which of its addresses)"
	}
	said := app + " made a passkey, and it is kept for this session only."
	if a.ID == 0 {
		rec.ID = rand.Text()
		q.passkeys.own = append(q.passkeys.own, rec)
	} else {
		if rec.Passkey, err = q.store.AddPasskey(ctx, rec); err != nil {
			return QAReply{}, storeProblem(err)
		}
		q.logf("session %d: saved a passkey of the test account %s, made at %s", q.session, a.Name, rec.MadeAt())
		said = fmt.Sprintf("%s made a passkey for %s, and it is saved on this machine.", app, a.Name)
	}
	q.passkeys.given[p.Credential] = givenPasskey{Passkey: rec.Passkey, origins: r.Origins, made: true}
	return QAReply{Said: said + " To sign in with it, use action sign_in."}, nil
}

// passkeyUsed notes that a page used one. The app has seen it, so this is remembered also when the session no longer holds
// its task; only then nothing is saved.
func (q *qaService) passkeyUsed(ctx context.Context, r QARequest) (QAReply, error) {
	if r.Passkey == nil {
		return QAReply{}, errors.New("no passkey was named.")
	}
	g, ok := q.passkeys.given[r.Passkey.Credential]
	if !ok {
		return QAReply{}, errors.New("that passkey is not one of this session.")
	}
	q.passkeys.last = &g
	if accounts, err := q.heldAccounts(ctx); err != nil || g.AccountID != 0 && !holds(accounts, g.AccountID) {
		q.logf("session %d: the use of a passkey was not saved: the session does not hold its account now", q.session)
	} else if _, err := q.changePasskey(ctx, g.Passkey, func(rec *secrets.PasskeyRecord) {
		rec.Counter = max(rec.Counter, r.Passkey.Counter)
		rec.LastUsedAt = time.Now().UTC()
	}); err != nil {
		// Its counter was already saved with room to spare.
		q.logf("session %d: the use of a passkey was not saved: %v", q.session, err)
	}
	return QAReply{Said: fmt.Sprintf("The page used %s, made at %s. Look at what the app did and call %s with action worked if it let the account in, or refused if it did not take the passkey.", g.of(), g.MadeAt(), qaPasskeyTool)}, nil
}

func holds(accounts []machine.TestAccount, id int64) bool {
	return slices.ContainsFunc(accounts, func(a machine.TestAccount) bool { return a.ID == id })
}

func (q *qaService) passkeyResult(ctx context.Context, r QARequest, accounts []machine.TestAccount) (QAReply, error) {
	a, err := passkeyAccount(accounts, r.Account)
	if err != nil {
		return QAReply{}, err
	}
	last := q.passkeys.last
	switch {
	case last == nil:
		return QAReply{}, errors.New("no page has signed in with a passkey since you last said what came of one. Each worked or refused is about one sign-in.")
	case last.AccountID != 0 && !holds(accounts, last.AccountID):
		return QAReply{}, fmt.Errorf("the task no longer names the account %s.", last.Account)
	case r.Account != "" && a.ID != last.AccountID:
		return QAReply{}, fmt.Errorf("the last passkey a page used is %s, not one of %s.", last.of(), a.Name)
	}
	page := last.origins[0]
	refused := refusedPasskey{last.AccountID, page, last.ID}
	if !r.Accepted {
		q.passkeys.refused[refused] = true
		q.passkeys.last = nil
		next, _, err := q.nextPasskey(last.AccountID, last.origins)
		if err != nil {
			return QAReply{}, err
		}
		said := fmt.Sprintf("Noted: %s made at %s is not used on this page again in this session. It stays saved.", last.of(), last.MadeAt())
		if next != nil {
			said += " There is another one: use action sign_in again."
		} else {
			said += " No saved passkey is left for it on this page. " + noPasskeyLeft
		}
		if last.made {
			said += " This one was made in this same session, so if the app should have known it, that is worth reporting."
		}
		return QAReply{Said: said}, nil
	}
	said := fmt.Sprintf("Noted: %s made at %s works.", last.of(), last.MadeAt())
	if last.Origin == "" || !slices.Contains(last.origins, last.Origin) {
		q.passkeys.last = nil
		return QAReply{Said: said}, nil // it says nothing of the older ones of the app it was made in
	}
	older := func(e secrets.Passkey) bool {
		return e.AccountID == last.AccountID && e.Project == last.Project && e.Origin == last.Origin && e.ID != last.ID && e.CreatedAt.Before(last.CreatedAt)
	}
	dropped := 0
	if last.AccountID == 0 {
		before := len(q.passkeys.own)
		q.passkeys.own = slices.DeleteFunc(q.passkeys.own, func(r secrets.PasskeyRecord) bool { return older(r.Passkey) })
		dropped = before - len(q.passkeys.own)
	} else {
		gone, err := q.store.RemovePasskeys(ctx, func(all []secrets.Passkey) []secrets.Passkey {
			return slices.DeleteFunc(all, func(e secrets.Passkey) bool { return !older(e) })
		})
		if err != nil {
			return QAReply{}, fmt.Errorf("the older passkeys of %s were not all dropped: %w", last.Account, storeProblem(err))
		}
		dropped = len(gone)
	}
	q.passkeys.last = nil // not before: when they could not be dropped, the agent can say it again
	if dropped > 0 {
		said += fmt.Sprintf(" The older ones made there were dropped: %d.", dropped)
	}
	return QAReply{Said: said}, nil
}
