package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/collies-ai/collie-agent/internal/agent"
	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// ssoLinkLife is how long GitHub's link to authorize a login for an organization works.
const ssoLinkLife = time.Hour

const clonesUsage = "usage: poimo-agent clones [list] | clones on [owner ...] | clones off | clones clean [--yes]"

// clones shows or changes clone_repos: whether poimo-agent may use this machine's GitHub login on the repositories poimo
// shares with it. A running agent rereads config.json at every heartbeat, so a change applies without a restart.
func (a *App) clones(p config.Profile, args []string) int {
	if len(args) == 0 {
		args = []string{"list"}
	}
	var setting config.CloneRepos
	switch cmd, rest := args[0], args[1:]; {
	case cmd == "list" && len(rest) == 0:
		return a.clonesList(p)
	case cmd == "clean":
		return a.clonesClean(p, rest)
	case cmd == "off" && len(rest) == 0:
	case cmd == "on" && len(rest) == 0:
		setting.All = true
	case cmd == "on":
		var err error
		if setting, err = config.CloneOwners(rest); err != nil {
			fmt.Fprintln(a.Stderr, "poimo-agent:", err)
			return exitUsage
		}
	default:
		fmt.Fprintln(a.Stderr, clonesUsage)
		return exitUsage
	}
	s, err := p.LoadSettings()
	if err != nil {
		return a.fail(err)
	}
	s.CloneRepos = &setting
	if err := p.SaveSettings(s); err != nil {
		return a.fail(err)
	}
	if err := forgetPairCloning(p); err != nil {
		return a.fail(err)
	}
	fmt.Fprintf(a.Stdout, "Repository access: %s\n", &setting)
	if setting.Enabled() {
		fmt.Fprintln(a.Stdout, "poimo-agent uses this machine's GitHub login to check which of the repositories poimo shares with it can be read and pushed to.")
		fmt.Fprintf(a.Stdout, "It clones the ones you start in poimo without a folder of yours into %s.\n", p.ReposDir)
	} else {
		fmt.Fprintln(a.Stdout, "No new session starts in the clones poimo-agent already has. They are not deleted: `poimo-agent clones clean` removes the ones no use needs.")
	}
	fmt.Fprintln(a.Stdout, "A running agent picks this up within a minute; `poimo-agent clones` shows what it finds.")
	return exitOK
}

func (a *App) clonesList(p config.Profile) int {
	s, err := p.LoadSettings()
	if err != nil {
		return a.fail(err)
	}
	w := a.Stdout
	fmt.Fprintf(w, "Repository access: %s\n", s.CloneRepos)
	if !s.CloneRepos.Enabled() {
		fmt.Fprintln(w, "Turn it on with `poimo-agent clones on`, or only for some GitHub owners with `poimo-agent clones on <owner> ...`.")
	}
	st, err := p.LoadState()
	if err != nil {
		return a.fail(err)
	}
	for _, c := range st.Clones {
		fmt.Fprintf(w, "\n%s\n", cloneLine(c))
		if c.State != machine.CloneReady {
			if why := cloneHelp(c); why != "" {
				fmt.Fprintf(w, "  %s\n", why)
			}
		}
	}
	if len(st.Clones) > 0 {
		fmt.Fprintln(w)
	}
	running := agent.IsLocked(p)
	switch {
	case !running && len(st.RepoAccess) == 0:
		fmt.Fprintln(w, "The agent is not running, so no repository was checked.")
	case !running:
		fmt.Fprintln(w, "The agent is not running: this is what it last found.")
	case len(st.RepoAccess) == 0:
		fmt.Fprintln(w, "No shared repository was checked yet.")
	}
	for _, r := range st.RepoAccess {
		fmt.Fprintf(w, "\n%s: read %s, push %s (%s ago)\n", printable(r.Repo), r.Read, r.Push, time.Since(r.CheckedAt).Round(time.Second))
		if why := accessHelp(r.Reason); why != "" {
			fmt.Fprintf(w, "  %s\n", why)
		}
		if r.SSOLink != "" && time.Since(r.CheckedAt) < ssoLinkLife {
			fmt.Fprintf(w, "  Authorize it here (the link works for one hour): %s\n", printable(r.SSOLink))
		}
	}
	return exitOK
}

// cloneLine is one of poimo-agent's own clones in a line.
func cloneLine(c config.CloneState) string {
	line := "Clone of " + printable(c.Repo) + ": " + c.State
	switch {
	case c.State == machine.CloneReady:
		line += " in " + printable(c.Folder)
	case c.Reason != "":
		line += " (" + c.Reason + ")"
	}
	return line
}

// cloneHelp is what to do about a clone that is not ready, "" for nothing.
func cloneHelp(c config.CloneState) string {
	if c.State == machine.CloneCloning {
		if c.Reason == "" {
			return ""
		}
		return "The last try was cut short. poimo-agent tries again on its own."
	}
	why := ""
	switch c.Reason {
	case clones.ReasonOwnerNotAllowed:
		why = "Its owner is not in clone_repos (poimo-agent clones on <owner> ...)."
	case clones.ReasonNetwork:
		why = "GitHub could not be reached. Check this machine's connection."
	case clones.ReasonTimeout:
		why = "GitHub, git or gh took too long to answer."
	case clones.ReasonOther:
		why = "git could not clone it, or it has no commits yet, or a url.*.insteadOf in this machine's git config sends its address elsewhere."
	default:
		why = accessHelp(c.Reason)
	}
	return why + " Then try again in poimo: this one is not repeated on its own."
}

// tellCloning says, before a pairing is approved, what it lets poimo-agent do with this machine's GitHub login.
func (a *App) tellCloning(p config.Profile, flag *config.CloneRepos) error {
	s, err := p.LoadSettings()
	if err != nil {
		return err
	}
	setting := cloning(s, flag)
	if !setting.Enabled() {
		fmt.Fprintf(a.Stdout, "poimo-agent will not clone repositories on this machine: it is off. `poimo-agent clones on` turns it on.\n\n")
		return nil
	}
	fmt.Fprintf(a.Stdout, "Once paired, poimo-agent clones the repositories%s that you start in poimo, with this machine's GitHub login, into\n\n    %s\n\n"+
		"It asks nothing else here. To pair without it, stop and run `poimo-agent pair --clone off`. To turn it off later: `poimo-agent clones off`.\n\n", ofOwners(setting), p.ReposDir)
	return nil
}

// tellNoFolder ends a pairing that found no folder to work in, with cloning on: none is needed.
func (a *App) tellNoFolder(setting *config.CloneRepos) {
	fmt.Fprintf(a.Stdout, "No folder is needed: poimo-agent makes its own clones of the repositories%s once you say yes in poimo.\n", ofOwners(setting))
}

// ofOwners names the owners cloning is limited to, "" when it is on for all.
func ofOwners(setting *config.CloneRepos) string {
	if setting.All {
		return ""
	}
	return " of " + strings.Join(setting.Owners, ", ")
}

// cloning is what clone_repos is after a pairing: the flag, what config.json has, or on. Pairing is the owner's yes, so
// this is the one place that turns it on without being named.
func cloning(s *config.Settings, flag *config.CloneRepos) *config.CloneRepos {
	switch {
	case flag != nil:
		return flag
	case s.CloneRepos != nil:
		return s.CloneRepos
	}
	return &config.CloneRepos{All: true}
}

// forgetPairCloning drops what an interrupted `pair --clone` said: the person has just said something newer. The request
// of a `pair` that is running is left alone: that one saves its answer when it ends.
func forgetPairCloning(p config.Profile) error {
	r, err := p.LoadPendingPairing()
	if err != nil || r == nil || r.CloneRepos == nil {
		return nil // one that cannot be read is of no use to `pair` either
	}
	f, err := os.OpenFile(p.PairLockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close() // releases the lock
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil
		}
		return err
	}
	if r, err = p.LoadPendingPairing(); err != nil || r == nil {
		return nil
	}
	r.CloneRepos = nil
	return p.SavePendingPairing(r)
}

// saveCloning writes clone_repos after a pairing, only when the flag set it or config.json has none.
func saveCloning(p config.Profile, flag *config.CloneRepos) error {
	s, err := p.LoadSettings()
	if err != nil {
		return err
	}
	if flag == nil && s.CloneRepos != nil {
		return nil
	}
	s.CloneRepos = cloning(s, flag)
	return p.SaveSettings(s)
}

// statusClones lists poimo-agent's own clones, and the repo_setup entries a rename on GitHub left behind.
func (a *App) statusClones(w io.Writer, p config.Profile, st *config.State) {
	s, err := p.LoadSettings()
	if err != nil {
		return // status says so already
	}
	fmt.Fprintf(w, "Cloning:     %s\n", s.CloneRepos)
	if st == nil {
		return
	}
	for _, c := range st.Clones {
		fmt.Fprintf(w, "Clone:       %s\n", strings.TrimPrefix(cloneLine(c), "Clone of "))
		if c.State == machine.CloneFailed {
			fmt.Fprintf(w, "             fix: %s\n", cloneHelp(c))
		}
		if old := staleRepoSetup(s, c); old != "" {
			fmt.Fprintf(w, "             repo_setup has %s, its name before it was renamed on GitHub: its setup command does not run until you change that to %s\n", printable(old), printable(c.Repo))
		}
	}
}

// staleRepoSetup is the repo_setup entry with an earlier name of a cloned repository, "" for none. It is never taken for
// the new name: someone else may have the old one by now.
func staleRepoSetup(s *config.Settings, c config.CloneState) string {
	if s.RepoSetup.For(c.Repo) {
		return ""
	}
	for _, old := range c.Former {
		if s.RepoSetup.For(old) {
			return old
		}
	}
	return ""
}

// printable is text from outside without the characters that could drive the terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}

// accessHelp is what a reason means and what to do about it, "" for none.
func accessHelp(reason string) string {
	const service = " It has to work from the poimo-agent service, not only in your terminal: a login kept in a locked desktop keyring does not."
	switch reason {
	case "":
		return ""
	case clones.ReasonOff:
		return "Not checked: repository access is off (poimo-agent clones on)."
	case clones.ReasonOwnerNotAllowed:
		return "Not checked: its owner is not in clone_repos (poimo-agent clones on <owner> ...)."
	case clones.ReasonNoGh:
		return "The GitHub CLI was not found. Install it (https://cli.github.com), run `gh auth login`, then `poimo-agent service install` from a shell where `gh` works." + service
	case clones.ReasonNoGhLogin:
		return "gh gave no login that GitHub accepts. Run `gh auth login`." + service
	case clones.ReasonNoAccess:
		return "GitHub says it does not exist, or this login cannot see it. Check the name and ask its owner for access."
	case clones.ReasonReadOnly:
		return "This login can read it but not push to it. Ask its owner for write access."
	case clones.ReasonArchived:
		return "It is archived on GitHub, so nobody can push to it."
	case clones.ReasonSSORequired:
		return "Its organization wants this login authorized for single sign-on."
	case clones.ReasonNoDisk:
		return "This machine's disk is full. Free some space (`poimo-agent clones clean` removes the clones no use needs)."
	case clones.ReasonInterrupted:
		return "It was stopped before it finished."
	case clones.ReasonNetwork:
		return "GitHub could not be reached. Check this machine's connection; it is tried again on its own."
	case clones.ReasonTimeout:
		return "GitHub, git or gh took too long to answer; it is tried again on its own."
	}
	return "GitHub or git gave an answer poimo-agent cannot use; it is tried again on its own."
}
