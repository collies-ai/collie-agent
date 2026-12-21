package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
	"github.com/collies-ai/collie-agent/internal/transcript"
	"github.com/collies-ai/collie-agent/internal/version"
)

// TranscriptURLEnv is the variable a gateway exports when it launches an agent session whose transcript poimo may
// show: the dispatch's {{transcript_url}}. `ship` reads its URL from it by default, and `ship --hook` does nothing
// without it.
const TranscriptURLEnv = "POIMO_TRANSCRIPT_URL"

// ClaudeHookSettings is the Claude Code settings snippet that installs `ship --hook` as a SessionStart hook.
const ClaudeHookSettings = `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"poimo-agent ship --hook"}]}]}}`

const (
	// shipCloseTimeout is how long a stopping ship tries to send what is left.
	shipCloseTimeout = 10 * time.Second
	// maxAncestors bounds the walk up the process tree looking for claude.
	maxAncestors = 32
)

// shipWatchEvery is how often ship checks the agent's PID and the transcript's growth (tests shorten it).
var shipWatchEvery = time.Second

// Files in a ship directory (<config base>/poimo-agent/ship/<sha256(url)[:16]>), next to the outbox.
const (
	shipLockFile   = "lock"   // held by the one ship of that URL
	shipPathFile   = "path"   // the transcript the holder follows; a later invocation writes a new one (Claude's clear)
	shipOutboxName = "outbox" // the transcript.Shipper's outbox
)

// Process is one process of the process table, as `ship --hook` reads it walking up from itself.
type Process struct {
	PPID int
	// Name is the command name (comm), Args the command line when it can be read.
	Name string
	Args []string
}

// ship follows an agent's transcript file and posts it to a transcript URL. It needs no pairing, no profile and no
// daemon: the URL is the credential.
func (a *App) ship(args []string) int {
	fs := a.newFlagSet("ship")
	rawURL := fs.String("url", "", "transcript URL to post to (default $"+TranscriptURLEnv+")")
	file := fs.String("file", "", "the agent's transcript file (Claude Code's transcript_path, Codex's rollout)")
	agentName := fs.String("agent", "claude", "transcript format: claude or codex")
	pid := fs.Int("pid", 0, "stop when this process (the agent) exits")
	idle := fs.Duration("idle", 30*time.Minute, "stop after this long with no growth in the transcript")
	fromEnd := fs.Bool("from-end", false, "ship only what is added from now on (a resumed session), unless an earlier ship of the URL left its outbox")
	hook := fs.Bool("hook", false, "run as a Claude Code SessionStart hook: read its JSON on stdin and start ship in the background")
	printHook := fs.Bool("print-hook", false, "print the Claude Code settings that install the hook")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	switch {
	case *printHook:
		fmt.Fprintln(a.Stdout, ClaudeHookSettings)
		return exitOK
	case *hook:
		return a.shipHook()
	}
	if *rawURL == "" {
		*rawURL = a.Getenv(TranscriptURLEnv)
	}
	var newAdapter func() transcript.Adapter
	switch *agentName {
	case "claude":
		newAdapter = transcript.NewClaude
	case "codex":
		newAdapter = transcript.NewCodex
	default:
		fmt.Fprintf(a.Stderr, "poimo-agent ship: --agent must be claude or codex, not %q\n", *agentName)
		return exitUsage
	}
	if *rawURL == "" || *file == "" {
		fmt.Fprintln(a.Stderr, "poimo-agent ship: needs --file and --url (or $"+TranscriptURLEnv+")")
		return exitUsage
	}
	u, err := url.Parse(*rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		// Never echo the URL: it is the credential.
		fmt.Fprintln(a.Stderr, "poimo-agent ship: the transcript URL is not an http(s) URL")
		return exitUsage
	}
	transcriptPath, err := filepath.Abs(*file)
	if err != nil {
		return a.fail(err)
	}

	base, err := config.BaseDir()
	if err != nil {
		return a.fail(err)
	}
	dir := filepath.Join(base, config.AppName, "ship", shipKey(*rawURL))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return a.fail(err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, shipLockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return a.fail(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			// Another ship already follows this URL's session. Hand it this transcript: after Claude's clear the session
			// goes on in a new file, and the holder moves to it.
			if err := writeFileAtomic(filepath.Join(dir, shipPathFile), []byte(transcriptPath)); err != nil {
				return a.fail(err)
			}
			return exitOK
		}
		return a.fail(err)
	}
	pathFile := filepath.Join(dir, shipPathFile)
	if err := writeFileAtomic(pathFile, []byte(transcriptPath)); err != nil {
		return a.fail(err)
	}

	logger := log.New(a.Stderr, "poimo-agent ship: ", log.LstdFlags)
	outbox := filepath.Join(dir, shipOutboxName)
	lifecycle := transcript.Started
	var from int64
	if _, err := os.Stat(filepath.Join(outbox, transcript.StateFile)); err == nil {
		lifecycle = transcript.Resumed // an earlier ship of this URL stopped before it shipped everything
	} else if *fromEnd {
		if fi, err := os.Stat(transcriptPath); err == nil {
			from = fi.Size()
		}
	}
	locate := func() string {
		if b, err := os.ReadFile(pathFile); err == nil && len(bytes.TrimSpace(b)) > 0 {
			return string(bytes.TrimSpace(b))
		}
		return transcriptPath
	}
	secrets := []string{*rawURL}
	if i := strings.LastIndex(u.Path, "/"); i >= 0 {
		secrets = append(secrets, u.Path[i+1:])
	}
	s := &transcript.Shipper{
		Dir: outbox, Locate: locate, Relocate: true, From: from,
		NewAdapter: newAdapter,
		Redactor:   transcript.NewRedactor(secrets...),
		API:        &machine.TranscriptURL{URL: *rawURL, UserAgent: "poimo-agent/" + version.Version},
		Logf:       logger.Printf,
	}
	s.Start(lifecycle)

	ctx := a.ctx()
	tick := time.NewTicker(shipWatchEvery)
	defer tick.Stop()
	var lastSize int64 = -1
	lastGrowth := time.Now()
	reason := ""
	for reason == "" {
		select {
		case <-ctx.Done():
			reason = "stopped by a signal"
		case <-s.Done():
			reason = "collie takes no more of this transcript"
		case <-tick.C:
			if *pid > 0 && !processAlive(*pid) {
				reason = fmt.Sprintf("the agent (pid %d) exited", *pid)
				break
			}
			if fi, err := os.Stat(locate()); err == nil && fi.Size() != lastSize {
				lastSize, lastGrowth = fi.Size(), time.Now()
			}
			if time.Since(lastGrowth) >= *idle {
				reason = fmt.Sprintf("the transcript did not grow for %s", *idle)
			}
		}
	}
	logger.Printf("stopping: %s", reason)
	if s.Close(transcript.Finished, shipCloseTimeout) {
		logger.Printf("some batches could not be sent; a later ship with the same URL sends them")
		return exitOK
	}
	if _, err := os.Stat(outbox); errors.Is(err, os.ErrNotExist) {
		// Everything is shipped (or collie took no more): nothing of this URL is left to resume.
		_ = os.RemoveAll(dir)
	}
	return exitOK
}

// shipHook is `ship --hook`, Claude Code's SessionStart hook. Without $POIMO_TRANSCRIPT_URL it does nothing. With it,
// it starts `ship` detached for the hook's transcript_path, watching the claude process it runs under, and returns at
// once. It never prints to stdout: a SessionStart hook's output goes into the agent's context.
func (a *App) shipHook() int {
	if a.Getenv(TranscriptURLEnv) == "" {
		return exitOK
	}
	var in struct {
		TranscriptPath string `json:"transcript_path"`
		SessionID      string `json:"session_id"`
		Source         string `json:"source"`
	}
	if a.Stdin != nil {
		if err := json.NewDecoder(io.LimitReader(a.Stdin, 1<<20)).Decode(&in); err != nil {
			fmt.Fprintln(a.Stderr, "poimo-agent ship --hook: cannot read the hook's input:", err)
			return exitOK
		}
	}
	if in.TranscriptPath == "" {
		fmt.Fprintln(a.Stderr, "poimo-agent ship --hook: the hook's input has no transcript_path")
		return exitOK
	}
	argv := []string{"ship", "--agent", "claude", "--file", in.TranscriptPath}
	if pid := a.findClaude(); pid > 0 {
		argv = append(argv, "--pid", strconv.Itoa(pid))
	}
	if in.Source == "resume" {
		argv = append(argv, "--from-end") // the earlier runs of a resumed session are not this dispatch's
	}
	start := a.StartDetached
	if start == nil {
		start = a.startDetached
	}
	if err := start(argv); err != nil {
		fmt.Fprintln(a.Stderr, "poimo-agent ship --hook:", err)
	}
	return exitOK
}

// findClaude walks up from this process's parent to the nearest claude process and returns its PID, or 0. The hook
// runs under a shell, so its parent is usually not claude itself.
func (a *App) findClaude() int {
	read := a.ReadProcess
	if read == nil {
		read = readProcess
	}
	getppid := a.Getppid
	if getppid == nil {
		getppid = os.Getppid
	}
	pid := getppid()
	for i := 0; i < maxAncestors && pid > 1; i++ {
		p, err := read(pid)
		if err != nil {
			return 0
		}
		if isClaude(p) {
			return pid
		}
		if p.PPID == pid {
			return 0
		}
		pid = p.PPID
	}
	return 0
}

// isClaude says whether a process is Claude Code: its command name or argv[0] is claude, or it is node running the
// claude CLI.
func isClaude(p Process) bool {
	if path.Base(p.Name) == "claude" {
		return true
	}
	if len(p.Args) == 0 {
		return false
	}
	if path.Base(p.Args[0]) == "claude" {
		return true
	}
	if !strings.HasPrefix(path.Base(p.Args[0]), "node") && !strings.HasPrefix(path.Base(p.Name), "node") {
		return false
	}
	for _, arg := range p.Args[1:] {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return path.Base(arg) == "claude" || strings.Contains(arg, "@anthropic-ai/claude-code/")
	}
	return false
}

// readProcess reads one process's parent, name and command line: /proc on Linux, ps elsewhere.
func readProcess(pid int) (Process, error) {
	if runtime.GOOS == "linux" {
		return readProcLinux(pid)
	}
	out, err := exec.Command("ps", "-o", "ppid=", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return Process{}, err
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 {
		return Process{}, fmt.Errorf("ps: unexpected output for pid %d", pid)
	}
	ppid, err := strconv.Atoi(fields[0])
	if err != nil {
		return Process{}, err
	}
	p := Process{PPID: ppid, Name: strings.Join(fields[1:], " ")}
	if out, err := exec.Command("ps", "-o", "args=", "-p", strconv.Itoa(pid)).Output(); err == nil {
		p.Args = strings.Fields(string(out))
	}
	return p, nil
}

func readProcLinux(pid int) (Process, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return Process{}, err
	}
	// pid (comm) state ppid ...: comm may hold spaces and parentheses, so it ends at the last ')'.
	s := string(stat)
	open, end := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if open < 0 || end < open {
		return Process{}, fmt.Errorf("unexpected /proc/%d/stat", pid)
	}
	rest := strings.Fields(s[end+1:])
	if len(rest) < 2 {
		return Process{}, fmt.Errorf("unexpected /proc/%d/stat", pid)
	}
	ppid, err := strconv.Atoi(rest[1])
	if err != nil {
		return Process{}, err
	}
	p := Process{PPID: ppid, Name: s[open+1 : end]}
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil {
		for _, arg := range strings.Split(strings.TrimRight(string(b), "\x00"), "\x00") {
			if arg != "" {
				p.Args = append(p.Args, arg)
			}
		}
	}
	return p, nil
}

// startDetached starts this binary with argv in a session of its own, with stdio on /dev/null, and does not wait for
// it: the hook returns while it ships. The URL goes through the environment ($POIMO_TRANSCRIPT_URL), never argv.
func (a *App) startDetached(argv []string) error {
	exe, err := a.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, argv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// nil Stdin, Stdout and Stderr are /dev/null.
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// processAlive says whether pid still runs (a process of another user answers EPERM, and still runs).
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// shipKey names a URL's ship directory: a hash of the URL, never the URL (the credential) itself.
func shipKey(rawURL string) string {
	sum := sha256.Sum256([]byte(rawURL))
	return hex.EncodeToString(sum[:])[:16]
}

func writeFileAtomic(path string, b []byte) error {
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
