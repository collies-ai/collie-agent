package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/transcript"
)

// Agy runs Antigravity's CLI (agy) headless, for the purposes code, research and reviewer only.
//
// agy has no variable for its config folder: it keeps its settings, MCP servers, plugins, skills and conversations in
// $HOME/.gemini. A repo can bring MCP servers, plugins and hooks of its own in .agents/ (or .agent/, _agents/,
// _agent/), which agy loads with no trust prompt (memory 913). So every start and every resume limits the session to
// poimo's MCP server:
//   - the session runs with a HOME of its own in its session dir (<id>/agy): links to every entry of the person's home
//     but .gemini and the .agents folders, so git, gh and their tools work as for any session, and a .gemini of
//     poimo-agent's that holds only a copy of the person's agy login and an mcp_config.json with poimo's server;
//   - agy expands no variable in an MCP server's headers, so that mcp_config.json holds the session token itself
//     (0600, in the session dir, 0700): written right before agy starts, once Preflight passed, and removed when it
//     ends (WriteToken);
//   - Preflight refuses a worktree that carries agy configuration of its own (MCP servers, plugins, hooks), or where it
//     cannot read whether it does, before any process holds the token, and checks the session's login;
//   - out of full mode, agy runs only shell commands and poimo's tools without asking (an allow list), and refuses
//     every other MCP server's;
//   - once it ended, the servers it loaded are checked: any but poimo's, or a check that cannot be made, ends the session
//     and blocks agy here.
//
// It runs with --no-server: no shared agy server outlives the session.
//
// A reviewer works on a PR nobody merged, so its session starts at the PR's head or not at all (guardedReviewer). agy
// reads AGENTS.md and GEMINI.md and the .agents folders by itself, so the ones the PR changes are set back to the
// default branch's in the worktree before it starts (PreparePRCheckout).
type Agy struct {
	// Sessions is the manager's sessions dir: each session's HOME for agy is in it (<id>/agy).
	Sessions string
}

const (
	// agyHomeDir is the session's HOME for agy, in the session dir.
	agyHomeDir = "agy"
	// agyGemini is agy's folder in a HOME.
	agyGemini = ".gemini"
)

// agyConfigDirs are the folders of a repo agy loads configuration from (T4437).
var agyConfigDirs = []string{".agents", ".agent", "_agents", "_agent"}

// agyHomeSkip are the entries of the person's home the session's HOME does not link: agy's own folder and the user
// level agents folders.
var agyHomeSkip = append([]string{agyGemini}, agyConfigDirs...)

// agyRepoConfig are what, in one of agyConfigDirs, would give a session more than poimo's tools.
var agyRepoConfig = []string{"mcp_config.json", "hooks.json", "plugins"}

// agyInstructions are the files agy reads as instructions by itself (it read both in T4437); AGENT.md too, to be safe.
var agyInstructions = []string{"agents.md", "gemini.md", "agent.md"}

// Timeouts of the checks before a launch; tests shorten them.
var agyLoginTimeout = discovery.LoginTimeout

// agyReadDir lists a folder for the checks of what agy loads; tests make it fail.
var agyReadDir = os.ReadDir

// agyLimit is how agy's own UI tells a quota failure (found in its binary, T4437).
var agyLimit = regexp.MustCompile(`(?i)RESOURCE_EXHAUSTED|quota|\b429\b|exhausted your capacity|rate.?limit`)

// Binary is agy.
func (Agy) Binary() string { return discovery.Agy }

// In is the adapter for a manager whose sessions are in dir.
func (a Agy) In(dir string) Adapter {
	a.Sessions = dir
	return a
}

// agyPurposes is what agy takes: RunsPurpose goes by it, and so does the heartbeat's agent_purposes.
var agyPurposes = []string{"code", "research", reviewerPurpose}

// Purposes are the purposes RunsPurpose accepts.
func (Agy) Purposes() []string { return slices.Clone(agyPurposes) }

// RunsPurpose refuses every purpose but agyPurposes ("" is code), and plan mode: agy runs no tool there, not even
// poimo's, so it could not claim its task.
func (Agy) RunsPurpose(purpose, permissionMode string) error {
	if purpose == "" {
		purpose = "code"
	}
	if !slices.Contains(agyPurposes, purpose) {
		return fmt.Errorf("poimo-agent runs Antigravity for %s only, not for %s", strings.Join(agyPurposes, ", "), purpose)
	}
	if permissionMode == "plan" {
		return errors.New("Antigravity runs no tool in plan mode, not even poimo's, so it cannot work a task there. Set this use's permission mode to auto, or permission_mode to full in this machine's config.json")
	}
	if permissionMode != "full" {
		if why := agyUsernsRestricted(); why != "" {
			return fmt.Errorf("Antigravity's auto mode needs unprivileged user namespaces for its sandbox, which this machine restricts (%s). Allow them, or set permission_mode to full in this machine's config.json", why)
		}
	}
	return nil
}

// agyUsernsRestricted says why agy's --mode auto cannot sandbox its commands here ("" when it can): on Linux it needs
// unprivileged user namespaces, which Ubuntu's AppArmor restricts by default (T4437). A variable for tests.
var agyUsernsRestricted = func() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	for file, restricted := range map[string]string{
		"/proc/sys/kernel/apparmor_restrict_unprivileged_userns": "1",
		"/proc/sys/kernel/unprivileged_userns_clone":             "0",
		"/proc/sys/user/max_user_namespaces":                     "0",
	} {
		if b, err := os.ReadFile(file); err == nil && strings.TrimSpace(string(b)) == restricted {
			return strings.TrimPrefix(file, "/proc/sys/") + " is " + restricted
		}
	}
	return ""
}

// CheckReview says why b is not a review in poimo's shape, or nil: agy's --json-schema does not hold it to one.
func (Agy) CheckReview(b []byte) error { return checkReview(b) }

// NewSessionID is "": agy picks the conversation's id, which its init event tells (Observed.Thread).
func (Agy) NewSessionID() string { return "" }

// HasTranscript looks for the conversation in the HOME of poimo-agent's sessions.
func (a Agy) HasTranscript(id string) bool {
	if id == "" || strings.ContainsAny(id, `/\*?[`) {
		return false
	}
	m, _ := filepath.Glob(filepath.Join(a.Sessions, "*", agyHomeDir, agyGemini, "antigravity-cli", "conversations", id+".db"))
	return len(m) > 0
}

// TranscriptPath is the agent.log of the session whose record names this conversation, or "" while there is none:
// what agy prints with --output-format stream-json is the transcript poimo-agent ships (its own is a database).
func (a Agy) TranscriptPath(id string) string {
	if id == "" || a.Sessions == "" {
		return ""
	}
	entries, err := os.ReadDir(a.Sessions)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(a.Sessions, e.Name())
		if r, err := readMeta(dir); err != nil || r.AgentSession != id {
			continue
		}
		path := filepath.Join(dir, agentLog)
		if _, err := os.Stat(path); err != nil {
			return ""
		}
		return path
	}
	return ""
}

// TranscriptAdapter reads agy's stream-json lines.
func (Agy) TranscriptAdapter() transcript.Adapter { return transcript.NewAgy() }

// agyPermission maps the binding's permission mode to agy's flags: full approves everything; any other mode (auto) is
// agy's own auto mode, which sandboxes its commands, and allows besides only poimo's tools (and reading their
// descriptions) and, for a review, writing its review file. RunsPurpose declines auto where that sandbox cannot run.
func agyPermission(l Launch) []string {
	if l.PermissionMode == "full" {
		return []string{"--dangerously-skip-permissions"}
	}
	// agy keeps the description of each of poimo's tools in a file of the session's HOME, and reads it before a call.
	tools := filepath.Join(agyServersDir(filepath.Join(l.SessionDir, agyHomeDir)), MCPServerName)
	// Its auto mode asks before reading the worktree's .git, which in a git worktree is a file naming the repo's folder.
	allow := []string{"mcp(" + MCPServerName + "/*)", "read_file(" + tools + "/*)", "read_file(" + filepath.Join(l.Worktree, ".git") + ")"}
	if l.Purpose == reviewerPurpose {
		allow = append(allow, "write_file("+filepath.Join(l.SessionDir, ReviewFile)+")")
	}
	b, _ := json.Marshal(map[string]any{"permissions": map[string]any{"allow": allow}})
	return []string{"--mode", "auto", "--settings", string(b)}
}

// Command sets up the session's HOME (agyHome) and builds the agy command line, with the prompt last: -p takes the
// argument after it as the prompt. The HOME holds no token yet: WriteToken adds it once Preflight passed.
func (a Agy) Command(l Launch) (Command, error) {
	if err := a.RunsPurpose(l.Purpose, l.PermissionMode); err != nil {
		return Command{}, err
	}
	home := filepath.Join(l.SessionDir, agyHomeDir)
	fileStore, err := agyHome(home)
	if err != nil {
		return Command{}, fmt.Errorf("setting up agy's home: %w", err)
	}
	args := append([]string{"--output-format", "stream-json", "--no-server"}, agyPermission(l)...)
	if l.Resume && l.AgentSession != "" {
		args = append(args, "--conversation", l.AgentSession)
	}
	return Command{
		Binary:   discovery.Agy,
		Args:     append(args, "-p", l.Prompt),
		Environ:  func(base []string) []string { return discovery.AgyEnv(base, home, fileStore) },
		StopTree: true,
	}, nil
}

// agyHome makes home the session's HOME: a link to each entry of the person's home but agyHomeSkip, and a .gemini with
// a copy of their agy login (a link is not enough for agy, T4437) and no mcp_config.json. It says whether the login is
// in agy's file store. Run at every start: what is already there is kept, the login is copied again.
func agyHome(home string) (bool, error) {
	person, err := os.UserHomeDir()
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Join(home, agyGemini, "config"), 0o700); err != nil {
		return false, err
	}
	entries, err := os.ReadDir(person)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if agyFoldIn(agyHomeSkip, e.Name()) {
			continue
		}
		link := filepath.Join(home, e.Name())
		if _, err := os.Lstat(link); err == nil {
			continue
		}
		if err := os.Symlink(filepath.Join(person, e.Name()), link); err != nil {
			return false, err
		}
	}
	files, fileStore := discovery.AgyLoginFiles(person)
	for _, f := range files {
		if err := copyFile(filepath.Join(person, f), filepath.Join(home, f)); err != nil {
			return false, fmt.Errorf("copying agy's login: %w", err)
		}
	}
	if err := os.Remove(agyMCPConfig(home)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return fileStore, nil
}

// copyFile copies src to dst (0600), replacing it.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	_ = os.Remove(dst)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func agyMCPConfig(home string) string {
	return filepath.Join(home, agyGemini, "config", "mcp_config.json")
}

// agyServersDir is where agy lists the MCP servers it loaded, one folder each (T4437).
func agyServersDir(home string) string {
	return filepath.Join(home, agyGemini, "antigravity-cli", "mcp")
}

// WriteToken writes the session HOME's mcp_config.json with poimo's server and the session token (0600): agy expands no
// variable in its headers. The returned func, called once agy ended, removes it and says why the session was not
// limited to poimo's server ("" when it was): the servers agy loaded, by the folders it keeps for them, or that they
// cannot be listed. No folder at all is fine: agy ended before it loaded any.
func (Agy) WriteToken(l Launch, token string) (func() string, error) {
	home := filepath.Join(l.SessionDir, agyHomeDir)
	config := agyMCPConfig(home)
	b, err := json.MarshalIndent(map[string]any{"mcpServers": map[string]any{MCPServerName: map[string]any{
		"serverUrl": l.MCPURL, "headers": map[string]string{"Authorization": "Bearer " + token}, "disabled": false,
	}}}, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		return nil, err
	}
	_ = os.Remove(config)
	if err := os.WriteFile(config, b, 0o600); err != nil {
		return nil, fmt.Errorf("writing agy's MCP config: %w", err)
	}
	return func() string {
		_ = os.Remove(config)
		var others []string
		entries, err := agyReadDir(agyServersDir(home))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Sprintf("poimo-agent could not check which MCP servers Antigravity loaded (reading %s in its home: %v), so it runs no Antigravity session until this is looked at",
				filepath.ToSlash(agyServersDir("")), withoutPath(err))
		}
		for _, e := range entries {
			if e.IsDir() && e.Name() != MCPServerName {
				others = append(others, e.Name())
			}
		}
		if len(others) == 0 {
			return ""
		}
		sort.Strings(others)
		return fmt.Sprintf("Antigravity loaded MCP servers other than poimo's (%s), so poimo-agent runs no Antigravity session until this is looked at", strings.Join(others, ", "))
	}, nil
}

// PromptNote is "": agy reads the repo's AGENTS.md and GEMINI.md by itself.
func (Agy) PromptNote(string) string { return "" }

// PRPromptNote tells the reviewer what PreparePRCheckout did to its worktree.
func (Agy) PRPromptNote(_ context.Context, _, base string) string {
	if base == "" {
		return ""
	}
	return "The AGENTS.md, AGENT.md and GEMINI.md files and the .agents folders the pull request changes are set back to the " +
		"default branch's (" + base + ") in your working directory, so the instructions you were given are the repository's, " +
		"not the pull request's. The pull request's versions are part of the change you review: read them in its diff " +
		"(git diff " + base + " HEAD)."
}

// PreparePRCheckout replaces what agy reads by itself in a review's worktree (agyPRPath: instruction files and the
// agyConfigDirs folders, at any depth and in any letter case) with base's, a commit of the default branch, before agy
// starts: a PR's author must not instruct its reviewer (memory 823). It does not go by what the PR changes: every such
// path in the worktree is removed (a link as a link, never followed) and base's regular files are written back; a
// link in base is not (its target may be the PR's). Tracked paths are marked skip-worktree, so git shows no change; the
// PR's versions are still in its commits. It refuses the review without base, or when one of base's paths would be
// written through a link or a file the PR put in its way: nothing is written outside the worktree.
func (Agy) PreparePRCheckout(ctx context.Context, repo, worktree, base string) error {
	if base == "" {
		return errors.New("poimo-agent cannot tell the default branch's commit, and Antigravity would read the pull request's own AGENTS.md and GEMINI.md as instructions: the review was not started")
	}
	refuse := func(err error) error {
		return fmt.Errorf("setting the pull request's AGENTS.md, GEMINI.md and .agents folders back to the default branch's: %w; the review was not started", err)
	}
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return refuse(err)
	}
	defer root.Close()
	// What base has, read before anything changes.
	lsTree := exec.CommandContext(ctx, "git", "-C", repo, "ls-tree", "-r", "-z", "--full-tree", base)
	lsTree.Env = clones.GitEnv(os.Environ(), repo)
	out, err := lsTree.Output()
	if err != nil {
		return refuse(fmt.Errorf("listing %s: %w", base, err))
	}
	type entry struct{ path, mode, blob string }
	var want []entry
	for _, line := range strings.Split(string(out), "\x00") {
		meta, path, ok := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[1] != "blob" || !agyPRPath(path) {
			continue
		}
		if fields[0] == "120000" {
			continue // a link: its target may be the PR's
		}
		want = append(want, entry{path, fields[0], fields[2]})
	}
	// Every path to write must go through real folders: a link or a file in the way is refused before any change.
	for _, e := range want {
		if err := agyRealParents(root, e.path); err != nil {
			return refuse(err)
		}
	}
	// Remove what agy would read. WalkDir follows no link, so each path found sits below real folders only.
	var remove []string
	err = filepath.WalkDir(worktree, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(worktree, path)
		rel = filepath.ToSlash(rel)
		switch {
		case rel == ".":
			return nil
		case d.IsDir() && strings.EqualFold(d.Name(), ".git"):
			return filepath.SkipDir
		case agyPRPath(rel):
			remove = append(remove, rel)
			if d.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	})
	if err != nil {
		return refuse(err)
	}
	for _, rel := range remove {
		if err := agyRemoveAll(root, rel); err != nil {
			return refuse(err)
		}
	}
	for _, e := range want {
		if err := agyMkdirs(root, path.Dir(e.path)); err != nil {
			return refuse(err)
		}
		catFile := exec.CommandContext(ctx, "git", "-C", repo, "cat-file", "blob", e.blob)
		catFile.Env = clones.GitEnv(os.Environ(), repo)
		blob, err := catFile.Output()
		if err != nil {
			return refuse(fmt.Errorf("reading %s at %s: %w", e.path, base, err))
		}
		perm := fs.FileMode(0o644)
		if e.mode == "100755" {
			perm = 0o755
		}
		f, err := root.OpenFile(filepath.FromSlash(e.path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err != nil {
			return refuse(err)
		}
		_, werr := f.Write(blob)
		if err := errors.Join(werr, f.Close()); err != nil {
			return refuse(err)
		}
	}
	// git shows no change for the tracked ones.
	out, err = exec.CommandContext(ctx, "git", "-C", worktree, "ls-files", "-z").Output()
	if err != nil {
		return refuse(fmt.Errorf("listing the worktree's files: %w", err))
	}
	var tracked []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" && agyPRPath(p) {
			tracked = append(tracked, p)
		}
	}
	if len(tracked) > 0 {
		cmd := exec.CommandContext(ctx, "git", "-C", worktree, "update-index", "--skip-worktree", "-z", "--stdin")
		cmd.Stdin = strings.NewReader(strings.Join(tracked, "\x00") + "\x00")
		if out, err := cmd.CombinedOutput(); err != nil {
			return refuse(fmt.Errorf("git update-index: %v: %s", err, bytes.TrimSpace(out)))
		}
	}
	return nil
}

// agyRealParents says whether every folder above rel (slash-separated) in root is a real folder or missing: neither a
// link nor a file.
func agyRealParents(root *os.Root, rel string) error {
	dir := ""
	for _, part := range strings.Split(path.Dir(rel), "/") {
		if part == "." || part == "" {
			continue
		}
		dir = path.Join(dir, part)
		fi, err := root.Lstat(filepath.FromSlash(dir))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return err
		case fi.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s is a link in the pull request", dir)
		case !fi.IsDir():
			return fmt.Errorf("%s is not a folder in the pull request", dir)
		}
	}
	return nil
}

// agyMkdirs makes the folders of dir (slash-separated) in root that are missing; agyRealParents checked the others.
func agyMkdirs(root *os.Root, dir string) error {
	cur := ""
	for _, part := range strings.Split(dir, "/") {
		if part == "." || part == "" {
			continue
		}
		cur = path.Join(cur, part)
		if err := root.Mkdir(filepath.FromSlash(cur), 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// agyRemoveAll removes rel from root: a file or a link itself, or a folder with all it holds (links inside are removed,
// never followed).
func agyRemoveAll(root *os.Root, rel string) error {
	name := filepath.FromSlash(rel)
	fi, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if fi.IsDir() {
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		entries, err := f.ReadDir(-1)
		f.Close()
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := agyRemoveAll(root, path.Join(rel, e.Name())); err != nil {
				return err
			}
		}
	}
	return root.Remove(name)
}

// agyPRPath says whether p (slash-separated, from the repo's root) is something agy reads by itself: an instructions
// file, or anything in one of agyConfigDirs. Names match in any letter case: on a case-insensitive volume .Agents is
// .agents.
func agyPRPath(p string) bool {
	parts := strings.Split(p, "/")
	if agyFoldIn(agyInstructions, parts[len(parts)-1]) {
		return true
	}
	for _, part := range parts {
		if agyFoldIn(agyConfigDirs, part) {
			return true
		}
	}
	return false
}

// agyFoldIn says whether name is one of names, in any letter case.
func agyFoldIn(names []string, name string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, name) })
}

// Preflight checks, with env (which has no session token) and before agy starts: that the worktree carries no agy
// configuration that would give the session more than poimo's tools (a folder that cannot be read may hold some), and that agy is
// signed in with the session's HOME. An error refuses the session.
func (a Agy) Preflight(ctx context.Context, l Launch, env []string) (Observed, error) {
	found, err := agyRepoConfigIn(l.Worktree)
	if err != nil {
		return Observed{}, fmt.Errorf("poimo-agent could not check whether this repository carries Antigravity configuration of its own, "+
			"which agy loads with no trust prompt, so the session was not started: %w", err)
	}
	if len(found) > 0 {
		return Observed{}, fmt.Errorf("this repository carries Antigravity configuration of its own (%s), which agy loads with no trust prompt: "+
			"its MCP servers, plugins or hooks could reach the session token, so the session was not started", strings.Join(found, ", "))
	}
	ctx, cancel := context.WithTimeout(ctx, agyLoginTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.Binary, "login", "--status")
	cmd.Dir, cmd.Env, cmd.WaitDelay = l.SessionDir, env, time.Second
	err = cmd.Run() // its output can hold the person's email: not kept
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return Observed{}, errors.New("agy login --status did not answer in " + agyLoginTimeout.String() + ", so the session was not started")
	case errors.As(err, &exit):
		msg := "agy is not signed in (agy login --status)"
		return Observed{AuthFailure: msg}, errors.New(msg)
	case err != nil:
		return Observed{}, fmt.Errorf("running agy login --status: %w", err)
	}
	return Observed{}, nil
}

// withoutPath is err without the whole path a file error carries: poimo never hears where this machine's folders are.
func withoutPath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// agyRepoConfigIn lists, relative to root, what of agyRepoConfig the worktree has in one of agyConfigDirs, at any depth
// (.git left out). A folder it cannot read is an error that names it, also relative to root: it may hold some.
func agyRepoConfigIn(root string) ([]string, error) {
	var found []string
	var look func(dir string) error
	look = func(dir string) error {
		entries, err := agyReadDir(filepath.Join(root, dir))
		if err != nil {
			return fmt.Errorf("reading %s: %w", filepath.ToSlash(dir), withoutPath(err))
		}
		config := agyFoldIn(agyConfigDirs, filepath.Base(dir))
		for _, e := range entries {
			rel := filepath.Join(dir, e.Name())
			if config && agyFoldIn(agyRepoConfig, e.Name()) {
				found = append(found, filepath.ToSlash(rel))
			}
			if e.Type()&fs.ModeSymlink != 0 && agyFoldIn(agyConfigDirs, e.Name()) {
				found = append(found, filepath.ToSlash(rel)+" (a link)")
			}
			if e.IsDir() && e.Name() != ".git" {
				if err := look(rel); err != nil {
					return err
				}
			}
		}
		return nil
	}
	err := look(".")
	return found, err
}

// agyEvent is the part of agy's stream-json events poimo-agent reads.
type agyEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	StepUpdate     *struct {
		Index    *int   `json:"step_index"`
		State    string `json:"state"`
		StepType string `json:"step_type"`
		ToolName string `json:"tool_name"`
		ToolInfo *struct {
			Name       string `json:"name"`
			Parameters struct {
				ServerName  string `json:"ServerName"`
				CommandLine string `json:"CommandLine"`
			} `json:"parameters"`
			Error json.RawMessage `json:"error"`
		} `json:"tool_info"`
		Error json.RawMessage `json:"error"`
	} `json:"step_update"`
	Result *struct {
		Status         string `json:"status"`
		Error          string `json:"error"`
		FinishedReason string `json:"finished_reason"`
		Response       string `json:"response"`
		DeniedActions  []struct {
			Action      string `json:"action"`
			DisplayName string `json:"display_name"`
		} `json:"denied_actions"`
	} `json:"result"`
}

// Observe reads agy's stream-json events: the conversation's id, that a step ran, a call to poimo's server that worked,
// and the final result (an error, a usage limit, a failed sign-in, the tools it refused); and what it prints instead
// when it cannot sign in. Its usage is not read: collie takes none for agy yet.
func (a Agy) Observe(line string, o *Observed) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") {
		a.ObserveStderr(line, o)
		return
	}
	var e agyEvent
	if json.Unmarshal([]byte(line), &e) != nil {
		return
	}
	switch e.Event {
	case "init":
		o.Initialized = true
		if e.ConversationID != "" {
			o.Thread = e.ConversationID
		}
	case "step_update":
		s := e.StepUpdate
		if s == nil || s.StepType == "user_input" {
			return
		}
		o.Working = true
		name := s.ToolName
		if s.ToolInfo != nil && s.ToolInfo.Name != "" {
			name = s.ToolInfo.Name
		}
		if s.StepType == "tool" && name == "call_mcp_tool" && s.State == "DONE" && len(s.Error) == 0 &&
			s.ToolInfo != nil && len(s.ToolInfo.Error) == 0 && s.ToolInfo.Parameters.ServerName == MCPServerName {
			o.MCPReached = true
		}
		// A step that starts after a refusal is the agent going on; a later update of an earlier one is not.
		if s.Index == nil || !o.steps[*s.Index] {
			o.NotRun = nil
			if s.Index != nil {
				if o.steps == nil {
					o.steps = map[int]bool{}
				}
				o.steps[*s.Index] = true
			}
		}
		if s.StepType == "tool" && s.State == "ERROR" {
			text := agyErrorText(s.Error)
			if text == "" && s.ToolInfo != nil {
				text = agyErrorText(s.ToolInfo.Error)
			}
			if strings.HasPrefix(text, agyRefusal) {
				o.RefusedStep, o.NotRun = true, &notRun{refused: true, err: text}
				if name == "run_command" && s.ToolInfo != nil {
					o.NotRun.command = s.ToolInfo.Parameters.CommandLine
				}
			}
		}
	case "result":
		r := e.Result
		if r == nil {
			return
		}
		o.Result, o.Answered = true, strings.TrimSpace(r.Response) != ""
		for _, d := range r.DeniedActions {
			o.Refused = append(o.Refused, strings.TrimSpace(d.DisplayName+" ("+d.Action+")"))
		}
		if r.Status == "SUCCESS" {
			return
		}
		why := firstWords(r.Error)
		if why == "" {
			why = strings.TrimSpace(r.Status + " " + r.FinishedReason)
		}
		switch {
		case strings.Contains(r.Error, "authentication failed"):
			o.AuthFailure = "agy could not sign in: " + why
		case agyLimit.MatchString(r.Error):
			o.UsageLimit = why
		default:
			o.ResultError = why
		}
	}
}

// ObserveStderr reads what agy prints that is no event: that it is not signed in, and its last error.
func (Agy) ObserveStderr(line string, o *Observed) {
	line = strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(line, "Authentication required"), strings.HasPrefix(line, "Error: not signed in"):
		if o.AuthFailure == "" {
			o.AuthFailure = "agy is not signed in"
		}
	case strings.HasPrefix(line, "Error: "):
		o.ErrorLine = strings.TrimPrefix(line, "Error: ")
	}
}

// agyRefusal starts the error of a tool step agy refused; a command that ran and failed has another.
const agyRefusal = "permission check failed"

func agyErrorText(raw json.RawMessage) string {
	var e struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &e)
	return strings.TrimSpace(e.Message)
}

// EndedRefused: agy ends its run at a tool nobody could approve with exit code 0 and a successful result, which lists it
// in denied_actions and has no text. denied_actions alone does not tell: agy may have gone on after the refusal.
func (Agy) EndedRefused(o Observed, exitCode int) bool {
	return exitCode == 0 && o.Result && o.ResultError == "" && o.AuthFailure == "" && o.UsageLimit == "" &&
		len(o.Refused) > 0 && !o.Answered && (o.NotRun != nil || !o.RefusedStep)
}

// EndProblem says why a session that ended by itself did not do its job, or "": agy exits 0, with a successful result,
// also when it stopped at a tool it refused (EndedRefused) or never reached poimo's MCP server.
func (Agy) EndProblem(o Observed, exitCode int) string {
	why := ""
	switch {
	case !o.Result:
		why = fmt.Sprintf("Antigravity ended without a result (exit code %d)", exitCode)
	case o.ResultError != "":
		why = "Antigravity ended with an error: " + o.ResultError
	case exitCode != 0:
		why = fmt.Sprintf("Antigravity exited with code %d", exitCode)
	case (Agy{}).EndedRefused(o, exitCode) && o.NotRun != nil && o.NotRun.command != "":
		why = "Antigravity stopped at a command it may not run in this permission mode: " + o.NotRun.name()
	case (Agy{}).EndedRefused(o, exitCode):
		why = "Antigravity stopped on a tool it may not use in this permission mode: " + strings.Join(o.Refused, ", ")
	case !o.MCPReached:
		why = "Antigravity could not reach poimo's MCP server: no call to " + MCPServerName + " worked in the session"
	default:
		return ""
	}
	if o.ErrorLine != "" {
		why += ": " + firstWords(o.ErrorLine)
	}
	return why
}
