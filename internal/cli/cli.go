// Package cli is the poimo-agent command line.
package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/collies-ai/collie-agent/internal/agent"
	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/browser"
	"github.com/collies-ai/collie-agent/internal/cable"
	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/pairing"
	"github.com/collies-ai/collie-agent/internal/selfupdate"
	"github.com/collies-ai/collie-agent/internal/service"
	"github.com/collies-ai/collie-agent/internal/session"
	"github.com/collies-ai/collie-agent/internal/version"
)

// Exit codes.
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
	// exitWaiting is used by `pair --timeout` when the time is up and the person has not answered yet.
	exitWaiting = 3
	// exitStopped is used by `run` outside a service when it stops on purpose: the machine was revoked or is not
	// paired. Inside a service (--service) it exits 0 instead, so launchd and systemd do not restart it.
	exitStopped = 78
)

const usage = `poimo-agent connects this machine to collie, so collie can wake coding agents here.

Usage:
  poimo-agent pair [--server URL] [--name NAME] [--no-browser] [--force] [--discover claude,codex|none]
                   [--clone on|off|OWNER,...] [--timeout DURATION]
  poimo-agent unpair
  poimo-agent service install [--no-linger]|uninstall|status|start|stop|restart
  poimo-agent start|stop|restart       (same as service start|stop|restart)
  poimo-agent roots add|remove <folder> | roots list
  poimo-agent clones [list] | clones on [owner ...] | clones off | clones clean [--yes]
  poimo-agent status [--json]
  poimo-agent browser install|check|apparmor
  poimo-agent browser chrome on|off|status
  poimo-agent qa set --project SLUG [--codebase NAME] [--url URL] [--user USER]
  poimo-agent qa list | qa remove --project SLUG [--codebase NAME]
  poimo-agent qa allow-site --project SLUG [--codebase NAME] --site SITE [--remove]
  poimo-agent qa set --project SLUG --account NAME [--url URL] [--user EMAIL]
  poimo-agent qa remove --project SLUG --account NAME [--url URL]
  poimo-agent qa store [keychain|secret-service|file]
  poimo-agent run
  poimo-agent update [--version vX.Y.Z]
  poimo-agent version
  poimo-agent ship --file TRANSCRIPT [--url URL] [--agent claude|codex] [--pid PID] [--idle 30m] [--from-end]
  poimo-agent ship --hook | --print-hook

ship streams one Claude Code or Codex transcript to a transcript URL (default
$POIMO_TRANSCRIPT_URL) with no pairing: a gateway exports the variable and installs the
hook (` + "`poimo-agent ship --print-hook`" + ` prints its Claude Code settings), or runs
` + "`poimo-agent ship --agent codex --file <rollout>`" + ` itself.

Every command takes --profile NAME (or $POIMO_AGENT_PROFILE) to work on a separate
instance with its own pairing, config and service. The default is one instance per OS user.

poimo-agent was called collie-agent: a machine that had it keeps a collie-agent link to
this binary, its config and its COLLIE_AGENT_* variables.
`

// App holds what the commands need from the outside world, so tests can replace it.
type App struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// IsTerminal reports whether Stdin is a terminal a person can answer questions on.
	IsTerminal  func() bool
	Getenv      func(string) string
	GOOS        string
	Home        string
	UID         int
	Commander   service.Commander
	Executable  func() (string, error)
	OpenBrowser func(string) error
	Hostname    func() (string, error)
	// Context is the base context of long-running commands; Main cancels it on SIGINT and SIGTERM.
	Context context.Context
	// PairingClient, when set, replaces the default HTTP client of the device flow (tests).
	PairingClient func(server string) *pairing.Client
	// MachineAPI, when set, replaces the default machine API client (tests).
	MachineAPI func(server, token string) agent.Heartbeater
	// RunSleep, when set, replaces the heartbeat loop's sleep (tests).
	RunSleep func(ctx context.Context, d time.Duration) error
	// Argv is the process's command line (os.Args): `run` starts the updated binary with it after a self-update.
	Argv []string
	// Exec replaces the process with another program (syscall.Exec); tests replace it.
	Exec func(argv0 string, argv, envv []string) error
	// NewUpdater, when set, replaces the updater of the binary at exe (tests).
	NewUpdater func(exe string) *selfupdate.Updater
	// CheckGit, when set, replaces the git check `status` runs from the terminal when no agent is running (tests).
	CheckGit func(ctx context.Context) discovery.GitCheck
	// CheckGh, when set, replaces the gh check `status` runs from the terminal when no agent is running (tests).
	CheckGh func(ctx context.Context) discovery.GhCheck
	// FindAgents and CheckLogin, when set, replace how `status` looks for the agent CLIs and checks their logins from the
	// terminal when no agent is running (tests).
	FindAgents func(ctx context.Context) []machine.Agent
	CheckLogin func(ctx context.Context, agent string) discovery.LoginCheck
	// CheckBrowser and InstallBrowser, when set, replace how the QA browser is checked and installed (tests).
	CheckBrowser   func(ctx context.Context) discovery.BrowserCheck
	InstallBrowser func(ctx context.Context, out io.Writer) error
	// HideInput stops the terminal from showing what is typed until restore is called.
	HideInput func() (restore func(), err error)
	// StartDetached, when set, replaces how `ship --hook` starts `poimo-agent <argv>` in the background (tests).
	StartDetached func(argv []string) error
	// ReadProcess and Getppid, when set, replace how `ship --hook` reads the process table to find claude (tests).
	ReadProcess func(pid int) (Process, error)
	Getppid     func() int
}

// Main runs poimo-agent with args and returns the exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	home, _ := os.UserHomeDir()
	app := &App{
		Stdin: os.Stdin, IsTerminal: stdinIsTerminal, HideInput: hideInput,
		Stdout: stdout, Stderr: stderr, Getenv: os.Getenv, GOOS: runtime.GOOS, Home: home, UID: os.Getuid(),
		Commander: service.ExecCommander, Executable: os.Executable, OpenBrowser: browser.Open, Hostname: os.Hostname,
		Context: ctx, Argv: os.Args, Exec: syscall.Exec,
	}
	return app.Run(args)
}

// Run dispatches a command line.
func (a *App) Run(args []string) int {
	profileName, rest, err := extractProfile(args)
	if err != nil {
		fmt.Fprintln(a.Stderr, "poimo-agent:", err)
		return exitUsage
	}
	if profileName == "" {
		profileName = a.agentEnv("PROFILE")
	}
	if len(rest) == 0 {
		fmt.Fprint(a.Stderr, usage)
		return exitUsage
	}
	cmd, cmdArgs := rest[0], rest[1:]
	switch cmd {
	case "help", "-h", "--help":
		fmt.Fprint(a.Stdout, usage)
		return exitOK
	case "version", "--version":
		fmt.Fprintf(a.Stdout, "%s %s (%s/%s)\n", a.programName(), version.Version, a.GOOS, runtime.GOARCH)
		return exitOK
	case "ship":
		// No profile: ship needs no pairing, settings nor the profile's lock.
		return a.ship(cmdArgs)
	case session.QAMCPCommand:
		return a.qaMCP(cmdArgs)
	}
	profile, err := config.Resolve(profileName)
	if err != nil {
		fmt.Fprintln(a.Stderr, "poimo-agent:", err)
		return exitUsage
	}
	switch cmd {
	case "pair":
		return a.pair(profile, cmdArgs)
	case "unpair":
		return a.unpair(profile, cmdArgs)
	case "run":
		return a.run(profile, cmdArgs)
	case "status":
		return a.status(profile, cmdArgs)
	case "service":
		return a.service(profile, cmdArgs)
	case "start", "stop", "restart":
		return a.service(profile, append([]string{cmd}, cmdArgs...))
	case "roots":
		return a.roots(profile, cmdArgs)
	case "clones":
		return a.clones(profile, cmdArgs)
	case "update":
		return a.update(profile, cmdArgs)
	case "browser":
		return a.browser(profile, cmdArgs)
	case "qa":
		return a.qa(profile, cmdArgs)
	default:
		fmt.Fprintf(a.Stderr, "poimo-agent: unknown command %q\n\n%s", cmd, usage)
		return exitUsage
	}
}

// extractProfile pulls --profile NAME / --profile=NAME (or -profile) out of args, wherever it is.
func extractProfile(args []string) (string, []string, error) {
	var profile string
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		switch {
		case a == "--profile" || a == "-profile":
			if i+1 >= len(args) {
				return "", nil, errors.New("--profile needs a name")
			}
			profile = args[i+1]
			i++
		case strings.HasPrefix(a, "--profile="):
			profile = strings.TrimPrefix(a, "--profile=")
		case strings.HasPrefix(a, "-profile="):
			profile = strings.TrimPrefix(a, "-profile=")
		default:
			rest = append(rest, a)
		}
	}
	return profile, rest, nil
}

func (a *App) newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("poimo-agent "+name, flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	return fs
}

func (a *App) ctx() context.Context {
	if a.Context != nil {
		return a.Context
	}
	return context.Background()
}

func (a *App) fail(err error) int {
	fmt.Fprintln(a.Stderr, "poimo-agent:", err)
	return exitError
}

func (a *App) pair(p config.Profile, args []string) int {
	fs := a.newFlagSet("pair")
	server := fs.String("server", "", "collie URL (default "+config.DefaultServer+")")
	name := fs.String("name", "", "name of this machine in collie (default: the hostname)")
	noBrowser := fs.Bool("no-browser", false, "do not open the browser, only print the URL")
	force := fs.Bool("force", false, "pair again even if this profile is already paired")
	discoverFlag := fs.String("discover", "", "where else to find repos: claude,codex (the folders they trust) or none; asked when not given")
	cloneFlag := fs.String("clone", "", "whether poimo-agent clones the repositories you start in poimo: on, off, or only for these GitHub owners, e.g. acme,you (default: what config.json says, on when it says nothing)")
	timeout := fs.Duration("timeout", 0, "stop waiting for the approval after this long, e.g. 90s, with exit code 3; run pair again to go on with the same link (default: wait until the code expires)")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	timeoutGiven := false
	fs.Visit(func(f *flag.Flag) { timeoutGiven = timeoutGiven || f.Name == "timeout" })
	if timeoutGiven && *timeout <= 0 {
		fmt.Fprintln(a.Stderr, "poimo-agent: --timeout must be longer than 0, e.g. 90s")
		return exitUsage
	}
	var discover []string
	if *discoverFlag != "" {
		d, err := config.ParseDiscover(*discoverFlag)
		if err != nil {
			fmt.Fprintln(a.Stderr, "poimo-agent:", err)
			return exitUsage
		}
		discover = d
	}
	var clone *config.CloneRepos
	if *cloneFlag != "" {
		c, err := config.ParseCloneRepos(*cloneFlag)
		if err != nil {
			fmt.Fprintln(a.Stderr, "poimo-agent:", err)
			return exitUsage
		}
		clone = &c
	}
	existing, err := p.LoadCredentials()
	if err != nil && !errors.Is(err, config.ErrNotPaired) {
		return a.fail(err)
	}
	if existing != nil && !*force {
		return a.fail(fmt.Errorf("profile %q is already paired as machine #%s with %s; use --force to pair it again", p.Name, existing.MachineID, existing.Server))
	}
	rawServer := *server
	if rawServer == "" {
		rawServer = config.DefaultServer
	}
	srv, err := config.NormalizeServer(rawServer)
	if err != nil {
		return a.fail(err)
	}
	host, _ := a.Hostname()
	nameGiven := *name != ""
	if !nameGiven {
		*name = host
		if !p.IsDefault() {
			*name = host + " (" + p.Name + ")"
		}
	}
	if strings.TrimSpace(*name) == "" {
		return a.fail(errors.New("cannot tell this machine's hostname: pass --name"))
	}

	// Told before the link is shown: approving it is a yes to this too. A config.json that cannot be read stops here.
	flag := clone
	clone = pairCloning(p, srv, flag)
	if err := a.tellCloning(p, clone); err != nil {
		return a.fail(err)
	}
	ctx := a.ctx()
	var stopAt time.Time
	if *timeout > 0 {
		stopAt = time.Now().Add(*timeout)
	}
	unlock, err := a.lockPairing(ctx, p, srv, stopAt)
	if err != nil {
		return a.pairingStopped(err)
	}
	defer unlock()
	// Another `pair` may have finished while this one waited for the lock.
	creds, err := p.LoadCredentials()
	if err != nil && !errors.Is(err, config.ErrNotPaired) {
		return a.fail(err)
	}
	if creds == nil || (existing != nil && creds.MachineToken == existing.MachineToken) {
		// So may the request it goes on with have changed: whoever left it could have said something else.
		if now := pairCloning(p, srv, flag); !reflect.DeepEqual(now, clone) {
			clone = now
			if err := a.tellCloning(p, clone); err != nil {
				return a.fail(err)
			}
		}
		client := pairing.NewClient(srv)
		if a.PairingClient != nil {
			client = a.PairingClient(srv)
		}
		client.StopAt = stopAt
		creds, err = a.requestPairing(ctx, p, client, pairing.Machine{Name: *name, OS: a.GOOS, Hostname: host}, clone, nameGiven, !*noBrowser)
		if err != nil {
			return a.pairingStopped(err)
		}
	} else {
		clone = flag // the other `pair` saved what its request said
	}
	fmt.Fprintf(a.Stdout, "Paired as machine #%s. Credentials saved to %s.\n", creds.MachineID, p.CredentialsPath())
	if err := saveCloning(p, clone); err != nil {
		return a.fail(fmt.Errorf("paired, but could not save whether to clone repositories (poimo-agent clones on|off sets it): %w", err))
	}
	if err := a.askDiscover(p, discover); err != nil {
		return a.fail(fmt.Errorf("paired, but could not save the discovery answer: %w", err))
	}
	next := "poimo-agent service install"
	if !p.IsDefault() {
		next += " --profile " + p.Name
	}
	fmt.Fprintf(a.Stdout, "Next: run `%s` to keep it running in the background.\n", next)
	if existing != nil {
		fmt.Fprintln(a.Stdout, "If the service was already installed, run that command again so it picks up the new pairing.")
	}
	return exitOK
}

// pairingStopped reports why `pair` ended without a pairing and returns its exit code.
func (a *App) pairingStopped(err error) int {
	switch {
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(a.Stderr, "poimo-agent: pairing cancelled")
		return exitError
	case errors.Is(err, pairing.ErrStillWaiting):
		fmt.Fprintln(a.Stderr, "poimo-agent: still waiting for the approval: run the same command again to go on with the same link")
		return exitWaiting
	}
	return a.fail(err)
}

// lockPairing makes this the only `pair` of the profile, so two of them never poll with the same code: collie gives the
// machine's token to one of them only. While another one holds the lock (left running in the background, say) it shows
// that one's link and waits for it to end.
func (a *App) lockPairing(ctx context.Context, p config.Profile, srv string, stopAt time.Time) (func(), error) {
	if err := p.EnsureDir(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p.PairLockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	shown := false
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil // closing it releases the lock
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("locking %s: %w", p.PairLockPath(), err)
		}
		if r, _ := p.LoadPendingPairing(); r != nil && !shown {
			if r.Server != srv {
				f.Close()
				return nil, fmt.Errorf("another `poimo-agent pair` is waiting for an approval in %s: stop it first", r.Server)
			}
			a.showPairing(r)
			fmt.Fprintln(a.Stdout, "Another `poimo-agent pair` is already waiting for this approval. Waiting for it...")
			shown = true
		}
		if !stopAt.IsZero() && !time.Now().Before(stopAt) {
			f.Close()
			return nil, pairing.ErrStillWaiting
		}
		a.sleep(500 * time.Millisecond)
		if err := ctx.Err(); err != nil {
			f.Close()
			return nil, err
		}
	}
}

// requestPairing gets the machine approved and saves its credentials. It goes on with the request an earlier `pair` was
// stopped at while its code is valid, so the link the person already has keeps working, and asks for a new one
// otherwise. The saved request is deleted once it can no longer be approved.
func (a *App) requestPairing(ctx context.Context, p config.Profile, client *pairing.Client, m pairing.Machine, clone *config.CloneRepos, nameGiven, openBrowser bool) (*config.Credentials, error) {
	r, err := a.savedPairing(p, client.Server)
	if err != nil {
		return nil, err
	}
	if r != nil {
		if nameGiven && r.Name != m.Name {
			fmt.Fprintf(a.Stderr, "poimo-agent: going on with the request made as %q: rename the machine in collie once it is paired\n", r.Name)
		}
		if !reflect.DeepEqual(r.CloneRepos, clone) {
			r.CloneRepos = clone
			if err := p.SavePendingPairing(r); err != nil {
				return nil, fmt.Errorf("could not save the pairing request: %w", err)
			}
		}
	} else {
		if r, err = client.Authorize(ctx, m); err != nil {
			return nil, err
		}
		r.CloneRepos = clone
		if err := p.SavePendingPairing(r); err != nil {
			return nil, fmt.Errorf("could not save the pairing request: %w", err)
		}
	}
	link := a.showPairing(r)
	if openBrowser && a.OpenBrowser != nil && a.OpenBrowser(link) == nil {
		fmt.Fprintln(a.Stdout, "Opened your browser. Waiting for approval...")
	} else {
		fmt.Fprintln(a.Stdout, "Waiting for approval...")
	}

	// Not saving the schedule costs at most a poll that is too early: go on.
	client.OnSchedule = func(r *config.PendingPairing) { _ = p.SavePendingPairing(r) }
	res, err := client.Poll(ctx, r)
	if err != nil {
		if pairing.Over(err) {
			_ = p.DeletePendingPairing()
		}
		return nil, err
	}
	creds := &config.Credentials{Server: r.Server, MachineID: res.MachineID, MachineToken: res.MachineToken, Name: r.Name, PairedAt: time.Now().UTC()}
	err = p.SaveCredentials(creds)
	// Redeemed: the code is of no more use, even when the credentials could not be saved.
	_ = p.DeletePendingPairing()
	if err != nil {
		return nil, fmt.Errorf("paired, but could not save the credentials: %w", err)
	}
	return creds, nil
}

// savedPairing is the request an earlier `pair` left, when it is one for srv that can still be approved; nil otherwise.
// One that is of no use any more is deleted. One for another server is left for the new request to replace.
func (a *App) savedPairing(p config.Profile, srv string) (*config.PendingPairing, error) {
	r, err := p.LoadPendingPairing()
	if err == nil && r == nil {
		return nil, nil
	}
	if err != nil || !usablePairing(r) {
		return nil, p.DeletePendingPairing()
	}
	if r.Server != srv {
		return nil, nil
	}
	return r, nil
}

// pairCloning is what the person said about cloning for this pairing: the --clone flag, or the one of the `pair` whose
// request this one goes on with. nil when neither said anything.
func pairCloning(p config.Profile, srv string, flag *config.CloneRepos) *config.CloneRepos {
	if flag != nil {
		return flag
	}
	// Only read: another `pair` may be using the request, and requestPairing deals with one that is of no use.
	if r, err := p.LoadPendingPairing(); err == nil && r != nil && r.Server == srv && usablePairing(r) {
		return r.CloneRepos
	}
	return nil
}

// usablePairing says whether a saved request can still be approved.
func usablePairing(r *config.PendingPairing) bool {
	return r.DeviceCode != "" && r.UserCode != "" && time.Now().Before(r.ExpiresAt) &&
		pairing.ValidateVerificationURI(r.VerificationURI) == nil &&
		(r.VerificationURIComplete == "" || pairing.ValidateVerificationURI(r.VerificationURIComplete) == nil)
}

// showPairing prints where to approve the request and returns the complete link, with the code in it.
func (a *App) showPairing(r *config.PendingPairing) string {
	link := r.VerificationURIComplete
	if link == "" {
		link = r.VerificationURI
	}
	fmt.Fprintf(a.Stdout, "To pair %q with collie, open\n\n    %s\n\nand confirm this code:\n\n    %s\n\nOr open %s\n", r.Name, r.VerificationURI, r.UserCode, link)
	return link
}

// askDiscover records in config.json whether repos are also found where Claude Code and Codex were trusted. The
// --discover flag (flag non-nil) always sets it. Otherwise the person is asked once, on a terminal, and only when
// config.json has no answer yet, so pair --force keeps an earlier one. Without a terminal nothing is written: only root
// folders, as before.
func (a *App) askDiscover(p config.Profile, flag []string) error {
	s, err := p.LoadSettings()
	if err != nil {
		return err
	}
	answer := flag
	if answer == nil {
		if s.Discover != nil || a.IsTerminal == nil || !a.IsTerminal() || a.Stdin == nil {
			return nil
		}
		fmt.Fprint(a.Stdout, "Use the repos you already opened with Claude Code or Codex? [Y/n] ")
		line, err := bufio.NewReader(a.Stdin).ReadString('\n')
		if err != nil && (err != io.EOF || strings.TrimSpace(line) == "") {
			// No answer (end of input or a read error) is not consent: leave it unset.
			if s.CloneRepos.Enabled() {
				fmt.Fprintln(a.Stdout, "\nNo answer: those repos are left alone (pair --force --discover claude,codex turns discovery on).")
				a.tellNoFolder(s.CloneRepos)
			} else {
				fmt.Fprintln(a.Stdout, "\nNo answer: only repos under root folders will be found (pair --force --discover claude,codex turns discovery on).")
			}
			return nil
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "", "y", "yes":
			answer = slices.Clone(config.DiscoverSources)
		default:
			answer = []string{}
		}
	}
	s.Discover = &answer
	if err := p.SaveSettings(s); err != nil {
		return err
	}
	switch {
	case len(answer) > 0:
		fmt.Fprintf(a.Stdout, "Repos trusted in %s will be found and allowed (\"discover\" in %s).\n", strings.Join(answer, " and "), p.SettingsPath())
	case s.CloneRepos.Enabled():
		a.tellNoFolder(s.CloneRepos)
	default:
		fmt.Fprintf(a.Stdout, "Only repos under root folders will be found (poimo-agent roots add <folder>).\n")
	}
	return nil
}

func (a *App) unpair(p config.Profile, args []string) int {
	fs := a.newFlagSet("unpair")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if err := p.DeleteCredentials(); err != nil {
		return a.fail(err)
	}
	if err := p.DeletePendingPairing(); err != nil {
		return a.fail(err)
	}
	fmt.Fprintf(a.Stdout, "Forgot the pairing of profile %q. Revoke the machine in collie (Settings → Runners) too.\n", p.Name)
	return exitOK
}

func (a *App) run(p config.Profile, args []string) int {
	fs := a.newFlagSet("run")
	asService := fs.Bool("service", false, "running under launchd or systemd: exit 0 when stopped on purpose so it is not restarted")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	logger := log.New(a.Stderr, "poimo-agent: ", log.LstdFlags)
	stopped := exitStopped
	if *asService {
		stopped = exitOK
	}
	// The binary a self-update replaces and restarts on: resolved now, before anything can rename it.
	exe := a.executable()
	lockRelease, err := agent.Lock(p)
	// A service waits a while for the lock: right after an update moves a machine from collie-agent's service to
	// poimo-agent's (migrate.go), the old one holds it until the move ends it.
	for wait := 0; *asService && errors.Is(err, agent.ErrAlreadyRunning) && wait < serviceLockWait; wait++ {
		a.sleep(time.Second)
		lockRelease, err = agent.Lock(p)
	}
	if err != nil {
		logger.Print(err)
		return exitError
	}
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(lockRelease) }
	defer unlock()
	if *asService && a.agentEnv("NO_MIGRATE") == "" {
		exe = migrateBinary(exe, logger)
		if a.migrateService(p, exe, logger) {
			logger.Print("the poimo-agent service runs this profile now")
			return exitOK
		}
	}
	if *asService && a.agentEnv("NO_SERVICE_REFRESH") == "" && a.refreshService(p, exe, logger) {
		return exitOK
	}
	creds, err := p.LoadCredentials()
	if errors.Is(err, config.ErrNotPaired) {
		logger.Printf("profile %q is not paired: run `poimo-agent pair` and then start the service again", p.Name)
		return stopped
	}
	if err != nil {
		logger.Print(err)
		return exitError
	}
	settings, err := p.LoadSettings()
	if err != nil {
		logger.Print(err)
		return exitError
	}
	ua := "poimo-agent/" + version.Version
	var api agent.Heartbeater = machine.NewClient(creds.Server, creds.MachineToken, ua)
	if a.MachineAPI != nil {
		api = a.MachineAPI(creds.Server, creds.MachineToken)
	}
	r := &agent.Runner{Profile: p, MachineID: creds.MachineID, API: api, Settings: settings, Log: logger, Sleep: a.RunSleep}
	r.Discover = func(roots, sources []string) ([]discovery.Repo, []discovery.Skipped) {
		return discovery.DiscoverAll(a.Home, sources, roots)
	}
	r.ReloadSettings = p.LoadSettings
	if p.ReposDir != "" {
		r.Clones = &clones.Store{Dir: p.ReposDir}
	}
	r.CheckLogin = discovery.CheckLogin
	r.ProbeUsage = session.ProbeClaudeUsage
	r.CheckBrowser = func(ctx context.Context, limit time.Duration) discovery.BrowserCheck {
		return a.checkBrowser(ctx, p, limit)
	}
	r.OwnChrome = p.OwnChrome
	chromeLock, err := config.ChromeLockPath()
	if err != nil {
		logger.Print(err)
		return exitError
	}
	r.HoldChrome = func() (func(), error) { return discovery.HoldChrome(chromeLock) }
	if exe != "" {
		r.Updater = a.updater(exe)
	} else {
		r.Updater = unsupportedUpdater("the path of the running binary is unknown")
	}
	// The full machine API turns on discovery, bindings and dispatches; the cable is the push channel for them.
	if remote, ok := api.(agent.Remote); ok {
		r.Remote = remote
		r.Cable = &cable.Client{Server: creds.Server, Token: creds.MachineToken, UserAgent: ua}
	}
	if sapi, ok := api.(session.API); ok {
		max := settings.MaxConcurrency
		if max <= 0 {
			max = agent.DefaultMaxConcurrency
		}
		r.Sessions = &session.Manager{API: sapi, Dir: filepath.Join(p.Dir, "sessions"), Log: logger, MaxConcurrency: max, Setup: settings.SessionSetup, RepoSetup: settings.RepoSetup, PhoneNotifications: settings.PhoneNotifications,
			RemoteControl: settings.RemoteControl, Secrets: []string{creds.MachineToken},
			QA: &session.QA{Browser: a.qaBrowser(p), Accounts: p.LoadQAAccounts, Profile: p, Program: exe, Server: creds.Server, OwnChrome: p.OwnChrome}}
	}
	logger.Printf("poimo-agent %s running as machine #%s with %s (profile %q, %d root folders, discovery %v)", version.Version, creds.MachineID, creds.Server, p.Name, len(settings.RootFolders), settings.DiscoverFrom())
	if err := r.Loop(a.ctx()); err != nil {
		if errors.Is(err, agent.ErrRestartForUpdate) {
			// The sessions are suspended: start the new binary in this process, with the same PID, arguments,
			// environment and profile, whether launchd, systemd or a terminal runs it. The profile's lock is released
			// first (the new binary takes it again).
			unlock()
			argv := []string{exe, "run"}
			if len(a.Argv) > 1 {
				argv = append([]string{exe}, a.Argv[1:]...)
			}
			logger.Printf("starting %s", exe)
			err := a.Exec(exe, argv, os.Environ())
			// Only reached when exec failed: exit with an error so the service manager starts the new binary.
			logger.Printf("could not start the updated poimo-agent: %v", err)
			return exitError
		}
		if errors.Is(err, machine.ErrRevoked) {
			return stopped
		}
		logger.Print(err)
		return exitError
	}
	logger.Print("stopped")
	return exitOK
}

// serviceLockWait is how many seconds `run --service` waits for the profile's lock before it gives up.
const serviceLockWait = 60

// serviceRefreshWait is how long `run --service` waits for the service manager to restart it on a refreshed plist or
// unit before it goes on running as it is.
const serviceRefreshWait = 2 * time.Minute

// refreshService applies what an update changed in the service's own definition (the plist's ProcessType, say): a
// self-update replaces only the binary, and `service install` is not run again. When the installed plist or unit is
// not the one this version writes, it is rewritten and reloaded, which restarts this process: refreshService then
// waits to be stopped and returns true. It runs before any session starts, so the restart drops nothing. Any failure
// is logged and the agent goes on as it is; the new file applies at the next login anyway.
// Only the service itself does this: another `run --service` finds the same service by its name, with another config
// folder or PATH to write in it, and leaves it alone.
// POIMO_AGENT_NO_SERVICE_REFRESH=1 keeps a plist or unit edited by hand.
func (a *App) refreshService(p config.Profile, exe string, logger *log.Logger) bool {
	if exe == "" {
		return false
	}
	m, err := a.serviceManager(p)
	if err != nil {
		return false
	}
	env, err := envFrom(a.Getenv)
	if err != nil {
		logger.Printf("kept the %s service as it is: %v", m.Name(), err)
		return false
	}
	spec := service.Spec{Profile: p, Executable: exe, Env: env}
	outdated, err := m.Outdated(spec)
	if err != nil {
		logger.Printf("could not check the %s service: %v", m.Name(), err)
		return false
	}
	if !outdated {
		return false
	}
	own, err := m.OwnedByProcess()
	if err != nil {
		logger.Printf("left the installed %s service alone: %v", m.Name(), err)
		return false
	}
	changed, err := own.Refresh(spec)
	if err != nil {
		if changed {
			logger.Printf("rewrote %s but could not reload it (%v): it applies at the next login", m.Path(), err)
		} else {
			logger.Printf("could not check the %s service: %v", m.Name(), err)
		}
		return false
	}
	if !changed {
		return false
	}
	logger.Printf("updated %s to this version's service definition; restarting on it", m.Path())
	ctx, cancel := context.WithTimeout(a.ctx(), serviceRefreshWait)
	defer cancel()
	if a.RunSleep != nil {
		_ = a.RunSleep(ctx, serviceRefreshWait)
	} else {
		<-ctx.Done()
	}
	if a.ctx().Err() != nil {
		return true
	}
	logger.Printf("the %s service was not restarted within %s: running on as it is", m.Name(), serviceRefreshWait)
	return false
}

// sleep waits d, or not at all in tests that set RunSleep.
func (a *App) sleep(d time.Duration) {
	if a.RunSleep != nil {
		_ = a.RunSleep(context.Background(), d)
		return
	}
	time.Sleep(d)
}

func (a *App) serviceManager(p config.Profile) (service.Manager, error) {
	return service.New(service.Options{GOOS: a.GOOS, Home: a.Home, UID: a.UID, Run: a.Commander, Profile: p})
}

func (a *App) status(p config.Profile, args []string) int {
	fs := a.newFlagSet("status")
	asJSON := fs.Bool("json", false, "print the state as one JSON object, for scripts and coding agents")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *asJSON {
		return a.statusJSON(p)
	}
	w := a.Stdout
	fmt.Fprintf(w, "Profile:     %s (%s)\n", p.Name, p.Dir)
	creds, err := p.LoadCredentials()
	switch {
	case errors.Is(err, config.ErrNotPaired):
		fmt.Fprintln(w, "Pairing:     not paired (run `poimo-agent pair`)")
	case err != nil:
		fmt.Fprintf(w, "Pairing:     unreadable: %v\n", err)
	default:
		fmt.Fprintf(w, "Pairing:     machine #%s %q with %s, since %s\n", creds.MachineID, creds.Name, creds.Server, creds.PairedAt.Local().Format(time.RFC3339))
	}

	st, _ := p.LoadState()
	running := agent.IsLocked(p)
	switch {
	case creds != nil && st != nil && st.Revoked && st.MachineID == creds.MachineID:
		fmt.Fprintf(w, "Connection:  revoked: collie rejected the machine token at %s; pair again with --force\n", st.LastErrorAt.Local().Format(time.RFC3339))
	case !running:
		fmt.Fprintln(w, "Connection:  not running")
	case st == nil || st.LastHeartbeatAt.IsZero():
		fmt.Fprintln(w, "Connection:  running, no heartbeat yet")
	default:
		fmt.Fprintf(w, "Connection:  running, last heartbeat %s ago\n", time.Since(st.LastHeartbeatAt).Round(time.Second))
	}
	if running && st != nil && st.Connection != "" {
		fmt.Fprintf(w, "Dispatches:  over the %s, %d running\n", st.Connection, len(st.Running))
	}
	if running && st != nil {
		for _, rs := range st.Resumed {
			switch rs.Status {
			case "failed":
				fmt.Fprintf(w, "Restored:    session #%d failed: %s\n", rs.SessionID, rs.Reason)
			default:
				fmt.Fprintf(w, "Restored:    session #%d %s\n", rs.SessionID, rs.Status)
			}
		}
	}
	if settings, err := p.LoadSettings(); err != nil {
		fmt.Fprintf(w, "Config:      unreadable: %v\n", err)
	} else {
		if len(settings.RootFolders) == 0 {
			fmt.Fprintln(w, "Roots:       none (only a use that works in a folder of yours needs one: poimo-agent roots add <folder>)")
		} else {
			fmt.Fprintf(w, "Roots:       %s\n", strings.Join(settings.RootFolders, ", "))
		}
		switch {
		case settings.Discover == nil:
			fmt.Fprintln(w, "Discovery:   off (not asked; pair --force --discover claude,codex turns it on)")
		case len(*settings.Discover) == 0:
			fmt.Fprintln(w, "Discovery:   off")
		default:
			fmt.Fprintf(w, "Discovery:   repos trusted in %s\n", strings.Join(*settings.Discover, ", "))
		}
	}
	if st != nil && st.Repos > 0 {
		fmt.Fprintf(w, "Repos:       %d matching a codebase\n", st.Repos)
	} else if running && st != nil && st.Git != nil && len(st.Clones) == 0 {
		// The agent has scanned at least once (it checks git before every scan). Uses in poimo-agent's own clones need none.
		fmt.Fprintln(w, "Repos:       none matching a codebase (are the repos under a root folder, with a github.com remote of a codebase collie granted this machine?)")
	}
	if running && st != nil {
		a.statusSkipped(w, st.Skipped)
	}
	a.statusClones(w, p, st)
	a.statusGit(w, running, st)
	a.statusGh(w, running, st)
	a.statusAgents(w, running, st)
	a.statusBrowser(w, p, running, st)
	a.statusQA(w, p)
	if st != nil {
		for _, b := range st.Bindings {
			line := fmt.Sprintf("Binding:     #%d %s/%s", b.RunnerID, b.Project, b.Codebase)
			if b.Purpose != "" {
				line += " " + b.Purpose
			}
			if b.Environment != "" {
				line += " on " + b.Environment
			}
			if b.Folder != "" {
				line += " in " + b.Folder
			} else if b.Purpose == bindings.QAPurpose {
				line += " (no folder: poimo's tools and the QA browser)"
			} else if bindings.RepolessPurpose(b.Purpose) {
				line += " (no folder: MCP only)"
			}
			if b.Managed && b.Folder != "" {
				line += " (poimo-agent's own clone)"
			}
			if b.Pinned {
				line += " (pinned)"
			}
			if b.PermissionMode != "" {
				line += fmt.Sprintf(", permissions %s", b.PermissionMode)
				if b.PermissionFrom != "" && b.PermissionFrom != "collie" {
					line += " from the " + b.PermissionFrom
				}
				if b.FullLowered {
					line += " (poimo asked for full; only this machine's config.json can set it)"
				}
			}
			if b.Refused != "" {
				line += " — refused: " + b.Refused
			}
			fmt.Fprintln(w, line)
		}
	}
	if st != nil && st.LastError != "" && !st.Revoked && st.LastErrorAt.After(st.LastHeartbeatAt) {
		fmt.Fprintf(w, "Last error:  %s (%s)\n", st.LastError, st.LastErrorAt.Local().Format(time.RFC3339))
	}

	if m, err := a.serviceManagerFor(p); err == nil {
		s, _ := m.Status()
		if s.Installed {
			fmt.Fprintf(w, "Service:     %s installed, %s\n", m.Name(), s.Detail)
			if s.Warning != "" {
				fmt.Fprintf(w, "             warning: %s\n", s.Warning)
			}
		} else {
			fmt.Fprintf(w, "Service:     not installed (run `poimo-agent service install`)\n")
		}
	}
	return exitOK
}

// statusSkipped lists the folders the running agent's last scan left out, with what to do when it is macOS privacy
// protection.
func (a *App) statusSkipped(w io.Writer, skipped []config.SkippedFolder) {
	hint := ""
	for _, s := range skipped {
		fmt.Fprintf(w, "Skipped:     %s (%s): %s\n", s.Path, s.Source, s.Reason)
		if hint == "" {
			hint = discovery.PrivacyHint(a.GOOS, a.executable(), s.Reason)
		}
	}
	if hint != "" {
		fmt.Fprintf(w, "             fix: %s\n", hint)
	}
}

// statusGit tells whether git works for the sessions. The running agent's own check is the one that counts: a
// service has its own PATH and, on macOS, its own permissions. Without it (no agent running, or one that has not
// checked), git is checked from here, and the line says so.
func (a *App) statusGit(w io.Writer, running bool, st *config.State) {
	var c discovery.GitCheck
	var from string
	switch {
	case running && st != nil && st.Git != nil:
		c = discovery.GitCheck{Path: st.Git.Path, Version: st.Git.Version, Error: st.Git.Error}
		from = fmt.Sprintf("checked by the running agent %s ago", time.Since(st.Git.CheckedAt).Round(time.Second))
	default:
		check := a.CheckGit
		if check == nil {
			check = discovery.CheckGit
		}
		c = check(a.Context)
		from = "checked from this terminal; the service runs with its own PATH and permissions"
		if running {
			// Not checked yet, or an agent from before the check.
			from = "checked from this terminal: the running agent has not checked it; the service runs with its own PATH and permissions"
		}
	}
	if c.OK() {
		fmt.Fprintf(w, "Git:         %s at %s (%s)\n", c.Version, c.Path, from)
		return
	}
	fmt.Fprintf(w, "Git:         not working: %s (%s)\n", c.Error, from)
	if hint := discovery.GitHint(a.GOOS, a.executable(), c); hint != "" {
		fmt.Fprintf(w, "             fix: %s\n", hint)
	}
}

// statusGh tells whether gh and its stack extension are ready for the sessions, from the running agent's check like
// statusGit, or from this terminal without one.
func (a *App) statusGh(w io.Writer, running bool, st *config.State) {
	var c discovery.GhCheck
	var from string
	switch {
	case running && st != nil && st.Gh != nil:
		c = discovery.GhCheck{Path: st.Gh.Path, Version: st.Gh.Version, Stack: st.Gh.Stack, Error: st.Gh.Error}
		from = fmt.Sprintf("checked by the running agent %s ago", time.Since(st.Gh.CheckedAt).Round(time.Second))
	default:
		check := a.CheckGh
		if check == nil {
			check = discovery.CheckGh
		}
		c = check(a.Context)
		from = "checked from this terminal; the service runs with its own PATH and permissions"
		if running {
			from = "checked from this terminal: the running agent has not checked it; the service runs with its own PATH and permissions"
		}
	}
	switch {
	case c.OK():
		fmt.Fprintf(w, "GitHub CLI:  %s at %s, with gh-stack (%s)\n", c.Version, c.Path, from)
		return
	case c.Error != "":
		fmt.Fprintf(w, "GitHub CLI:  not working: %s (%s)\n", c.Error, from)
	default:
		fmt.Fprintf(w, "GitHub CLI:  %s at %s, without the gh-stack extension (%s)\n", c.Version, c.Path, from)
	}
	if hint := discovery.GhHint(c); hint != "" {
		fmt.Fprintf(w, "             fix: %s\n", hint)
	}
}

// statusAgents tells, for each agent this version can run, whether it is ready, not installed or not signed in, with
// the command that fixes it: as the running agent last saw it, like statusGit, or checked from this terminal.
func (a *App) statusAgents(w io.Writer, running bool, st *config.State) {
	agents, seen := a.agentStates(running, st)
	from := "checked from this terminal; the service runs with its own PATH"
	if seen {
		from = "as the running agent sees it"
	}
	for _, ag := range agents {
		label := discovery.AgentLabel(ag.Name)
		fix := ""
		switch {
		case !ag.Installed:
			fmt.Fprintf(w, "Agent:       %s: not installed (%s)\n", label, from)
			fix = discovery.InstallCommand(ag.Name)
		case ag.Blocked != "":
			fmt.Fprintf(w, "Agent:       %s: runs no sessions: %s\n", label, ag.Blocked)
		case ag.Login == discovery.LoginOK:
			fmt.Fprintf(w, "Agent:       %s: ready, %s (%s)\n", label, ag.Version, from)
		case ag.Login == discovery.LoginFailed:
			fmt.Fprintf(w, "Agent:       %s: not signed in: %s (%s)\n", label, ag.Message, from)
			fix = discovery.LoginCommand(ag.Name)
		default:
			why := "its sign-in is being checked"
			if ag.Message != "" {
				why = "its sign-in could not be checked: " + ag.Message
			}
			fmt.Fprintf(w, "Agent:       %s: installed, %s; %s (%s)\n", label, ag.Version, why, from)
		}
		if fix != "" {
			fmt.Fprintf(w, "             fix: %s\n", fix)
		}
	}
}

// agentStates is each agent this version can run, as the running agent last saw it (seen) or checked from this terminal.
func (a *App) agentStates(running bool, st *config.State) (agents []config.AgentState, seen bool) {
	if running && st != nil && len(st.Agents) > 0 {
		return st.Agents, true
	}
	return a.checkAgents(), false
}

// checkAgents looks for the agent CLIs and checks their logins from this terminal.
func (a *App) checkAgents() []config.AgentState {
	find, login := a.FindAgents, a.CheckLogin
	if find == nil {
		find = discovery.FindAgents
	}
	if login == nil {
		login = discovery.CheckLogin
	}
	found := find(a.ctx())
	out := make([]config.AgentState, len(discovery.KnownAgents))
	var wg sync.WaitGroup
	for i, name := range discovery.KnownAgents {
		out[i].Name = name
		for _, ag := range found {
			if ag.Name != name {
				continue
			}
			out[i].Installed, out[i].Version = true, ag.Version
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := login(a.ctx(), name)
				out[i].Message = c.Message
				if c.Status != discovery.LoginUnknown {
					out[i].Login = c.Status
				}
			}()
		}
	}
	wg.Wait()
	return out
}

func (a *App) service(p config.Profile, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(a.Stderr, "usage: poimo-agent service install|uninstall|status|start|stop|restart")
		return exitUsage
	}
	m, err := a.serviceManagerFor(p)
	if err != nil {
		return a.fail(err)
	}
	switch args[0] {
	case "install":
		if m, err = a.serviceManager(p); err != nil {
			return a.fail(err)
		}
		fs := a.newFlagSet("service install")
		noLinger := fs.Bool("no-linger", false, "Linux: leave systemd lingering as it is, so the service runs only while you are logged in")
		if err := fs.Parse(args[1:]); err != nil {
			return exitUsage
		}
		// Both services are checked before either is changed.
		own, err := m.OwnedByFolder()
		if err != nil {
			return a.refused(p, args, err)
		}
		old, oldService, err := a.legacyService(p)
		if err != nil {
			return a.refused(p, args, err)
		}
		if _, err := p.LoadCredentials(); err != nil {
			return a.fail(err)
		}
		exe, err := a.Executable()
		if err != nil {
			return a.fail(fmt.Errorf("cannot find the poimo-agent binary: %w", err))
		}
		env, err := envFrom(a.Getenv)
		if err != nil {
			return a.fail(err)
		}
		spec := service.Spec{Profile: p, Executable: exe, Env: env}
		if oldService != nil {
			if err := oldService.Uninstall(); err != nil {
				return a.fail(err)
			}
			fmt.Fprintf(a.Stdout, "Removed the old %s service.\n", old.Name())
		}
		if err := own.Install(spec); err != nil {
			return a.fail(err)
		}
		fmt.Fprintf(a.Stdout, "Installed and started %s (%s).\n", m.Name(), m.Path())
		switch lm := m.(type) {
		case *service.Launchd:
			fmt.Fprintf(a.Stdout, "Logs: %s\n", lm.LogPath())
		case *service.Systemd:
			fmt.Fprintf(a.Stdout, "Logs: journalctl --user -u %s -f\n", lm.Name())
			a.ensureLinger(lm, *noLinger)
		}
		return exitOK
	case "uninstall":
		m, own, err := a.ownService(p)
		if err != nil {
			return a.refused(p, args, err)
		}
		if err := own.Uninstall(); err != nil {
			return a.fail(err)
		}
		fmt.Fprintf(a.Stdout, "Stopped and removed %s.\n", m.Name())
		// The old service may be another folder's: removing this one's is still what was asked.
		old, oldService, err := a.legacyService(p)
		switch {
		case old.Name() == m.Name(): // it was the old one
		case err != nil:
			fmt.Fprintf(a.Stderr, "Left the old %s service alone: %v\n", old.Name(), err)
		case oldService != nil:
			if err := oldService.Uninstall(); err != nil {
				return a.fail(err)
			}
			fmt.Fprintf(a.Stdout, "Stopped and removed the old %s.\n", old.Name())
		}
		return exitOK
	case "start", "restart":
		m, own, err := a.ownService(p)
		if err != nil {
			return a.refused(p, args, err)
		}
		// An unpaired agent exits at once: say so instead of starting it.
		if _, err := p.LoadCredentials(); err != nil {
			return a.fail(err)
		}
		do, done := own.Start, "Started"
		if args[0] == "restart" {
			do, done = own.Restart, "Restarted"
		}
		if err := do(); err != nil {
			return a.fail(err)
		}
		fmt.Fprintf(a.Stdout, "%s %s.\n", done, m.Name())
		return exitOK
	case "stop":
		m, own, err := a.ownService(p)
		if err != nil {
			return a.refused(p, args, err)
		}
		if err := own.Stop(); err != nil {
			return a.fail(err)
		}
		fmt.Fprintf(a.Stdout, "Stopped %s. It starts again at your next login, or with `poimo-agent service start`.\n", m.Name())
		return exitOK
	case "status":
		s, err := m.Status()
		if err != nil {
			return a.fail(err)
		}
		if !s.Installed {
			fmt.Fprintf(a.Stdout, "%s: not installed\n", m.Name())
			return exitError
		}
		fmt.Fprintf(a.Stdout, "%s: %s (%s)\n", m.Name(), s.Detail, s.Path)
		if s.Warning != "" {
			fmt.Fprintf(a.Stdout, "Warning: %s\n", s.Warning)
		}
		if !s.Running {
			return exitError
		}
		return exitOK
	default:
		fmt.Fprintf(a.Stderr, "poimo-agent: unknown service command %q (install, uninstall, status, start, stop or restart)\n", args[0])
		return exitUsage
	}
}

// refused says why `service <args>` may not touch the installed service and, when that service uses another config
// folder, the command that works on it.
func (a *App) refused(p config.Profile, args []string, err error) int {
	a.fail(err)
	var other *service.OtherFolderError
	if !errors.As(err, &other) {
		return exitError
	}
	command := func(args ...string) string {
		args = append([]string{"service"}, args...)
		if !p.IsDefault() || a.agentEnv("PROFILE") != "" {
			args = append(args, "--profile", p.Name)
		}
		return other.Command(args...)
	}
	fmt.Fprintf(a.Stderr, "To run this on that service:\n  %s\n", command(args...))
	if args[0] == "install" {
		fmt.Fprintf(a.Stderr, "To move the service to %s, remove it there first and then run this command again:\n  %s\n", other.Ours, command("uninstall"))
	}
	return exitError
}

// ensureLinger turns systemd lingering on after a Linux install, so the service outlives the session (often SSH) that
// installed it and starts at boot. When it cannot, the install still stands: it says so on stderr, with the command
// to run, since a service that stops at logout looks installed and running until then.
func (a *App) ensureLinger(d *service.Systemd, skip bool) {
	if skip {
		if d.Linger() != service.LingerOn {
			fmt.Fprintln(a.Stdout, "Lingering left off (--no-linger): the service stops when your last session ends.")
		}
		return
	}
	changed, err := d.EnableLinger()
	switch {
	case err != nil:
		fmt.Fprintf(a.Stderr, "Warning: could not turn on lingering, so the service stops when your last session ends.\n"+
			"  %v\n  Run `sudo loginctl enable-linger %s` to keep it running after you log out.\n", err, a.userName())
	case changed:
		fmt.Fprintln(a.Stdout, "Turned on lingering (loginctl enable-linger): the service keeps running after you log out and starts at boot.")
	}
}

// userName is the name of the user running poimo-agent, for commands it prints; $USER when it cannot tell.
func (a *App) userName() string {
	if v := a.Getenv("USER"); v != "" {
		return v
	}
	return "$USER"
}

// envFrom is the environment the service gets: the installing shell's PATH, so it finds the same agent CLIs, and the
// config and data bases as absolute paths, since launchd and systemd do not start it in this working directory.
func envFrom(getenv func(string) string) (map[string]string, error) {
	env := map[string]string{}
	if v := getenv("PATH"); v != "" {
		env["PATH"] = v
	}
	v := getenv("POIMO_AGENT_CONFIG_DIR")
	if v == "" {
		v = getenv("COLLIE_AGENT_CONFIG_DIR")
	}
	if v != "" {
		abs, err := filepath.Abs(v)
		if err != nil {
			return nil, err
		}
		env["POIMO_AGENT_CONFIG_DIR"] = abs
	}
	// config.Resolve ignores a relative XDG_CONFIG_HOME, as the XDG spec says; pass it on only when it counts.
	if v := getenv("XDG_CONFIG_HOME"); v != "" && filepath.IsAbs(v) {
		env["XDG_CONFIG_HOME"] = v
	}
	v = getenv("POIMO_AGENT_DATA_DIR")
	if v == "" {
		v = getenv("COLLIE_AGENT_DATA_DIR")
	}
	if v != "" {
		abs, err := filepath.Abs(v)
		if err != nil {
			return nil, err
		}
		env["POIMO_AGENT_DATA_DIR"] = abs
	}
	if v := getenv("XDG_DATA_HOME"); v != "" && filepath.IsAbs(v) {
		env["XDG_DATA_HOME"] = v
	}
	return env, nil
}

// roots manages the root folders: the only places poimo-agent looks for repos and the only places a binding may
// point to. A running agent rereads config.json at every heartbeat, so a change applies without a restart.
func (a *App) roots(p config.Profile, args []string) int {
	if len(args) == 0 {
		args = []string{"list"}
	}
	s, err := p.LoadSettings()
	if err != nil {
		return a.fail(err)
	}
	switch args[0] {
	case "list":
		if len(s.RootFolders) == 0 {
			fmt.Fprintln(a.Stdout, "No root folders. Add one with `poimo-agent roots add <folder>`.")
			return exitOK
		}
		for _, r := range s.RootFolders {
			fmt.Fprintln(a.Stdout, r)
		}
		return exitOK
	case "add", "remove":
		if len(args) != 2 {
			fmt.Fprintf(a.Stderr, "usage: poimo-agent roots %s <folder>\n", args[0])
			return exitUsage
		}
		folder, err := config.ExpandPath(args[1])
		if err != nil {
			return a.fail(err)
		}
		idx := -1
		for i, r := range s.RootFolders {
			if r == folder {
				idx = i
			}
		}
		if args[0] == "add" {
			if info, err := os.Stat(folder); err != nil || !info.IsDir() {
				return a.fail(fmt.Errorf("%s is not a directory", folder))
			}
			if idx >= 0 {
				fmt.Fprintf(a.Stdout, "%s is already a root folder.\n", folder)
				return exitOK
			}
			s.RootFolders = append(s.RootFolders, folder)
		} else {
			if idx < 0 {
				return a.fail(fmt.Errorf("%s is not a root folder", folder))
			}
			s.RootFolders = append(s.RootFolders[:idx], s.RootFolders[idx+1:]...)
		}
		if err := p.SaveSettings(s); err != nil {
			return a.fail(err)
		}
		fmt.Fprintf(a.Stdout, "Root folders: %s\nA running agent picks this up within a minute and looks for repos again.\n", strings.Join(s.RootFolders, ", "))
		return exitOK
	default:
		fmt.Fprintf(a.Stderr, "poimo-agent: unknown roots command %q (add, remove or list)\n", args[0])
		return exitUsage
	}
}

// executable is the running binary's path with its symlinks resolved, "" when it cannot be told.
func (a *App) executable() string {
	if a.Executable == nil {
		return ""
	}
	exe, err := a.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe
}

// updater replaces the binary at exe with a release (POIMO_AGENT_RELEASES_URL, or COLLIE_AGENT_RELEASES_URL, points it
// at another release server).
func (a *App) updater(exe string) *selfupdate.Updater {
	if a.NewUpdater != nil {
		return a.NewUpdater(exe)
	}
	return &selfupdate.Updater{Exe: exe, Current: version.Version, GOOS: a.GOOS, GOARCH: runtime.GOARCH, ReleasesURL: a.agentEnv("RELEASES_URL")}
}

// unsupportedUpdater tells collie this agent cannot update itself.
type unsupportedUpdater string

func (u unsupportedUpdater) Support() (bool, string) { return false, string(u) }
func (u unsupportedUpdater) Install(context.Context, string) (selfupdate.Result, error) {
	return selfupdate.Result{}, &selfupdate.Error{Reason: selfupdate.ReasonReplace, Err: errors.New(string(u))}
}

// update installs a release over this binary: the latest one, or --version. A running service keeps the old code until
// it restarts (poimo-agent restart).
func (a *App) update(p config.Profile, args []string) int {
	fs := a.newFlagSet("update")
	tag := fs.String("version", "", "release tag to install, e.g. v0.16.0 (default: the latest release)")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(a.Stderr, "poimo-agent update: unexpected argument %q\n", fs.Arg(0))
		return exitUsage
	}
	exe := a.executable()
	u := a.updater(exe)
	if ok, reason := u.Support(); !ok {
		return a.fail(fmt.Errorf("cannot update %s: %s", exe, reason))
	}
	want := *tag
	if want == "" {
		latest, err := u.Latest(a.ctx())
		if err != nil {
			return a.fail(err)
		}
		want = latest
	}
	if want == version.Version {
		fmt.Fprintf(a.Stdout, "poimo-agent %s is already the installed version.\n", want)
		return exitOK
	}
	fmt.Fprintf(a.Stdout, "Updating poimo-agent %s to %s (%s)...\n", version.Version, want, exe)
	res, err := u.Install(a.ctx(), want)
	if err != nil {
		return a.fail(err)
	}
	if res.AlreadyInstalled {
		fmt.Fprintf(a.Stdout, "%s already is poimo-agent %s.\n", exe, want)
	} else {
		fmt.Fprintf(a.Stdout, "Installed poimo-agent %s to %s (the previous binary is kept as %s.prev).\n", want, exe, exe)
	}
	restart := "poimo-agent restart"
	if !p.IsDefault() {
		restart += " --profile " + p.Name
	}
	fmt.Fprintf(a.Stdout, "A running service keeps the old version until it restarts: %s\n", restart)
	return exitOK
}

// agentEnv reads one of poimo-agent's settings from the environment: POIMO_AGENT_<key>, or the COLLIE_AGENT_<key> an
// older install or service set (config.Getenv, through a.Getenv so tests can set it).
func (a *App) agentEnv(key string) string {
	if v := a.Getenv("POIMO_AGENT_" + key); v != "" {
		return v
	}
	return a.Getenv("COLLIE_AGENT_" + key)
}

// programName is the name `version` prints: collie-agent when this binary runs under its old name (the collie-agent
// link, or a file a collie-agent updater staged as .collie-agent.*), poimo-agent otherwise. An updater from before
// the rename checks that the release it downloaded says "collie-agent vX": that is how it updates to poimo-agent.
func (a *App) programName() string {
	if len(a.Argv) > 0 && strings.Contains(filepath.Base(a.Argv[0]), config.LegacyAppName) {
		return config.LegacyAppName
	}
	return config.AppName
}
