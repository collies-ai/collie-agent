package clones

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// killGrace is how long a command that ran out of time gets to clean up after SIGTERM, before SIGKILL.
const killGrace = 2 * time.Second

// Env is the environment of every git and gh command poimo-agent itself runs for a repository, on top of base (its own
// environment). It gives them the GitHub identity an agent session has: some machines have a gh that picks the identity
// from COLLIE_PURPOSE and the repository from GH_REPO. It also keeps them from asking anyone anything, and from writing
// traces that could hold a credential.
func Env(base []string, repo Repo) []string { return envFor(base, repo.FullName()) }

func envFor(base []string, fullName string) []string {
	set := []string{
		"COLLIE_PURPOSE=code",
		"GH_REPO=" + fullName,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=", // set and empty: git asks no askpass program, not even SSH_ASKPASS
		"GH_PROMPT_DISABLED=1",
	}
	drop := map[string]bool{"GH_DEBUG": true, "GH_HOST": true, "GIT_DIR": true, "GIT_WORK_TREE": true}
	for _, kv := range set {
		key, _, _ := strings.Cut(kv, "=")
		drop[key] = true
	}
	out := make([]string, 0, len(base)+len(set))
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		if !drop[key] && !strings.HasPrefix(key, "GIT_TRACE") && !strings.HasPrefix(key, "GIT_CURL_VERBOSE") {
			out = append(out, kv)
		}
	}
	return append(out, set...)
}

// sshCommand keeps ssh from asking anything: an unknown host or a key with a passphrase is a failure.
const sshCommand = "GIT_SSH_COMMAND=ssh -o BatchMode=yes -o ConnectTimeout=10"

// command is a git or gh command of a repository.
type command struct {
	repo  string   // its "owner/name", for the environment
	dir   string   // where it runs
	stdin string   // what it reads
	env   []string // on top of Env
	// stderr gets what it says there. It can hold a credential, a path or a link: it is never logged nor reported.
	stderr io.Writer
}

// run runs git or gh for repo, outside any repository, and returns its stdout.
func run(ctx context.Context, repo Repo, stdin string, extraEnv []string, name string, args ...string) (string, error) {
	return command{repo: repo.FullName(), dir: os.TempDir(), stdin: stdin, env: extraEnv}.allowed(ctx, repo, name, args...)
}

// allowed is run asking the gate first.
func (c command) allowed(ctx context.Context, repo Repo, name string, args ...string) (string, error) {
	if err := repo.check(); err != nil {
		return "", err
	}
	return c.run(ctx, name, args...)
}

// run runs the command and returns its stdout. Its error never has the command's output, which can hold a credential, a
// path or a link. The command gets no terminal and a process group of its own (a new session), and when ctx ends the
// whole group is stopped, with SIGTERM first: killing only git leaves its helpers running.
func (c command) run(ctx context.Context, name string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cmd := exec.Command(name, args...)
	cmd.Dir = c.dir
	cmd.Env = append(envFor(os.Environ(), c.repo), c.env...)
	cmd.Stdin = strings.NewReader(c.stdin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = killGrace // a helper that outlives the command cannot hold its output open
	var stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, c.stderr
	if err := cmd.Start(); err != nil {
		return "", err
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err := <-waited:
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // a helper git left behind when it failed
		return stdout.String(), err
	case <-ctx.Done():
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	grace := time.NewTimer(killGrace)
	defer grace.Stop()
	select {
	case <-waited:
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // what is left of the group
	case <-grace.C:
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-waited
	}
	return "", ctx.Err()
}
