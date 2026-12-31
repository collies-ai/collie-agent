package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/session"
	"github.com/collies-ai/collie-agent/internal/version"
)

// askPoimoTimeout is how long poimo gets to say which uses this machine has.
const askPoimoTimeout = 30 * time.Second

// clonesClean removes poimo-agent's own clones that no use needs and that hold nothing that is only there. It lists them
// all first, with the reason for each, and removes only after a yes. When it cannot tell, it keeps.
func (a *App) clonesClean(p config.Profile, args []string) int {
	fl := a.newFlagSet("clones clean")
	yes := fl.Bool("yes", false, "remove them without asking")
	if err := fl.Parse(args); err != nil {
		return exitUsage
	}
	if fl.NArg() > 0 {
		fmt.Fprintln(a.Stderr, clonesUsage)
		return exitUsage
	}
	creds, err := p.LoadCredentials()
	if errors.Is(err, config.ErrNotPaired) {
		return a.fail(errors.New("not paired, so poimo cannot say which clones are in use. Nothing was deleted"))
	}
	if err != nil {
		return a.fail(err)
	}
	client := machine.NewClient(creds.Server, creds.MachineToken, "poimo-agent/"+version.Version)
	store := &clones.Store{Dir: p.ReposDir}
	all, err := store.List()
	if err != nil {
		return a.fail(err)
	}
	if len(all) == 0 {
		fmt.Fprintf(a.Stdout, "poimo-agent has no clones of its own in %s.\n", p.ReposDir)
		return exitOK
	}

	ctx := a.Context
	uses, err := askUses(ctx, client, p)
	if err != nil {
		return a.fail(fmt.Errorf("could not find out which clones are in use, so nothing was deleted: %w", err))
	}
	var remove []clones.Clone
	kept := ""
	for _, c := range all {
		if why := keepClone(ctx, p, uses, all, c); why != "" {
			kept += fmt.Sprintf("  %s: %s\n    %s\n", printable(c.Repo), printable(why), printable(c.Dir))
			continue
		}
		if len(remove) == 0 {
			fmt.Fprintln(a.Stdout, "To remove:")
		}
		remove = append(remove, c)
		fmt.Fprintf(a.Stdout, "  %s (%s): no use needs it, and all its work is on GitHub\n    %s\n", printable(c.Repo), size(c.Dir), printable(c.Dir))
	}
	if kept != "" {
		fmt.Fprintf(a.Stdout, "To keep:\n%s", kept)
	}
	if ctx.Err() != nil {
		return a.fail(ctx.Err())
	}
	if len(remove) == 0 {
		fmt.Fprintln(a.Stdout, "There is nothing to remove.")
		return exitOK
	}
	if !*yes {
		if a.IsTerminal == nil || !a.IsTerminal() || a.Stdin == nil {
			fmt.Fprintln(a.Stderr, "poimo-agent: nothing was deleted: there is no terminal to ask on. Add --yes to remove them.")
			return exitUsage
		}
		fmt.Fprintf(a.Stdout, "Remove %s? This cannot be undone. [y/N] ", count(len(remove), "clone"))
		line, _ := bufio.NewReader(a.Stdin).ReadString('\n')
		if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
			fmt.Fprintln(a.Stdout, "Nothing was deleted.")
			return exitOK
		}
	}

	code := exitOK
	for _, c := range remove {
		// Everything again, now that no session can start in it: the person may have taken a while to answer.
		why, err := store.Remove(ctx, c, func() string {
			uses, err := askUses(ctx, client, p)
			if err != nil {
				return fmt.Sprintf("could not find out if it is still not in use (%v)", err)
			}
			return keepClone(ctx, p, uses, all, c)
		})
		switch {
		case err != nil:
			fmt.Fprintf(a.Stderr, "poimo-agent: could not remove %s: %v\n", printable(c.Repo), err)
			code = exitError
		case why != "":
			fmt.Fprintf(a.Stdout, "Kept %s: %s\n", printable(c.Repo), printable(why))
		default:
			fmt.Fprintf(a.Stdout, "Removed %s.\n", printable(c.Repo))
		}
	}
	return code
}

// cloneUses is what may need a clone: the uses poimo has for this machine now, as config.json changes them.
type cloneUses struct {
	bindings  []machine.Binding
	resolved  []bindings.Binding
	codebases []machine.Codebase
}

func askUses(ctx context.Context, client *machine.Client, p config.Profile) (*cloneUses, error) {
	ctx, cancel := context.WithTimeout(ctx, askPoimoTimeout)
	defer cancel()
	settings, err := p.LoadSettings()
	if err != nil {
		return nil, err
	}
	u := &cloneUses{}
	if u.bindings, err = client.Bindings(ctx); err != nil {
		return nil, err
	}
	if u.codebases, err = client.Codebases(ctx); err != nil {
		return nil, err
	}
	if u.bindings == nil || u.codebases == nil {
		// An empty body or a null, not the [] of a machine with no uses: taking it for none would remove a clone in use.
		return nil, errors.New("poimo's answer has no list")
	}
	u.resolved = bindings.Resolve(u.bindings, settings, bindings.Allowed{})
	return u, nil
}

// need is the use that needs c, "" for none. all are the clones there are.
//
// A managed use counts whatever config.json says of it: the agent keeps a clone for each one. It counts too when its
// repository was renamed on GitHub and the clone still has the old name.
func (u *cloneUses) need(c clones.Clone, all []clones.Clone) string {
	named := func(repo string) bool { return strings.EqualFold(repo, c.Repo) }
	has := func(repo string) bool {
		for _, o := range all {
			if strings.EqualFold(o.Repo, repo) {
				return true
			}
		}
		return false
	}
	for i, b := range u.bindings {
		needs := bindings.Inside(u.resolved[i].Folder, c.Dir)
		if b.FolderSource == machine.FolderManaged {
			needs = needs || named(b.RepoFullName)
			for _, cb := range u.codebases {
				if cb.CodebaseID != b.CodebaseID {
					continue
				}
				needs = needs || named(cb.RepoFullName)
				for _, former := range cb.FormerRepoFullNames {
					needs = needs || named(former) && !has(cb.RepoFullName)
				}
			}
		}
		if needs {
			return fmt.Sprintf("%s/%s (%s)", b.Project, b.Codebase, b.Purpose)
		}
	}
	return ""
}

// keepClone is why c stays, "" when it can go.
func keepClone(ctx context.Context, p config.Profile, uses *cloneUses, all []clones.Clone, c clones.Clone) string {
	if use := uses.need(c, all); use != "" {
		return "a use in poimo needs it, " + use
	}
	switch name, err := session.RecordIn(filepath.Join(p.Dir, "sessions"), c.Dir); {
	case err != nil:
		return "could not read which sessions use it"
	case name != "":
		return "a session uses it, " + name
	}
	switch pids, err := session.ProcessesIn(ctx, c.Dir); {
	case err != nil:
		return "could not check which processes are running in it"
	case len(pids) > 0:
		return fmt.Sprintf("a process is running in it (pid %d)", pids[0])
	}
	return clones.Unsaved(ctx, c.Dir)
}

// size is about how much disk a folder takes.
func size(dir string) string {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	if n < 1e6 {
		return "under 1 MB"
	}
	if n < 1e9 {
		return fmt.Sprintf("%d MB", n/1e6)
	}
	return fmt.Sprintf("%.1f GB", float64(n)/1e9)
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}
