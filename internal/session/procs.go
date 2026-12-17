package session

import (
	"context"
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

// processesIn returns the processes (other than this one) whose working directory is dir or below it: from /proc on
// Linux, from lsof elsewhere (macOS). Best effort: an unreadable process is skipped.
func processesIn(ctx context.Context, dir string) []int {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil
	}
	inside := func(cwd string) bool {
		cwd = filepath.Clean(strings.TrimSuffix(cwd, " (deleted)"))
		return cwd == root || strings.HasPrefix(cwd, root+string(filepath.Separator))
	}
	self := os.Getpid()
	seen := map[int]bool{}
	var out []int
	add := func(pid int, cwd string) {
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
		return out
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
	return out
}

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

// backgroundOf returns the agent's descendants that left its process group: the background commands it started.
// Claude Code runs a run_in_background Bash in a session of its own (setsid), while what it runs in the foreground and
// its stdio MCP servers stay in its group. A command that daemonizes (double fork, reparented to init) is not seen.
func backgroundOf(table []proc, agent int) []proc {
	var out []proc
	for _, p := range descendantsOf(table, agent) {
		if p.pgid != agent {
			out = append(out, p)
		}
	}
	return out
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
