package session

import (
	"slices"
	"strings"
	"testing"
)

// G450 C1, C3: only the exact helper in its place is left out; whatever resembles it counts.
func TestWithoutHelperLeavesOutOnlyTheHelper(t *testing.T) {
	const git = "git " + helperArgs
	const sh = claudeWatcher + "/usr/bin/" + git
	root, daemon, stopper := proc{12, 10, 12, sh}, proc{13, 12, 12, "/usr/bin/" + git}, proc{14, 12, 12, sh}
	with := func(p proc, command string) proc { p.command = command; return p }
	for _, c := range []struct {
		name string
		bg   []proc
		want []int
	}{
		{"the helper", []proc{root, daemon, stopper}, nil},
		{"git found at another path", []proc{root, with(daemon, "/Library/Developer/CommandLineTools/usr/bin/"+git), stopper}, nil},
		{"git has exited", []proc{root, stopper}, nil},
		{"a command beside it", []proc{root, daemon, stopper, {20, 10, 20, "zsh -c make test"}, {21, 20, 20, "make test"}}, []int{20, 21}},
		{"a command inside it", []proc{root, daemon, stopper, {15, 12, 12, "make test"}}, []int{15}},
		{"a child of git", []proc{root, daemon, stopper, {15, 13, 12, "make test"}}, []int{13, 15}},
		{"another group", []proc{root, daemon, stopper, {15, 12, 15, sh}}, []int{15}},
		{"text that mentions it", []proc{{20, 10, 20, "/bin/zsh -c eval 'pgrep -f \"git fsmonitor--daemon run\"; sleep 60'"}}, []int{20}},
		{"text that quotes the whole helper", []proc{{20, 10, 20, "/bin/zsh -c eval '" + sh + "'"}}, []int{20}},
		{"the helper's shape run by a command", []proc{{20, 10, 20, "zsh -c x"}, {12, 20, 12, sh}, daemon, stopper}, []int{20, 12, 13, 14}},
		{"the daemon run directly", []proc{{13, 10, 13, "/usr/bin/" + git}}, []int{13}},
		{"the same shell for another command", []proc{with(root, claudeWatcher+"make test"), with(daemon, "make test"), with(stopper, claudeWatcher+"make test")}, []int{12, 13, 14}},
		{"another git command in it", []proc{root, with(daemon, "/usr/bin/git gc"), stopper}, []int{13}},
		{"git with other arguments", []proc{root, with(daemon, "/usr/bin/git -c core.safecrlf=false fsmonitor--daemon run"), stopper}, []int{13}},
		{"more after the daemon's command", []proc{with(root, sh+" && make test"), daemon, with(stopper, sh+" && make test")}, []int{12, 13, 14}},
		{"a program with git's name at its end", []proc{with(root, claudeWatcher+"/usr/bin/not"+git), with(daemon, "/usr/bin/not"+git), with(stopper, claudeWatcher+"/usr/bin/not"+git)}, []int{12, 13, 14}},
		{"another $0", []proc{with(root, strings.TrimSuffix(claudeWatcher, "sh ")+"x /usr/bin/"+git), daemon, stopper}, []int{12, 13, 14}},
		{"in a group it does not lead", []proc{{12, 10, 11, sh}, {13, 12, 11, daemon.command}, {14, 12, 11, sh}}, []int{12, 13, 14}},
		{"unreadable", []proc{with(root, ""), with(daemon, ""), with(stopper, "")}, []int{12, 13, 14}},
		{"unreadable git", []proc{root, with(daemon, ""), stopper}, []int{13}},
		{"truncated", []proc{with(root, sh[:120]), daemon, stopper}, []int{12, 13, 14}},
	} {
		if got := pidsOf(withoutHelper(c.bg, 10)); !slices.Equal(got, c.want) {
			t.Errorf("%s: left %v, want %v", c.name, got, c.want)
		}
	}
}
