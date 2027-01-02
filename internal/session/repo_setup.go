package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/transcript"
)

const (
	// RepoSetupFile is where a repo says how its worktrees are prepared.
	RepoSetupFile = ".poimo/agent.json"
	// repoSetupLog holds the setup command's output, in the session's dir.
	repoSetupLog = "repo_setup.log"

	repoSetupMaxFile        = 64 << 10
	repoSetupDefaultTimeout = 300
	repoSetupMaxTimeout     = 900
)

// repoSetupPurposes are the only purposes a repo's setup command ever runs for; its file can only narrow them. They all
// start at the default branch's commit. A review is not one, since its worktree holds code nobody approved, nor is a
// loop, which may start from another branch: a purpose not listed here never runs it.
var repoSetupPurposes = []string{"code", "research", "qa-browser", "ops"}

// repoSetupPurpose is the purpose a session has for its repo's setup, or "" when it never runs one. It goes by the
// dispatch's purpose alone: a review that fell back to the default branch is still a review.
func repoSetupPurpose(s dispatch.Session) string {
	p := s.Dispatch.Purpose
	if p == "" {
		p = "code"
	}
	if !slices.Contains(repoSetupPurposes, p) {
		return ""
	}
	return p
}

// repoSetup is the setup of a repo's RepoSetupFile.
type repoSetup struct {
	Command  string
	Timeout  time.Duration
	Purposes []string
}

// parseRepoSetup reads a RepoSetupFile. Keys it does not know are ignored, so they give nothing; nil means it sets up
// nothing.
func parseRepoSetup(b []byte) (*repoSetup, error) {
	var f struct {
		Setup *struct {
			Command        string    `json:"command"`
			TimeoutSeconds *int      `json:"timeout_seconds"`
			Purposes       *[]string `json:"purposes"`
		} `json:"setup"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("it is not valid: %w", err)
	}
	if f.Setup == nil {
		return nil, nil
	}
	rs := &repoSetup{Command: strings.TrimSpace(f.Setup.Command), Timeout: repoSetupDefaultTimeout * time.Second, Purposes: []string{"code"}}
	if rs.Command == "" {
		return nil, errors.New("setup.command is empty")
	}
	if t := f.Setup.TimeoutSeconds; t != nil {
		if *t < 1 || *t > repoSetupMaxTimeout {
			return nil, fmt.Errorf("setup.timeout_seconds is %d, not from 1 to %d", *t, repoSetupMaxTimeout)
		}
		rs.Timeout = time.Duration(*t) * time.Second
	}
	if f.Setup.Purposes != nil {
		rs.Purposes = *f.Setup.Purposes
	}
	return rs, nil
}

// repoSetupBlob finds RepoSetupFile in a commit of repo, without following links: "" when the commit has none, an
// error when it is anything but a regular file of at most repoSetupMaxFile bytes.
func repoSetupBlob(ctx context.Context, repo, commit string) (string, error) {
	dir, _, _ := strings.Cut(RepoSetupFile, "/")
	for _, path := range []string{dir, RepoSetupFile} {
		out, err := gitOutput(ctx, repo, "ls-tree", "-l", "--full-tree", commit, "--", path)
		if err != nil {
			return "", err
		}
		entry, _, _ := strings.Cut(string(out), "\t")
		f := strings.Fields(entry) // <mode> <type> <oid> <size, "-" for a directory>
		if len(f) == 0 {
			return "", nil
		}
		if len(f) != 4 {
			return "", fmt.Errorf("git ls-tree answered %q", out)
		}
		mode, kind, oid := f[0], f[1], f[2]
		if mode == "120000" {
			return "", fmt.Errorf("%s is a link", path)
		}
		if path == dir {
			if kind != "tree" {
				return "", nil // a file by that name holds no agent.json
			}
			continue
		}
		if kind != "blob" {
			return "", errors.New("it is not a file")
		}
		size, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil {
			return "", fmt.Errorf("git ls-tree answered %q", out)
		}
		if size > repoSetupMaxFile {
			return "", fmt.Errorf("it has %d bytes, more than %d", size, repoSetupMaxFile)
		}
		return oid, nil
	}
	return "", nil
}

// gitOutput is git's output alone, byte for byte (git mixes in what it says on stderr, and trims).
func gitOutput(ctx context.Context, repo string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
	cmd.Env = clones.GitEnv(os.Environ(), repo)
	out, err := cmd.Output()
	if err != nil {
		said := ""
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			said = ": " + strings.TrimSpace(string(ee.Stderr))
		}
		return nil, fmt.Errorf("git %s: %w%s", args[0], err, said)
	}
	return out, nil
}

// repoSetupOn says whether this machine's owner turned the setup on for the clone, by the GitHub repo its own origin
// is fetched from: never by the name poimo sends.
func (m *Manager) repoSetupOn(ctx context.Context, repo string) bool {
	if m.RepoSetup.All {
		return true
	}
	if len(m.RepoSetup.Repos) == 0 {
		return false
	}
	// The URL git fetches from: the first one when origin has several, with any insteadOf applied.
	url, err := gitOutput(ctx, repo, "remote", "get-url", "origin")
	return err == nil && m.RepoSetup.For(discovery.GitHubRepo(strings.TrimSpace(string(url))))
}

// repoSetup runs the setup command the repo has in RepoSetupFile at commit, where the session's worktree was created,
// and waits for it: whatever the agent CLI, it starts in a worktree that is ready. Only for repoSetupPurposes, and only
// when this machine turned it on (RepoSetup). An error stops the session: its agent would run without it. A stop
// asked for meanwhile returns no error: the caller looks for one before it goes on.
//
// The command is code of the repo's default branch, run as this user outside the agent's sandbox, before the agent or
// its session token are anywhere it could read them from its environment.
func (m *Manager) repoSetup(ctx context.Context, s dispatch.Session, dir, worktree, commit string) error {
	purpose := repoSetupPurpose(s)
	if purpose == "" || repoless(s) {
		return nil
	}
	repo := s.Binding.Folder
	on := m.repoSetupOn(ctx, repo)
	oid, err := repoSetupBlob(ctx, repo, commit)
	if !on {
		if oid != "" || err != nil {
			m.logf("session %d: the repo has a %s, and this machine has not turned repo_setup on for it: its setup does not run", s.ID, RepoSetupFile)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot use the repo's %s: %w", RepoSetupFile, err)
	}
	if oid == "" {
		return nil
	}
	b, err := gitOutput(ctx, repo, "cat-file", "blob", oid)
	if err != nil {
		return fmt.Errorf("cannot use the repo's %s: %w", RepoSetupFile, err)
	}
	rs, err := parseRepoSetup(b)
	if err != nil {
		return fmt.Errorf("cannot use the repo's %s: %w", RepoSetupFile, err)
	}
	if rs == nil || !slices.Contains(rs.Purposes, purpose) {
		return nil
	}
	return m.runRepoSetup(ctx, s, dir, worktree, *rs)
}

// runRepoSetup runs the command in the worktree, in a process group of its own. The group is killed when the command
// fails, runs out of time, or the session is stopped; not when it succeeds, since it may leave something running on
// purpose. Its output goes to a file, so what it leaves running cannot hold the session up.
func (m *Manager) runRepoSetup(ctx context.Context, s dispatch.Session, dir, worktree string, rs repoSetup) error {
	path := filepath.Join(dir, repoSetupLog)
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("repo setup: %w", err)
	}
	defer out.Close()
	named := oneLine(m.redactor(s).String(rs.Command), 200)
	failed := func(why string) error {
		msg := fmt.Sprintf("repo setup `%s` (%s) failed: %s", named, RepoSetupFile, why)
		if tail := m.tail(s, lastBytes(path)); tail != "" {
			msg += ": " + tail
		}
		return errors.New(msg)
	}

	cmd := exec.Command("/bin/sh", "-c", rs.Command)
	cmd.Dir = worktree
	cmd.Env = append(withoutToken(os.Environ()), sessionEnv(s)...)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	m.logf("session %d: running the repo's setup `%s` (at most %v)", s.ID, named, rs.Timeout)
	began := time.Now()
	if err := cmd.Start(); err != nil {
		return failed(err.Error())
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	timeout := time.NewTimer(rs.Timeout)
	defer timeout.Stop()
	select {
	case err := <-waited:
		if err != nil {
			waited <- err
			m.stopGroup(cmd, waited)
			return failed(err.Error())
		}
		m.logf("session %d: the repo's setup finished in %v", s.ID, time.Since(began).Round(time.Millisecond))
		return nil
	case <-timeout.C:
		m.stopGroup(cmd, waited)
		return failed(fmt.Sprintf("it did not finish in %v", rs.Timeout))
	case <-ctx.Done():
		m.stopGroup(cmd, waited)
		return failed("poimo-agent stopped while it ran")
	case reason := <-m.stopChan(s.ID):
		m.logf("session %d: collie asks to stop it now (%s), stopping the repo's setup", s.ID, reason)
		m.stopGroup(cmd, waited)
		return nil // stopRequested tells the caller
	}
}

// stopGroup ends a command's whole process group: SIGTERM, then SIGKILL to what is left of it after KillGrace, also
// when the command itself is gone by then. It returns once the command was waited for.
func (m *Manager) stopGroup(cmd *exec.Cmd, waited <-chan error) {
	pgid := cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	deadline := time.Now().Add(m.killGrace())
	reaped := false
	for syscall.Kill(-pgid, 0) == nil && time.Now().Before(deadline) {
		select {
		case <-waited:
			reaped, waited = true, nil
		case <-time.After(10 * time.Millisecond):
		}
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	if !reaped {
		<-waited
	}
}

// redactor redacts this machine's secrets and the session's token, besides what looks like a credential.
// A running QA session has one for all its uses, which learnQA teaches.
func (m *Manager) redactor(s dispatch.Session) *transcript.Redactor {
	m.mu.Lock()
	known := m.qaRedactors[s.ID]
	m.mu.Unlock()
	if known != nil {
		return known
	}
	secrets, account := m.secretsOf(s)
	r := transcript.NewRedactor(secrets...)
	for _, v := range account {
		r.AddExact(v)
	}
	if s.Dispatch.Purpose != bindings.QAPurpose {
		return r
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if known := m.qaRedactors[s.ID]; known != nil {
		return known
	}
	for _, v := range m.qaSecrets[s.ID] { // one learnt meanwhile
		r.AddExact(v)
	}
	for _, key := range m.qaKeys[s.ID] {
		r.AddKey(key)
	}
	if _, running := m.running[s.ID]; running {
		if m.qaRedactors == nil {
			m.qaRedactors = map[int64]*transcript.Redactor{}
		}
		m.qaRedactors[s.ID] = r
	}
	return r
}

// tail is the end of a setup command's output as it may reach poimo: at most 300 bytes, redacted before it is cut, so
// no secret is left cut in half and unrecognised.
func (m *Manager) tail(s dispatch.Session, out []byte) string {
	text := strings.TrimSpace(m.redactor(s).String(stripEscapes(strings.ToValidUTF8(string(out), ""))))
	if len(text) > 300 {
		text = strings.TrimSpace(strings.ToValidUTF8(text[len(text)-300:], ""))
	}
	return text
}

// lastBytes is the last 64 KB of a file, or what can be read of them.
func lastBytes(path string) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	const most = 64 << 10
	if fi, err := f.Stat(); err == nil && fi.Size() > most {
		_, _ = f.Seek(-most, io.SeekEnd)
	}
	b, _ := io.ReadAll(io.LimitReader(f, most))
	return b
}

// oneLine is text on one line, cut to at most max bytes.
func oneLine(text string, max int) string {
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > max {
		text = strings.ToValidUTF8(text[:max], "") + "..."
	}
	return text
}
