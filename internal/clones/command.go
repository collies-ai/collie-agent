package clones

import (
	"bytes"
	"context"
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
func Env(base []string, repo Repo) []string {
	set := []string{
		"COLLIE_PURPOSE=code",
		"GH_REPO=" + repo.FullName(),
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

// run runs git or gh for repo and returns its stdout. Its error never has the command's output, which can hold a
// credential, a path or a link. The command gets no terminal and a process group of its own (a new session), and when ctx
// ends the whole group is stopped: killing only git leaves its helpers running.
func run(ctx context.Context, repo Repo, stdin string, extraEnv []string, name string, args ...string) (string, error) {
	if err := repo.check(); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cmd := exec.Command(name, args...)
	cmd.Dir = os.TempDir() // outside any repository
	cmd.Env = append(Env(os.Environ(), repo), extraEnv...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = killGrace // a helper that outlives the command cannot hold its output open
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Start(); err != nil {
		return "", err
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err := <-waited:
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
