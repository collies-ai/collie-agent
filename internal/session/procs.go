package session

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ProcessGrace is how long processes left in a worktree get to exit after SIGTERM before SIGKILL; tests shorten it.
var ProcessGrace = 5 * time.Second

// stopProcessesIn ends every process whose working directory is dir or below it: what the agent started and that
// outlived it outside its process group (`nohup … &`, setsid, a dev server that daemonizes), which the stop of the
// group never reaches and which would keep running in a deleted folder. SIGTERM first, SIGKILL after ProcessGrace.
// Returns how many it found.
func stopProcessesIn(ctx context.Context, dir string) int {
	pids := processesIn(ctx, dir)
	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	deadline := time.Now().Add(ProcessGrace)
	for len(alive(pids)) > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	for _, pid := range alive(pids) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	return len(pids)
}

func alive(pids []int) []int {
	var out []int
	for _, pid := range pids {
		if syscall.Kill(pid, 0) == nil {
			out = append(out, pid)
		}
	}
	return out
}

// processesIn is ProcessesIn, best effort.
func processesIn(ctx context.Context, dir string) []int {
	pids, _ := ProcessesIn(ctx, dir)
	return pids
}

// ProcessesIn returns the processes (other than this one) whose working directory is dir or below it: from /proc on
// Linux, from lsof elsewhere (macOS). An unreadable process is skipped (another user's); it is an error when none could
// be read, so that nobody takes that for none being there.
func ProcessesIn(ctx context.Context, dir string) ([]int, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	read := false
	inside := func(cwd string) bool {
		cwd = filepath.Clean(strings.TrimSuffix(cwd, " (deleted)"))
		return cwd == root || strings.HasPrefix(cwd, root+string(filepath.Separator))
	}
	self := os.Getpid()
	seen := map[int]bool{}
	var out []int
	add := func(pid int, cwd string) {
		read = true
		if pid > 0 && pid != self && !seen[pid] && inside(cwd) {
			seen[pid] = true
			out = append(out, pid)
		}
	}
	if runtime.GOOS == "linux" {
		entries, _ := os.ReadDir("/proc")
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil {
				continue
			}
			if cwd, err := os.Readlink(filepath.Join("/proc", e.Name(), "cwd")); err == nil {
				add(pid, cwd)
			}
		}
		if !read {
			return nil, errNoProcesses
		}
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// -F pn: a "p<pid>" line per process, then "n<path>" for its cwd. lsof exits 1 when some process could not be
	// read, with the rest of the list still printed.
	b, _ := exec.CommandContext(ctx, "lsof", "-n", "-P", "-w", "-d", "cwd", "-F", "pn").Output()
	pid := 0
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case strings.HasPrefix(line, "p"):
			pid, _ = strconv.Atoi(line[1:])
		case strings.HasPrefix(line, "n"):
			add(pid, line[1:])
		}
	}
	if !read || ctx.Err() != nil {
		return out, errNoProcesses
	}
	return out, nil
}

var errNoProcesses = errors.New("cannot tell which processes are running")

// proc is one row of the process table; command is its command line, only from withCommandLines.
type proc struct {
	pid, ppid, pgid int
	command         string
}

// processPoll is how often a processChecker looks while what it waits for has not started.
const processPoll = 50 * time.Millisecond

// withCommandLines fills in the command lines of procs: from /proc on Linux, from ps elsewhere (macOS). One that cannot
// be read stays "".
func withCommandLines(ctx context.Context, procs []proc) []proc {
	if len(procs) == 0 {
		return nil
	}
	lines := map[int]string{}
	if runtime.GOOS == "linux" {
		for _, p := range procs {
			b, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(p.pid), "cmdline"))
			lines[p.pid] = strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
		}
	} else {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		b, _ := exec.CommandContext(ctx, "ps", "-A", "-ww", "-o", "pid=,command=").Output()
		for _, line := range strings.Split(string(b), "\n") {
			id, command, _ := strings.Cut(strings.TrimSpace(line), " ")
			if pid, err := strconv.Atoi(id); err == nil {
				lines[pid] = strings.TrimSpace(command)
			}
		}
	}
	out := make([]proc, len(procs))
	for i, p := range procs {
		p.command = lines[p.pid]
		out[i] = p
	}
	return out
}

// processTable lists the machine's processes with their parent and process group: from /proc on Linux, from ps
// elsewhere (macOS). Best effort: an unreadable process is skipped, and a failed listing is empty.
func processTable(ctx context.Context) []proc {
	if runtime.GOOS == "linux" {
		entries, _ := os.ReadDir("/proc")
		var out []proc
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil {
				continue
			}
			b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
			if err != nil {
				continue
			}
			// pid (comm) state ppid pgrp ...: comm may hold spaces and parentheses, so read after the last ')'.
			s := string(b)
			i := strings.LastIndexByte(s, ')')
			if i < 0 {
				continue
			}
			f := strings.Fields(s[i+1:])
			if len(f) < 3 || f[0] == "Z" || f[0] == "X" { // a zombie or dead process runs nothing
				continue
			}
			ppid, err1 := strconv.Atoi(f[1])
			pgid, err2 := strconv.Atoi(f[2])
			if err1 == nil && err2 == nil {
				out = append(out, proc{pid: pid, ppid: ppid, pgid: pgid})
			}
		}
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=,pgid=,stat=").Output()
	if err != nil {
		return nil
	}
	var out []proc
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || strings.HasPrefix(f[3], "Z") {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		pgid, err3 := strconv.Atoi(f[2])
		if err1 == nil && err2 == nil && err3 == nil {
			out = append(out, proc{pid: pid, ppid: ppid, pgid: pgid})
		}
	}
	return out
}

// descendantsOf returns root's descendants in table (children before grandchildren), not root itself.
func descendantsOf(table []proc, root int) []proc {
	children := map[int][]proc{}
	for _, p := range table {
		if p.pid != p.ppid {
			children[p.ppid] = append(children[p.ppid], p)
		}
	}
	var out []proc
	seen := map[int]bool{root: true}
	queue := []int{root}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		for _, c := range children[next] {
			if !seen[c.pid] {
				seen[c.pid] = true
				out = append(out, c)
				queue = append(queue, c.pid)
			}
		}
	}
	return out
}

// backgroundOf returns the agent's descendants that left its process group: the background commands it started, and
// Claude Code's own helper (withoutHelper). Claude Code runs a run_in_background Bash in a session of its own (setsid),
// while its stdio MCP servers stay in its group. A foreground Bash may have a group of its own too (Claude Code 2.1.355
// on Linux), so the list only tells background commands once the agent's turn has stopped. A command that daemonizes
// (double fork, reparented to init) is not seen.
func backgroundOf(table []proc, agent int) []proc {
	var out []proc
	for _, p := range descendantsOf(table, agent) {
		if p.pgid != agent {
			out = append(out, p)
		}
	}
	return out
}

// claudeWatcher is how the command line of Claude Code's git helper starts, byte for byte (2.1.352 to 2.1.355): the
// shell it runs `git ... fsmonitor--daemon run` under on macOS, to watch the repo's files, up to the shell's $0. The
// shell forks a second one, with the same command line, that ends the group once Claude Code closes its pipe.
const claudeWatcher = `/bin/sh -c exec 3<&0; "$@" & watcher=$!; (read -r _ <&3; kill 0) & stopper=$!; wait $watcher; kill $stopper sh `

// fsmonitorDaemon is git's command for that daemon.
const fsmonitorDaemon = "fsmonitor--daemon"

// withoutHelper leaves Claude Code's git helper out of bg, the agent's background processes with their command lines:
// Claude Code runs it by itself, so it is no work the agent waits for. The match is exact on purpose, since a command
// taken for the helper would have its session ended while it works: the known shell, a direct child of the agent that
// leads its group, and its childless children in that group that are the same shell or the git it was given. Anything
// else stays, a command line that is empty or cut short included.
func withoutHelper(bg []proc, agent int) []proc {
	children := map[int][]proc{}
	for _, p := range bg {
		children[p.ppid] = append(children[p.ppid], p)
	}
	helper := map[int]bool{}
	for _, sh := range children[agent] {
		given, ok := strings.CutPrefix(sh.command, claudeWatcher)
		args, isDaemon := daemonArgs(given)
		if !ok || !isDaemon || sh.pgid != sh.pid {
			continue
		}
		helper[sh.pid] = true
		for _, c := range children[sh.pid] {
			// git may show another path than it was given: macOS's /usr/bin/git starts the one of the developer tools.
			cArgs, isGit := daemonArgs(c.command)
			if c.pgid == sh.pid && len(children[c.pid]) == 0 && (c.command == sh.command || isGit && cArgs == args) {
				helper[c.pid] = true
			}
		}
	}
	var out []proc
	for _, p := range bg {
		if !helper[p.pid] {
			out = append(out, p)
		}
	}
	return out
}

// daemonArgs returns the arguments of a command line that is git (at a path without spaces) running its fsmonitor
// daemon in the foreground, and whether it is one.
func daemonArgs(command string) (string, bool) {
	bin, args, _ := strings.Cut(command, " ")
	return args, filepath.Base(bin) == "git" && strings.HasSuffix(" "+args, " "+fsmonitorDaemon+" run")
}

// stopTree ends the processes of a tree collected before the agent was stopped (they reparent once it dies): SIGTERM
// to each process group they lead or share (never poimo-agent's own) and to each pid, SIGKILL after grace to the
// survivors.
func stopTree(procs []proc, grace time.Duration) {
	if len(procs) == 0 {
		return
	}
	self := syscall.Getpgrp()
	groups := map[int]bool{}
	pids := make([]int, 0, len(procs))
	for _, p := range procs {
		pids = append(pids, p.pid)
		if p.pgid > 1 && p.pgid != self {
			groups[p.pgid] = true
		}
	}
	signal := func(sig syscall.Signal) {
		for g := range groups {
			_ = syscall.Kill(-g, sig)
		}
		for _, pid := range alive(pids) {
			_ = syscall.Kill(pid, sig)
		}
	}
	signal(syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for len(alive(pids)) > 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if len(alive(pids)) > 0 {
		signal(syscall.SIGKILL)
	}
}
