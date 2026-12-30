package cli

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/collies-ai/collie-agent/internal/agent"
	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/config"
)

// ssoLinkLife is how long GitHub's link to authorize a login for an organization works.
const ssoLinkLife = time.Hour

const clonesUsage = "usage: poimo-agent clones [list] | clones on [owner ...] | clones off"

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
	fmt.Fprintf(a.Stdout, "Repository access: %s\n", &setting)
	if setting.Enabled() {
		fmt.Fprintln(a.Stdout, "poimo-agent uses this machine's GitHub login to check which of the repositories poimo shares with it can be read and pushed to.")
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
	case clones.ReasonNetwork:
		return "GitHub could not be reached. Check this machine's connection; it is tried again on its own."
	case clones.ReasonTimeout:
		return "GitHub, git or gh took too long to answer; it is tried again on its own."
	}
	return "GitHub or git gave an answer poimo-agent cannot use; it is tried again on its own."
}
