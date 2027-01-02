package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/collies-ai/collie-agent/internal/agent"
	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/secrets"
	"github.com/collies-ai/collie-agent/internal/session"
	"github.com/collies-ai/collie-agent/internal/site"
)

// qaBrowser is the profile's QA browser.
func (a *App) qaBrowser(p config.Profile) discovery.Browser {
	return discovery.Browser{Dir: p.BrowserDir(), Name: "poimo-agent-browser" + p.Suffix(), Home: a.Home}
}

func (a *App) checkBrowser(ctx context.Context, p config.Profile, limit time.Duration) discovery.BrowserCheck {
	if a.CheckBrowser != nil {
		return a.CheckBrowser(ctx)
	}
	if p.OwnChrome() {
		return discovery.CheckChrome(ctx, limit)
	}
	return a.qaBrowser(p).Check(ctx, limit)
}

// checkInstalled checks the browser `install` puts here, whichever one sessions use.
func (a *App) checkInstalled(ctx context.Context, p config.Profile) discovery.BrowserCheck {
	if a.CheckBrowser != nil {
		return a.CheckBrowser(ctx)
	}
	return a.qaBrowser(p).Check(ctx, discovery.BrowserProbeLimit)
}

// browserCommand is how to call `poimo-agent browser` for this profile, in hints.
func browserCommand(p config.Profile) string {
	if p.IsDefault() {
		return "poimo-agent browser"
	}
	return "poimo-agent browser --profile " + p.Name
}

// browser installs and checks the browser QA sessions use.
func (a *App) browser(p config.Profile, args []string) int {
	if len(args) == 2 && args[0] == "chrome" {
		return a.browserChrome(p, args[1])
	}
	if len(args) != 1 || args[0] == "chrome" {
		fmt.Fprintln(a.Stderr, "usage: poimo-agent browser install|check|apparmor | browser chrome on|off|status")
		return exitUsage
	}
	b := a.qaBrowser(p)
	switch args[0] {
	case "install":
		// One that starts but is kept from working by the system does not get better by downloading it again.
		c := a.checkInstalled(a.ctx(), p)
		switch c.Reason {
		case "", discovery.BrowserSandboxBlocked, discovery.BrowserLibsMissing:
			fmt.Fprintf(a.Stdout, "Playwright MCP %s and its browser are already installed in %s.\n", discovery.PlaywrightMCPVersion, b.Root())
			return a.printBrowser(p, c)
		}
		install := a.InstallBrowser
		if install == nil {
			install = b.Install
		}
		fmt.Fprintf(a.Stdout, "Installing Playwright MCP %s and its browser (about 300 MB) in %s...\n", discovery.PlaywrightMCPVersion, b.Root())
		if err := install(a.ctx(), a.Stdout); err != nil {
			return a.fail(err)
		}
		return a.printBrowser(p, a.checkInstalled(a.ctx(), p))
	case "check":
		return a.printBrowser(p, a.checkBrowser(a.ctx(), p, discovery.BrowserProbeLimit))
	case "apparmor":
		profile, err := b.AppArmorProfile()
		if err != nil {
			return a.fail(err)
		}
		fmt.Fprint(a.Stdout, profile)
		return exitOK
	default:
		fmt.Fprintf(a.Stderr, "poimo-agent: unknown browser command %q (install, check, apparmor or chrome)\n", args[0])
		return exitUsage
	}
}

// printBrowser tells what a check found: exit 0 when the browser works, 1 with the reason and what to do otherwise.
func (a *App) printBrowser(p config.Profile, c discovery.BrowserCheck) int {
	if c.OK() && c.Engine == discovery.BrowserChrome {
		fmt.Fprintln(a.Stdout, "QA sessions use your own Chrome, and it is connected (no page was opened).")
		return exitOK
	}
	if c.OK() {
		fmt.Fprintf(a.Stdout, "The QA browser works: it opened a page and took a screenshot (Chrome Headless Shell %s, with %s).\n", c.Version, c.Node)
		return exitOK
	}
	fmt.Fprintf(a.Stderr, "poimo-agent: the QA browser does not work: %s: %s\n", c.Reason, browserProblem(c.Reason, c.Message))
	if hint := a.qaBrowser(p).BrowserHint(c, browserCommand(p)); hint != "" {
		fmt.Fprintf(a.Stderr, "  fix: %s\n", hint)
	}
	return exitError
}

// chromeWarning is what the person agrees to with `browser chrome on`. The README says the same.
const chromeWarning = `QA sessions will use your own Chrome on this machine instead of a separate browser:

  - They act with your real accounts: whatever that Chrome is signed in to, a session can open and use.
  - A window may appear or take the focus while you work.
  - The content of the pages they open passes through Anthropic's bridge, which connects Claude Code to Chrome.
  - Chrome must be open, with the Claude extension signed in to the same claude.ai account as Claude Code.
  - A session that is stopped midway can leave its tabs open.
`

// browserChrome lets QA sessions use the person's own Chrome, or not, on this machine only. Only somebody who answers
// at a terminal turns it on: there is no flag that skips the question.
func (a *App) browserChrome(p config.Profile, arg string) int {
	switch arg {
	case "on":
		if p.OwnChrome() {
			fmt.Fprintln(a.Stdout, "QA sessions already use your own Chrome.")
			return exitOK
		}
		if a.IsTerminal == nil || !a.IsTerminal() {
			return a.fail(errors.New("browser chrome on asks for your confirmation: run it yourself in a terminal"))
		}
		fmt.Fprint(a.Stdout, chromeWarning+"\n")
		answer, err := a.readLine(bufio.NewReader(a.Stdin), "Type yes to let QA sessions use your Chrome: ")
		if err != nil || !strings.EqualFold(strings.TrimSpace(answer), "yes") {
			return a.fail(errors.New("not confirmed: nothing was changed"))
		}
		if err := p.SetOwnChrome(time.Now()); err != nil {
			return a.fail(err)
		}
		fmt.Fprintf(a.Stdout, "On, for the QA sessions that start from now on. Turn it off with `%s chrome off`.\n", browserCommand(p))
		a.printBrowser(p, a.checkBrowser(a.ctx(), p, discovery.BrowserProbeLimit)) // it is on, whatever this finds
		return exitOK
	case "off":
		if err := p.SetOwnChrome(time.Time{}); err != nil {
			return a.fail(err)
		}
		fmt.Fprintln(a.Stdout, "Off: the QA sessions that start from now on use the browser poimo-agent installs, never your Chrome. One that is running goes on as it started.")
		return exitOK
	case "status":
		since, err := p.OwnChromeSince()
		if err != nil {
			return a.fail(fmt.Errorf("%w (QA sessions do not use your Chrome while this file cannot be read)", err))
		}
		if since.IsZero() {
			fmt.Fprintln(a.Stdout, "Off: QA sessions never use your Chrome.")
			return exitOK
		}
		fmt.Fprintf(a.Stdout, "On since %s: QA sessions use your own Chrome.\n", since.Local().Format(time.RFC3339))
		return exitOK
	}
	fmt.Fprintf(a.Stderr, "poimo-agent: unknown browser chrome command %q (on, off or status)\n", arg)
	return exitUsage
}

func browserProblem(reason, message string) string {
	if message == "" {
		return discovery.BrowserReasonText(reason)
	}
	return discovery.BrowserReasonText(reason) + " (" + message + ")"
}

// browserState is the last check of the QA browser: the running agent's (seen), nil while it makes its first one, or one
// made now from this terminal when no agent runs.
func (a *App) browserState(p config.Profile, running bool, st *config.State) (last *config.BrowserState, seen bool) {
	if running && st != nil {
		return st.Browser, true
	}
	c := a.checkBrowser(a.ctx(), p, discovery.BrowserProbeLimit)
	return agent.BrowserStateOf(c, time.Now()), false
}

func (a *App) statusBrowser(w io.Writer, p config.Profile, running bool, st *config.State) {
	last, seen := a.browserState(p, running, st)
	from := "checked from this terminal; the service runs with its own PATH"
	if seen && last != nil {
		from = fmt.Sprintf("checked by the running agent %s ago", time.Since(last.CheckedAt).Round(time.Second))
	}
	engine := agent.BrowserEngine(p.OwnChrome())
	if engine == discovery.BrowserChrome {
		fmt.Fprintf(w, "QA sessions: use your own Chrome, with your accounts (%s chrome off)\n", browserCommand(p))
	}
	switch agent.BrowserStatusOf(last, engine, time.Now()).Status {
	case machine.BrowserOK:
		if engine == discovery.BrowserChrome {
			fmt.Fprintf(w, "QA browser:  your Chrome is connected (%s)\n", from)
			return
		}
		fmt.Fprintf(w, "QA browser:  works, %s (%s)\n", last.Version, from)
	case machine.BrowserChecking:
		fmt.Fprintln(w, "QA browser:  being checked")
	default:
		if last.Reason == discovery.BrowserNotInstalled {
			fmt.Fprintf(w, "QA browser:  not installed; only verifying changes in a browser needs it (%s install)\n", browserCommand(p))
			return
		}
		fmt.Fprintf(w, "QA browser:  not working: %s (%s)\n", browserProblem(last.Reason, last.Message), from)
		if hint := a.qaBrowser(p).BrowserHint(discovery.BrowserCheck{Reason: last.Reason, Node: last.Node}, browserCommand(p)); hint != "" {
			fmt.Fprintf(w, "             fix: %s\n", hint)
		}
	}
}

// statusQA tells which projects and codebases have a test account and where the named ones' passwords are, not the accounts.
func (a *App) statusQA(w io.Writer, p config.Profile) {
	accounts, err := p.LoadQAAccounts()
	if err != nil {
		fmt.Fprintf(w, "QA accounts: unreadable: %v\n", err)
		return
	}
	var names []string
	for _, acc := range accounts {
		names = append(names, acc.String())
	}
	st, named := a.namedAccounts(p)
	for _, n := range named {
		text := n.Project + " account " + n.Account + " on " + string(n.Site)
		if n.err != nil {
			text += " (cannot be read)"
		}
		names = append(names, text)
	}
	if len(names) > 0 {
		fmt.Fprintf(w, "QA accounts: %s\n", strings.Join(names, ", "))
	}
	passkeys, err := a.namedPasskeys(p, st)
	var keys []string
	for _, k := range passkeys {
		text := k.Project + " account " + k.Account + " at " + k.MadeAt()
		if k.err != nil {
			text += " (cannot be read)"
		}
		keys = append(keys, text)
	}
	if err != nil {
		keys = append(keys, "unreadable: "+err.Error())
	}
	if len(keys) > 0 {
		fmt.Fprintf(w, "QA passkeys: %s\n", strings.Join(keys, ", "))
	}
	if !errors.Is(st.Err, secrets.ErrNotChosen) {
		fmt.Fprintf(w, "QA store:    %s\n", storeState(st))
	}
}

// qa manages the test accounts QA sessions sign in with: this machine's own (qa.json) and, with --account, the passwords of
// the project's named ones (secrets.Store). They never leave this machine.
func (a *App) qa(p config.Profile, args []string) int {
	if len(args) == 0 {
		args = []string{"list"}
	}
	fs := a.newFlagSet("qa " + args[0])
	project := fs.String("project", "", "the project's slug in poimo, as in its address: poimo.ai/p/<slug>")
	codebase := fs.String("codebase", "", "only for this codebase (default: the whole project); it wins over the project's account")
	var appURL, user, named, siteName *string
	var removeSite, passkeys *bool
	switch args[0] {
	case "set":
		appURL = fs.String("url", "", "the address of the app to test")
		user = fs.String("user", "", "the test account's user (its email, with --account)")
		named = fs.String("account", "", "a test account of the project, by its name in poimo: its password goes to this machine's secret store")
	case "remove":
		appURL = fs.String("url", "", "with --account, the address whose password to forget, when it has several")
		named = fs.String("account", "", "a test account of the project, by its name in poimo")
		passkeys = fs.Bool("passkeys", false, "with --account, forget its passkeys and not its password: all of them, or with --url the ones made at that address")
	case "store":
		return a.qaStore(p, args[1:])
	case "allow-site":
		siteName = fs.String("site", "", "the other site the account may be typed on, e.g. example.net or its address")
		removeSite = fs.Bool("remove", false, "do not allow it any longer")
	case "list":
		if len(args) > 1 {
			fmt.Fprintln(a.Stderr, "usage: poimo-agent qa list")
			return exitUsage
		}
		return a.qaList(p)
	default:
		fmt.Fprintf(a.Stderr, "poimo-agent: unknown qa command %q (set, list, remove, allow-site or store)\n", args[0])
		return exitUsage
	}
	if err := fs.Parse(args[1:]); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 {
		// Not quoted: it can be a password given the wrong way.
		fmt.Fprintf(a.Stderr, "poimo-agent qa %s takes only flags; the password is asked for, or read from stdin\n", args[0])
		return exitUsage
	}
	if *project == "" {
		fmt.Fprintf(a.Stderr, "poimo-agent qa %s needs --project, the project's slug in poimo\n", args[0])
		return exitUsage
	}
	// An empty value is most likely a shell variable that is not set. Without --account the command would change this
	// machine's own account, and without --url another address's password.
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if given["account"] && *named == "" {
		fmt.Fprintf(a.Stderr, "poimo-agent qa %s: --account is empty. Nothing was changed\n", args[0])
		return exitUsage
	}
	if given["account"] && given["url"] && *appURL == "" {
		fmt.Fprintf(a.Stderr, "poimo-agent qa %s: --url is empty. Nothing was changed\n", args[0])
		return exitUsage
	}
	account := config.QAAccount{Project: *project, Codebase: *codebase}
	if given["account"] {
		if *codebase != "" {
			fmt.Fprintf(a.Stderr, "poimo-agent qa %s: a named account is of the whole project: leave --codebase out\n", args[0])
			return exitUsage
		}
		if !accountName.MatchString(*named) {
			fmt.Fprintf(a.Stderr, "poimo-agent qa %s needs --account, the account's name in poimo, such as owner\n", args[0])
			return exitUsage
		}
		account.AppURL = *appURL
		if args[0] == "remove" && *passkeys {
			return a.qaRemovePasskeys(p, account, *named)
		}
		if args[0] == "remove" {
			return a.qaRemoveNamed(p, account, *named)
		}
		account.Username = *user
		return a.qaSetNamed(p, account, *named)
	}
	if args[0] == "remove" && *appURL != "" {
		fmt.Fprintln(a.Stderr, "poimo-agent qa remove takes --url only with --account")
		return exitUsage
	}
	if args[0] == "remove" && *passkeys {
		fmt.Fprintln(a.Stderr, "poimo-agent qa remove takes --passkeys only with --account")
		return exitUsage
	}
	if args[0] == "allow-site" {
		return a.qaAllowSite(p, account, *siteName, !*removeSite)
	}
	if args[0] == "remove" {
		found, err := p.RemoveQAAccount(*project, *codebase)
		if err != nil {
			return a.fail(err)
		}
		if !found {
			return a.fail(fmt.Errorf("there is no test account for %s", account))
		}
		fmt.Fprintf(a.Stdout, "Forgot the test account of %s.\n", account)
		return exitOK
	}
	account.AppURL, account.Username = *appURL, *user
	if err := a.askQAAccount(p, &account); err != nil {
		return a.fail(err)
	}
	if err := p.SetQAAccount(account); err != nil {
		return a.fail(err)
	}
	fmt.Fprintf(a.Stdout, "Saved the test account of %s in %s. It stays on this machine.\n", account, p.QAPath())
	if own, err := site.Of(account.AppURL); err == nil {
		fmt.Fprintf(a.Stdout, "QA sessions type it only on %s. Allow another site it signs in on with `%s SITE`.\n", own, session.QAAllowSiteCommand(p, account))
	}
	if !site.Secure(account.AppURL) {
		fmt.Fprintln(a.Stderr, "warning: its address is http on another machine, and QA sessions type an account only in https pages and in those of this machine.")
	}
	a.warnUnusedQAAccount(p, account)
	return exitOK
}

// qaAllowSite lets an account be typed on another site besides the one of its address, or no longer.
func (a *App) qaAllowSite(p config.Profile, account config.QAAccount, name string, allow bool) int {
	s, err := site.Of(name)
	if err != nil {
		fmt.Fprintln(a.Stderr, "poimo-agent qa allow-site needs --site, a site such as example.net or an address of it")
		return exitUsage
	}
	accounts, err := p.LoadQAAccounts()
	if err != nil {
		return a.fail(err)
	}
	i := slices.IndexFunc(accounts, func(q config.QAAccount) bool { return q.Project == account.Project && q.Codebase == account.Codebase })
	if i < 0 {
		return a.fail(fmt.Errorf("there is no test account for %s", account))
	}
	if own, err := site.Of(accounts[i].AppURL); err == nil && own == s {
		if !allow {
			return a.fail(fmt.Errorf("%s is the site of the account's own address: change that with qa set", s))
		}
		fmt.Fprintf(a.Stdout, "Nothing to do: %s is the site of the account's own address.\n", s)
		return exitOK
	}
	if err := p.AllowQASite(account, s, allow); err != nil {
		return a.fail(err)
	}
	if !allow {
		fmt.Fprintf(a.Stdout, "QA sessions no longer type the test account of %s on %s.\n", account, s)
		return exitOK
	}
	fmt.Fprintf(a.Stdout, "QA sessions may now type the test account of %s on %s too, running ones included. Take it back with --remove.\n", account, s)
	return exitOK
}

// warnUnusedQAAccount says when no QA use this machine knows would sign in with the account just stored, as when it has
// the project's name instead of its slug. It is only a warning: the use may be added later.
func (a *App) warnUnusedQAAccount(p config.Profile, account config.QAAccount) {
	uses := knownQAUses(p)
	if len(uses) == 0 {
		fmt.Fprintf(a.Stderr, "note: %s could not be compared with a QA use, because this machine knows none yet. --project must be the project's slug in poimo, as in poimo.ai/p/<slug>.\n", quoteQA(account))
		return
	}
	var names []string
	for _, use := range uses {
		if account.Serves(use.Project, use.Codebase) {
			return
		}
		if name := (config.QAAccount{Project: use.Project, Codebase: use.Codebase}).String(); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	fmt.Fprintf(a.Stderr, `warning: %s matches no QA use this machine knows, so no check will sign in with this account.
  QA uses it knows, by project slug: %s
  If you meant one of those, run qa set again with its slug in --project (and its codebase in --codebase, if any) and
  forget this account with qa remove. If you are about to add the use in poimo, there is nothing to do.
`, quoteQA(account), strings.Join(names, ", "))
}

// quoteQA is the project and codebase as they were given.
func quoteQA(q config.QAAccount) string {
	if q.Codebase == "" {
		return fmt.Sprintf("--project %q", q.Project)
	}
	return fmt.Sprintf("--project %q --codebase %q", q.Project, q.Codebase)
}

// knownQAUses are the QA uses the agent last got from poimo for this pairing, whether it runs now or not.
func knownQAUses(p config.Profile) []config.BindingState {
	creds, err := p.LoadCredentials()
	if err != nil {
		return nil
	}
	st, err := p.LoadState()
	if err != nil || st.MachineID != creds.MachineID {
		return nil
	}
	var uses []config.BindingState
	for _, b := range st.Bindings {
		if b.Purpose == bindings.QAPurpose {
			uses = append(uses, b)
		}
	}
	return uses
}

func (a *App) qaList(p config.Profile) int {
	accounts, err := p.LoadQAAccounts()
	if err != nil {
		return a.fail(err)
	}
	entries, err := secrets.Open(p).Entries()
	passkeys, errKeys := secrets.Open(p).Passkeys()
	if len(accounts)+len(entries)+len(passkeys) == 0 && err == nil && errKeys == nil {
		fmt.Fprintln(a.Stdout, "No test accounts. Add one with `poimo-agent qa set --project <slug>`.")
	}
	for _, acc := range accounts {
		others, err := p.QASites(acc)
		if err != nil {
			return a.fail(err)
		}
		also := ""
		for _, s := range others {
			also += ", also on " + string(s)
		}
		fmt.Fprintf(a.Stdout, "%s: %s as %s%s\n", acc, acc.AppURL, acc.Username, also)
	}
	a.listNamed(p)
	return exitOK
}

// askQAAccount fills in what the flags left out: the address and the user from the account stored before or, on a
// terminal, by asking.
func (a *App) askQAAccount(p config.Profile, q *config.QAAccount) error {
	accounts, err := p.LoadQAAccounts()
	if err != nil {
		return err
	}
	for _, old := range accounts {
		if old.Project == q.Project && old.Codebase == q.Codebase {
			if q.AppURL == "" {
				q.AppURL = old.AppURL
			}
			if q.Username == "" {
				q.Username = old.Username
			}
		}
	}
	return a.askQARest(q)
}

// askQARest asks for what an account still lacks; the password always from a prompt that does not show it or, without a
// terminal, from stdin.
func (a *App) askQARest(q *config.QAAccount) error {
	if a.IsTerminal == nil || !a.IsTerminal() {
		if q.AppURL == "" || q.Username == "" {
			return errors.New("without a terminal, qa set needs --url and --user, and the password on stdin")
		}
		const most = 64 << 10
		b, err := io.ReadAll(io.LimitReader(a.Stdin, most+1))
		if err != nil {
			return errors.New("could not read the password from stdin")
		}
		if len(b) > most {
			return errors.New("the password on stdin is longer than 64 KB; nothing was changed")
		}
		q.Password = strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
		return nil
	}
	in := bufio.NewReader(a.Stdin)
	for _, ask := range []struct {
		what string
		into *string
	}{{"App address (https://...): ", &q.AppURL}, {"User: ", &q.Username}} {
		if *ask.into != "" {
			continue
		}
		line, err := a.readLine(in, ask.what)
		if err != nil {
			return err
		}
		*ask.into = strings.TrimSpace(line)
	}
	if a.HideInput == nil {
		return errors.New("this terminal cannot hide a password: pass it on stdin")
	}
	restore, err := a.HideInput()
	if err != nil {
		return fmt.Errorf("this terminal cannot hide a password (%v): pass it on stdin", err)
	}
	defer restore()
	q.Password, err = a.readLine(in, "Password (not shown): ")
	fmt.Fprintln(a.Stdout)
	return err
}

// readLine asks for one line. Ctrl-C ends the wait: it cancels the context, not the read.
func (a *App) readLine(in *bufio.Reader, prompt string) (string, error) {
	fmt.Fprint(a.Stdout, prompt)
	type answer struct {
		line string
		err  error
	}
	got := make(chan answer, 1)
	go func() {
		line, err := in.ReadString('\n')
		got <- answer{line, err}
	}()
	select {
	case <-a.ctx().Done():
		return "", errors.New("cancelled")
	case g := <-got:
		if g.err != nil {
			return "", errors.New("no answer")
		}
		return strings.TrimSuffix(strings.TrimSuffix(g.line, "\n"), "\r"), nil
	}
}
