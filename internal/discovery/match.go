package discovery

import (
	"sort"
	"strings"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// Candidate is a clone of a codebase's repo found on this machine.
type Candidate struct {
	Repo Repo
	// Remote is the name of the remote that matched the codebase: "origin", or another one (e.g. "upstream" of a
	// fork) when origin points elsewhere.
	Remote string
	// FormerName tells that the remote has a name the repo had before a rename on GitHub, not its current one.
	FormerName bool
}

// ViaOtherRemote tells whether the clone matched through a remote other than origin (a fork, usually).
func (c Candidate) ViaOtherRemote() bool { return c.Remote != "origin" }

// CodebaseMatch is a codebase with every clone of it found on the machine, the chosen one first.
type CodebaseMatch struct {
	CodebaseID int64
	Candidates []Candidate
}

// Chosen is the clone poimo-agent proposes for the codebase.
func (m CodebaseMatch) Chosen() Candidate { return m.Candidates[0] }

// Match finds, for each codebase with a repo_full_name, the repos whose github.com remote equals it
// (case-insensitive). A remote on another host never matches, even with the same owner/name; an ssh Host alias counts
// when ~/.ssh/config resolves it to github.com. Within a repo, origin wins over other remotes. A repo matching several
// codebases (the same repo in two projects) is a candidate of each. Repos appearing twice (same Path) count once,
// keeping the latest LastUsed.
//
// A remote that still has a name the repo had before a rename (former_repo_full_names) counts too, unless a codebase
// given here has that name now: then it is that repo's.
//
// Several clones of one codebase are ranked: the current name before a former one, a main checkout before a worktree, the most recently used first, then the
// one on its default branch, then one matched through origin before one matched through another remote; the path
// breaks ties. Codebases come out in the order given, those with no clone left out.
func Match(repos []Repo, codebases []machine.Codebase) []CodebaseMatch {
	hosts := newHostResolver()
	repos = dedupe(repos)

	// For each repo, the remote that names each owner/name: origin first, then the others in config order.
	type hit struct {
		repo   int
		remote string
	}
	byName := map[string][]hit{}
	for i, r := range repos {
		found := map[string]bool{}
		for _, rem := range orderRemotes(r.Remotes) {
			name := hosts.GitHubRepo(rem.URL)
			if name == "" || found[name] {
				continue
			}
			found[name] = true
			byName[name] = append(byName[name], hit{repo: i, remote: rem.Name})
		}
	}

	current := map[string]bool{}
	for _, c := range codebases {
		current[normalName(c.RepoFullName)] = true
	}

	var out []CodebaseMatch
	for _, c := range codebases {
		name := normalName(c.RepoFullName)
		if name == "" {
			continue
		}
		var cands []Candidate
		seen := map[int]bool{} // a clone counts once, by the current name when one of its remotes has it
		add := func(name string, former bool) {
			for _, h := range byName[name] {
				if !seen[h.repo] {
					seen[h.repo] = true
					cands = append(cands, Candidate{Repo: repos[h.repo], Remote: h.remote, FormerName: former})
				}
			}
		}
		add(name, false)
		for _, f := range c.FormerRepoFullNames {
			if f = normalName(f); !current[f] {
				add(f, true)
			}
		}
		if len(cands) == 0 {
			continue
		}
		sort.SliceStable(cands, func(i, j int) bool { return better(cands[i], cands[j]) })
		out = append(out, CodebaseMatch{CodebaseID: c.CodebaseID, Candidates: cands})
	}
	return out
}

// normalName is an owner/name as Match compares it.
func normalName(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// better tells whether clone a ranks before clone b.
func better(a, b Candidate) bool {
	if a.FormerName != b.FormerName {
		return !a.FormerName
	}
	if a.Repo.Worktree != b.Repo.Worktree {
		return !a.Repo.Worktree
	}
	if !a.Repo.LastUsed.Equal(b.Repo.LastUsed) {
		return a.Repo.LastUsed.After(b.Repo.LastUsed)
	}
	if da, db := a.Repo.onDefaultBranch(a.Remote), b.Repo.onDefaultBranch(b.Remote); da != db {
		return da
	}
	if a.ViaOtherRemote() != b.ViaOtherRemote() {
		return !a.ViaOtherRemote()
	}
	return a.Repo.Path < b.Repo.Path
}

// orderRemotes puts origin first and keeps the others in config order.
func orderRemotes(remotes []Remote) []Remote {
	out := make([]Remote, 0, len(remotes))
	for _, r := range remotes {
		if r.Name == "origin" {
			out = append(out, r)
		}
	}
	for _, r := range remotes {
		if r.Name != "origin" {
			out = append(out, r)
		}
	}
	return out
}

// dedupe keeps one repo per Path, in first-seen order, with the latest LastUsed of its copies.
func dedupe(repos []Repo) []Repo {
	idx := map[string]int{}
	out := make([]Repo, 0, len(repos))
	for _, r := range repos {
		if i, ok := idx[r.Path]; ok {
			if r.LastUsed.After(out[i].LastUsed) {
				out[i].LastUsed = r.LastUsed
			}
			continue
		}
		idx[r.Path] = len(out)
		out = append(out, r)
	}
	return out
}

// Inventory turns the matches into the inventory sent to collie: one entry per codebase, with the chosen clone and
// the others as its alternatives, in rank order.
func Inventory(matches []CodebaseMatch) []machine.InventoryRepo {
	var out []machine.InventoryRepo
	for _, m := range matches {
		if len(m.Candidates) == 0 {
			continue
		}
		c := m.Chosen()
		inv := machine.InventoryRepo{CodebaseID: m.CodebaseID, Path: c.Repo.Path, Source: c.Repo.Source, Remote: c.Remote}
		for _, alt := range m.Candidates[1:] {
			inv.Alternatives = append(inv.Alternatives, machine.InventoryClone{Path: alt.Repo.Path, Source: alt.Repo.Source, Remote: alt.Remote})
		}
		out = append(out, inv)
	}
	return out
}
