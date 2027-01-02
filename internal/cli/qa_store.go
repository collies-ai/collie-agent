package cli

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/secrets"
	"github.com/collies-ai/collie-agent/internal/session"
	"github.com/collies-ai/collie-agent/internal/site"
)

// accountName is a test account's name in poimo.
var accountName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// namedAccount is a named account with a saved password, and why it cannot be read now.
type namedAccount struct {
	secrets.Entry
	err error
}

// namedAccounts are the store's state and its entries. Each one is read, and nothing of it but the error is kept.
func (a *App) namedAccounts(p config.Profile) (secrets.Status, []namedAccount) {
	store := secrets.Open(p)
	st := store.Status(a.ctx())
	entries, _ := store.Entries() // Status has its error
	var out []namedAccount
	for _, e := range entries {
		err := st.Err // when nothing can be read, asking for each one adds only time
		if err == nil {
			err = store.Readable(a.ctx(), e.ID)
		}
		out = append(out, namedAccount{e, err})
	}
	return st, out
}

// namedPasskey is a saved passkey, and why it cannot be read now.
type namedPasskey struct {
	secrets.Passkey
	err error
}

// namedPasskeys are the saved passkeys. Each one is read, and nothing of it but the error is kept.
func (a *App) namedPasskeys(p config.Profile, st secrets.Status) ([]namedPasskey, error) {
	store := secrets.Open(p)
	entries, err := store.Passkeys()
	var out []namedPasskey
	for _, e := range entries {
		err := st.Err
		if err == nil {
			err = store.PasskeyReadable(a.ctx(), e.ID)
		}
		out = append(out, namedPasskey{e, err})
	}
	return out, err
}

// counted is a number of things: "1 passkey", "2 passkeys".
func counted(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

// stateCode is a store's error for `status --json`.
func stateCode(err error) string {
	for _, c := range []struct {
		err  error
		code string
	}{{nil, "ok"}, {secrets.ErrLocked, "locked"}, {secrets.ErrDenied, "denied"}, {secrets.ErrUnavailable, "unavailable"}, {secrets.ErrNotChosen, "not_chosen"}, {secrets.ErrNotFound, "missing"}} {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	return "error"
}

// storeState is a store in one line.
func storeState(st secrets.Status) string {
	switch {
	case st.Err == nil:
		return secrets.Spoken(st.Backend) + ", works"
	case st.Backend == "":
		return st.Err.Error()
	}
	return secrets.Spoken(st.Backend) + ", not working: " + st.Err.Error()
}

// sameAccount are the entries of one named account.
func sameAccount(entries []secrets.Entry, project, name string) []secrets.Entry {
	return slices.DeleteFunc(entries, func(e secrets.Entry) bool { return e.Project != project || e.Account != name })
}

// hostsOf names an entry by where its password is for.
func hostsOf(e secrets.Entry) string {
	if len(e.Hosts) == 0 {
		return string(e.Site)
	}
	return strings.Join(e.Hosts, " and ")
}

// qaSetNamed saves the password a person gives for a named account on the site of an address. Another host of the same site
// that has a password already keeps it: staging and production can have different ones.
func (a *App) qaSetNamed(p config.Profile, q config.QAAccount, name string) int {
	store := secrets.Open(p)
	// Before the password is asked for: what is wrong with the store does not depend on it.
	chosen, err := store.Prepare(a.ctx())
	if err != nil {
		return a.fail(err)
	}
	switch {
	case chosen == secrets.File && store.Native() != secrets.File:
		fmt.Fprintf(a.Stdout, "This machine has no %s, so passwords are kept in a private file, %s. Any program that runs as your user can read it.\n", secrets.Spoken(store.Native()), p.SecretsPath())
	case chosen != "":
		fmt.Fprintf(a.Stdout, "Passwords are kept in this machine's %s from now on.\n", secrets.Spoken(chosen))
	}
	entries, err := store.Entries()
	if err != nil {
		return a.fail(err)
	}
	saved := sameAccount(entries, q.Project, name)
	if q.AppURL == "" && len(saved) == 1 && len(saved[0].Hosts) > 0 {
		q.AppURL = "https://" + saved[0].Hosts[0]
		if local := "http://" + saved[0].Hosts[0]; site.Secure(local) {
			q.AppURL = local
		}
	}
	if q.Username == "" && len(saved) > 0 {
		q.Username = saved[0].Email
	}
	if err := a.askQARest(&q); err != nil {
		return a.fail(err)
	}
	if err := q.Validate(); err != nil {
		return a.fail(err)
	}
	s, err := site.Of(q.AppURL)
	if err != nil {
		return a.fail(errors.New("the app's address must have a host, e.g. https://staging.example.com"))
	}
	host, err := site.Host(q.AppURL)
	if err != nil {
		return a.fail(err)
	}
	replaced := false
	_, err = store.Update(a.ctx(), func(all []secrets.Entry) (secrets.Entry, error) {
		for _, e := range sameAccount(all, q.Project, name) {
			if e.Site == s && (len(e.Hosts) == 0 || slices.Contains(e.Hosts, host)) {
				replaced = true
				return e, nil
			}
		}
		return secrets.Entry{Project: q.Project, Account: name, Site: s}, nil
	}, func(r *secrets.Record) error {
		r.Email = q.Username
		r.Confirm(secrets.NewSecret(q.Password))
		r.WorkedOn(host)
		return nil
	})
	if err != nil {
		return a.fail(err)
	}
	did := "Saved"
	if replaced {
		did = "Replaced"
	}
	st := store.Status(a.ctx())
	fmt.Fprintf(a.Stdout, "%s the password of the account %s of %s for %s (site %s) in the %s. It stays on this machine.\n", did, name, q.Project, host, s, secrets.Spoken(st.Backend))
	if !site.Secure(q.AppURL) {
		fmt.Fprintln(a.Stderr, "warning: its address is http on another machine, and QA sessions type a password only in https pages and in those of this machine.")
	}
	return exitOK
}

// qaRemoveNamed forgets the password of a named account.
func (a *App) qaRemoveNamed(p config.Profile, q config.QAAccount, name string) int {
	var host string
	var s site.Site
	if q.AppURL != "" {
		var err error
		if s, err = site.Of(q.AppURL); err == nil {
			host, err = site.Host(q.AppURL)
		}
		if err != nil {
			fmt.Fprintln(a.Stderr, "poimo-agent qa remove: --url must be the app's address, e.g. https://staging.example.com")
			return exitUsage
		}
	}
	gone, err := secrets.Open(p).Remove(a.ctx(), func(all []secrets.Entry) (secrets.Entry, error) {
		saved := sameAccount(all, q.Project, name)
		if host != "" {
			if i := slices.IndexFunc(saved, func(e secrets.Entry) bool { return slices.Contains(e.Hosts, host) }); i >= 0 {
				return saved[i], nil
			}
			// Only one with no host is for the whole site: another host's password is not the one asked for.
			saved = slices.DeleteFunc(saved, func(e secrets.Entry) bool { return e.Site != s || len(e.Hosts) > 0 })
		}
		switch len(saved) {
		case 0:
			return secrets.Entry{}, fmt.Errorf("there is no saved password for the account %s of %s%s (its passkeys are removed with --passkeys)", name, q.Project, map[bool]string{true: " on " + host}[host != ""])
		case 1:
			return saved[0], nil
		}
		var where []string
		for _, e := range saved {
			where = append(where, hostsOf(e))
		}
		return secrets.Entry{}, fmt.Errorf("the account %s of %s has several saved passwords, for %s: say which one with --url. Nothing was changed", name, q.Project, strings.Join(where, ", "))
	})
	if errors.Is(err, secrets.ErrNotChosen) {
		err = fmt.Errorf("there is no saved password for the account %s of %s", name, q.Project)
	}
	if err != nil {
		return a.fail(err)
	}
	fmt.Fprintf(a.Stdout, "Forgot the password of the account %s of %s for %s.\n", name, q.Project, hostsOf(gone))
	return exitOK
}

// qaRemovePasskeys forgets the passkeys of a named account, all of them or the ones made at one address.
func (a *App) qaRemovePasskeys(p config.Profile, q config.QAAccount, name string) int {
	origin := ""
	if q.AppURL != "" {
		if origin = session.OriginOf(q.AppURL); origin == "" {
			fmt.Fprintln(a.Stderr, "poimo-agent qa remove: --url must be the app's address, e.g. https://staging.example.com")
			return exitUsage
		}
	}
	where := map[bool]string{true: " made at " + origin}[origin != ""]
	gone, err := secrets.Open(p).RemovePasskeys(a.ctx(), func(all []secrets.Passkey) []secrets.Passkey {
		return slices.DeleteFunc(all, func(e secrets.Passkey) bool {
			return e.Project != q.Project || e.Account != name || origin != "" && e.Origin != origin
		})
	})
	if err == nil && len(gone) == 0 || errors.Is(err, secrets.ErrNotChosen) {
		err = fmt.Errorf("there is no saved passkey for the account %s of %s%s", name, q.Project, where)
	}
	if err != nil {
		return a.fail(err)
	}
	fmt.Fprintf(a.Stdout, "Forgot %s of the account %s of %s%s. The app still has them: remove them there too if it matters.\n", counted(len(gone), "passkey"), name, q.Project, where)
	return exitOK
}

// qaStore shows where the passwords and passkeys of named accounts are kept, or changes it.
func (a *App) qaStore(p config.Profile, args []string) int {
	store := secrets.Open(p)
	if len(args) > 1 || len(args) == 1 && strings.HasPrefix(args[0], "-") {
		fmt.Fprintf(a.Stderr, "usage: poimo-agent qa store [%s]\n", strings.ReplaceAll(store.Choices(), " or ", "|"))
		return exitUsage
	}
	if len(args) == 1 {
		if err := store.Choose(a.ctx(), args[0]); err != nil {
			return a.fail(err)
		}
	}
	st := store.Status(a.ctx())
	if errors.Is(st.Err, secrets.ErrNotChosen) {
		fmt.Fprintf(a.Stdout, "Nothing is chosen yet to keep the passwords of named accounts in. The first `qa set --account` chooses this machine's own store, or do it with `poimo-agent qa store %s`.\n", strings.ReplaceAll(store.Choices(), " or ", "|"))
		return exitOK
	}
	if st.Err != nil {
		return a.fail(st.Err)
	}
	entries, err := store.Entries()
	if err != nil {
		return a.fail(err)
	}
	passkeys, err := store.Passkeys()
	if err != nil {
		return a.fail(err)
	}
	fmt.Fprintf(a.Stdout, "The passwords of named accounts are kept in this machine's %s, which works. Saved: %d.\n", secrets.Spoken(st.Backend), len(entries))
	if len(passkeys) > 0 {
		fmt.Fprintf(a.Stdout, "Their passkeys are there too. Saved: %d.\n", len(passkeys))
	}
	if st.Backend == secrets.File {
		fmt.Fprintf(a.Stdout, "The file is %s. Any program that runs as your user can read it.\n", p.SecretsPath())
	}
	return exitOK
}

// listNamed prints the named accounts with a saved password, and where they are kept.
func (a *App) listNamed(p config.Profile) {
	st, named := a.namedAccounts(p)
	for _, n := range named {
		read := "can be read"
		switch {
		case n.err == nil:
		case errors.Is(n.err, secrets.ErrNotFound):
			read = "its password is gone from the " + secrets.Spoken(st.Backend)
		case st.Err != nil:
			read = "cannot be read now"
		default:
			read = "cannot be read: " + n.err.Error()
		}
		fmt.Fprintf(a.Stdout, "%s, account %s: %s as %s, %s\n", n.Project, n.Account, hostsOf(n.Entry), n.Email, read)
	}
	passkeys, err := a.namedPasskeys(p, st)
	for _, k := range passkeys {
		read := "can be read"
		switch {
		case k.err == nil:
		case errors.Is(k.err, secrets.ErrNotFound):
			read = "its key is gone from the " + secrets.Spoken(st.Backend)
		case st.Err != nil:
			read = "cannot be read now"
		default:
			read = "cannot be read: " + k.err.Error()
		}
		used := "never used"
		if !k.LastUsedAt.IsZero() {
			used = "last used " + k.LastUsedAt.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(a.Stdout, "%s, account %s: passkey made at %s on %s, %s, %s\n", k.Project, k.Account, k.MadeAt(), k.CreatedAt.Local().Format("2006-01-02 15:04"), used, read)
	}
	if err != nil {
		fmt.Fprintf(a.Stdout, "Passkeys of named accounts: unreadable: %v\n", err)
	}
	if !errors.Is(st.Err, secrets.ErrNotChosen) {
		fmt.Fprintf(a.Stdout, "Passwords of named accounts: %s\n", storeState(st))
	}
}
