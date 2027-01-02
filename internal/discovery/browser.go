package discovery

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// PlaywrightMCPVersion is the @playwright/mcp poimo-agent installs, with the exact Playwright and browser it was made
// for. It changes only on purpose, together with qabrowser/package.json and package-lock.json, and a machine then runs
// `poimo-agent browser install` again.
const PlaywrightMCPVersion = "0.0.88"

// MinNode is the oldest Node.js major version @playwright/mcp runs on.
const MinNode = 20

// BrowserProbeLimit bounds one check of the QA browser.
const BrowserProbeLimit = 20 * time.Second

// BrowserPlaywright is the engine of the browser poimo-agent installs, as the heartbeat names it.
const BrowserPlaywright = "playwright"

// Why the QA browser does not work: the heartbeat's browser.reason. poimo knows exactly these.
const (
	BrowserNotInstalled   = "not_installed"
	BrowserNodeMissing    = "node_missing"
	BrowserNodeTooOld     = "node_too_old"
	BrowserLibsMissing    = "system_libraries_missing"
	BrowserSandboxBlocked = "sandbox_blocked"
	BrowserLaunchFailed   = "launch_failed"
	BrowserTimeout        = "timeout"
)

//go:embed qabrowser/probe.js
var browserProbe []byte

// Browser is the QA browser of one profile: a pinned Playwright MCP server and its Chromium headless shell, in a folder
// of poimo-agent's own. It is never the person's Chrome.
type Browser struct {
	// Dir holds one folder per PlaywrightMCPVersion.
	Dir string
	// Name tells this profile's browser from another's in an AppArmor profile: poimo-agent-browser[-<profile>].
	Name string
	// Home is where the Node.js version managers keep their versions.
	Home string
}

// BrowserCheck is what one check of the QA browser found. Reason is "" when it opened a page and took a screenshot.
// Message says more, for this machine's log and `status` only: it can name local paths, so it is never sent.
type BrowserCheck struct {
	Engine  string // BrowserChrome, or "" and BrowserPlaywright for the browser poimo-agent installs
	Reason  string
	Message string
	Version string // the browser's version, when it works
	Node    string // the node it ran with ("" when none was found)
}

// OK tells whether the browser works.
func (c BrowserCheck) OK() bool { return c.Reason == "" }

// Root is the folder of the pinned version.
func (b Browser) Root() string { return filepath.Join(b.Dir, PlaywrightMCPVersion) }

// MCPServer is the Playwright MCP server's entry point, run with node.
func (b Browser) MCPServer() string {
	return filepath.Join(b.Root(), "node_modules", "@playwright", "mcp", "cli.js")
}

// Executable is the browser's program, "" when it is not there. Its folder is named after its build and the platform.
func (b Browser) Executable() string { return browserIn(b.Root()) }

func browserIn(root string) string {
	for _, name := range []string{"chrome-headless-shell", "headless_shell"} {
		found, _ := filepath.Glob(filepath.Join(globQuote(root), "browsers", "chromium_headless_shell-*", "*", name))
		if len(found) > 0 {
			return found[len(found)-1]
		}
	}
	return ""
}

// globQuote makes path match only itself in filepath.Glob.
func globQuote(path string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(path)
}

// Installed tells whether `browser install` put the pinned version here. It starts nothing.
func (b Browser) Installed() bool {
	return isFile(b.MCPServer()) && isFile(filepath.Join(b.Root(), "node_modules", "playwright-core", "package.json")) && b.Executable() != ""
}

func isFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// Check starts the QA browser with its sandbox on, opens a page and takes a screenshot, within limit. With nothing
// installed it starts nothing. node is looked for every time: the service's PATH can name a version that is gone.
func (b Browser) Check(ctx context.Context, limit time.Duration) BrowserCheck {
	if !b.Installed() {
		return BrowserCheck{Reason: BrowserNotInstalled}
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	timedOut := BrowserCheck{Reason: BrowserTimeout, Message: fmt.Sprintf("the browser did not open a page in %s", limit)}
	node, bad := b.FindNode(ctx)
	if ctx.Err() != nil {
		return timedOut
	}
	if bad != nil {
		return *bad
	}
	timedOut.Node = node
	tmp, err := os.MkdirTemp("", "poimo-browser-")
	if err != nil {
		return BrowserCheck{Reason: BrowserLaunchFailed, Message: err.Error(), Node: node}
	}
	defer os.RemoveAll(tmp)
	// Playwright gives up a little before the limit, so it ends the browser itself.
	inner := limit - limit/10
	cmd := exec.CommandContext(ctx, node, "-", filepath.Join(b.Root(), "node_modules"), b.Executable(), strconv.FormatInt(inner.Milliseconds(), 10))
	cmd.Dir = tmp
	cmd.Env = append(PlaywrightEnv(os.Environ()), "TMPDIR="+tmp) // as in a session, so that it finds what one would
	cmd.Stdin = bytes.NewReader(browserProbe)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	// SIGTERM first: Playwright then ends the browser, which runs in a process group of its own.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = time.Second
	err = cmd.Run()
	var answer struct {
		OK      bool   `json:"ok"`
		Error   string `json:"error"`
		Version string `json:"version"`
	}
	answered := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &answer) == nil
	switch {
	case answered && answer.OK && err == nil:
		return BrowserCheck{Version: answer.Version, Node: node}
	case ctx.Err() != nil:
		return timedOut
	case !answered:
		answer.Error = strings.TrimSpace(stderr.String())
		if answer.Error == "" && err != nil {
			answer.Error = err.Error()
		}
	}
	c := browserFailure(answer.Error)
	c.Node = node
	return c
}

// BrowserEnv is base without what would change the browser Playwright starts or the node that runs it.
func BrowserEnv(base []string) []string {
	return slices.DeleteFunc(slices.Clone(base), func(kv string) bool {
		return strings.HasPrefix(kv, "NODE_OPTIONS=") ||
			(strings.HasPrefix(kv, "PLAYWRIGHT_") && !strings.HasPrefix(kv, "PLAYWRIGHT_DOWNLOAD_HOST="))
	})
}

// playwrightVars are all Playwright and its browser get of poimo-agent's environment. With a DEBUG of Playwright's in it,
// Playwright prints every message it sends the browser, and a passkey's private key is in one: so it is a list of what may
// pass, not of what may not.
var playwrightVars = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TMP", "TEMP", "TZ",
	"LANG", "LANGUAGE", "LC_ALL", "LC_COLLATE", "LC_CTYPE", "LC_MESSAGES", "LC_MONETARY", "LC_NUMERIC", "LC_TIME", "__CF_USER_TEXT_ENCODING",
	// The network.
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "FTP_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "ftp_proxy", "no_proxy",
	"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR",
	// What the browser looks for on a desktop, and its libraries, fonts and sandbox where they are not in the usual place.
	"XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_CONFIG_DIRS", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_DATA_DIRS", "XDG_STATE_HOME",
	"DBUS_SESSION_BUS_ADDRESS", "DBUS_SYSTEM_BUS_ADDRESS", "DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY",
	"LD_LIBRARY_PATH", "DYLD_LIBRARY_PATH", "DYLD_FALLBACK_LIBRARY_PATH", "NIX_LD", "NIX_LD_LIBRARY_PATH",
	"FONTCONFIG_FILE", "FONTCONFIG_PATH", "CHROME_DEVEL_SANDBOX",
	// A node that is a version manager's shim finds the real one with these.
	"NVM_DIR", "FNM_DIR", "FNM_MULTISHELL_PATH", "VOLTA_HOME", "ASDF_DIR", "ASDF_DATA_DIR", "ASDF_NODEJS_VERSION",
	"MISE_DATA_DIR", "MISE_CONFIG_DIR", "MISE_CACHE_DIR", "MISE_NODE_VERSION", "NODENV_ROOT", "NODENV_VERSION",
}

// PlaywrightEnv is what Playwright runs with in a session: of base, only playwrightVars.
func PlaywrightEnv(base []string) []string {
	return slices.DeleteFunc(slices.Clone(base), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return !slices.Contains(playwrightVars, name)
	})
}

// browserFailures tells a failure's reason from what Playwright, Chromium or the loader said. The first match wins.
var browserFailures = []struct {
	reason string
	says   *regexp.Regexp
}{
	{BrowserNotInstalled, regexp.MustCompile(`(?i)executable doesn't exist`)},
	{BrowserLibsMissing, regexp.MustCompile(`(?i)error while loading shared libraries|missing dependencies to run browsers|Library not loaded`)},
	{BrowserSandboxBlocked, regexp.MustCompile(`(?i)No usable sandbox|sandboxing failed|SUID sandbox helper`)},
	{BrowserTimeout, regexp.MustCompile(`(?i)Timeout \d+ms exceeded`)},
}

// browserFailure maps what a failed check said to a reason, with the line that says it.
func browserFailure(said string) BrowserCheck {
	for _, f := range browserFailures {
		if at := f.says.FindStringIndex(said); at != nil {
			start := strings.LastIndexByte(said[:at[0]], '\n') + 1
			return BrowserCheck{Reason: f.reason, Message: shortLine(said[start:])}
		}
	}
	if said == "" {
		said = "the browser's check ended without an answer"
	}
	return BrowserCheck{Reason: BrowserLaunchFailed, Message: shortLine(said)}
}

func shortLine(s string) string {
	return strings.ToValidUTF8(strings.TrimLeft(firstLine(s), "- "), "")
}

// FindNode returns a Node.js that is new enough: the one in PATH or, when that one is gone or too old, the newest one a
// version manager or a package manager keeps in its usual place. Without one, bad says why.
func (b Browser) FindNode(ctx context.Context) (path string, bad *BrowserCheck) {
	old := ""
	for _, node := range b.nodes() {
		version := Version(ctx, node)
		major, ok := nodeMajor(version)
		if !ok {
			continue
		}
		if major >= MinNode {
			return node, nil
		}
		if old == "" {
			old = fmt.Sprintf("%s is %s, and Node.js %d or newer is needed", node, version, MinNode)
		}
	}
	if old != "" {
		return "", &BrowserCheck{Reason: BrowserNodeTooOld, Message: old}
	}
	return "", &BrowserCheck{Reason: BrowserNodeMissing, Message: "node is not in poimo-agent's PATH nor where nvm, fnm, Volta, mise, asdf or Homebrew put it"}
}

// nodes are the node programs to try, in order.
func (b Browser) nodes() []string {
	var out []string
	add := func(path string) {
		if isFile(path) && !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	if path, err := LookPath("node"); err == nil {
		add(path)
	}
	if b.Home != "" {
		for _, versions := range []string{
			".nvm/versions/node/*/bin/node",
			".local/share/fnm/node-versions/*/installation/bin/node",
			"Library/Application Support/fnm/node-versions/*/installation/bin/node",
			".local/share/mise/installs/node/*/bin/node",
			".asdf/installs/nodejs/*/bin/node",
			".volta/tools/image/node/*/bin/node",
		} {
			found, _ := filepath.Glob(filepath.Join(globQuote(b.Home), versions))
			slices.SortFunc(found, func(x, y string) int { return slices.Compare(versionIn(y), versionIn(x)) })
			for _, path := range found {
				add(path)
			}
		}
	}
	for _, path := range systemNodes {
		add(path)
	}
	return out
}

// systemNodes are where package managers put node; tests replace them.
var systemNodes = []string{"/opt/homebrew/bin/node", "/usr/local/bin/node", "/usr/bin/node"}

var nodeVersionFormat = regexp.MustCompile(`\bv?(\d+)\.(\d+)\.(\d+)\b`)

// versionIn is the last version in a path or in `node --version`, as numbers.
func versionIn(s string) []int {
	all := nodeVersionFormat.FindAllStringSubmatch(s, -1)
	if len(all) == 0 {
		return nil
	}
	var out []int
	for _, part := range all[len(all)-1][1:] {
		n, _ := strconv.Atoi(part)
		out = append(out, n)
	}
	return out
}

func nodeMajor(version string) (int, bool) {
	v := versionIn(version)
	if len(v) == 0 {
		return 0, false
	}
	return v[0], true
}

// BrowserReasonText is a reason as people read it.
func BrowserReasonText(reason string) string {
	switch reason {
	case BrowserNotInstalled:
		return "not installed"
	case BrowserNodeMissing:
		return "Node.js is not installed"
	case BrowserNodeTooOld:
		return "Node.js is too old"
	case BrowserLibsMissing:
		return "the system lacks libraries the browser needs"
	case BrowserSandboxBlocked:
		return "the system blocks the browser's sandbox"
	case BrowserTimeout:
		return "the browser did not answer in time"
	case BrowserChromeUnavailable:
		return "the person's Chrome cannot be used"
	}
	return "the browser does not start"
}

// BrowserHint is what to do about a check that failed. program is how to call poimo-agent for this profile, one of
// its commands following: `poimo-agent browser` or `poimo-agent browser --profile x`.
func (b Browser) BrowserHint(c BrowserCheck, program string) string {
	switch c.Reason {
	case "":
		return ""
	case BrowserNodeMissing, BrowserNodeTooOld:
		return fmt.Sprintf("install Node.js %d or newer (https://nodejs.org)", MinNode)
	case BrowserLibsMissing:
		node := c.Node
		if node == "" {
			node = "node"
		}
		return fmt.Sprintf("sudo %s %s install-deps chromium-headless-shell", shellQuote(node), shellQuote(filepath.Join(b.Root(), "node_modules", "playwright-core", "cli.js")))
	case BrowserSandboxBlocked:
		return fmt.Sprintf("%s apparmor | sudo tee /etc/apparmor.d/%s >/dev/null && sudo apparmor_parser -r /etc/apparmor.d/%s (lets this browser, and nothing else, use its sandbox)", program, b.Name, b.Name)
	case BrowserChromeUnavailable:
		return "open Chrome on this machine, with the Claude extension signed in to the same claude.ai account as Claude Code and no other computer's Chrome connected; or stop using it: " + program + " chrome off"
	case BrowserTimeout:
		return "try again when the machine is less busy: " + program + " check"
	}
	return program + " install"
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// AppArmorProfile lets the QA browser, and no other program, make the user namespaces its sandbox needs, where the
// system keeps them from programs without a profile (Ubuntu 23.10 and later). It is the profile Ubuntu ships for Chrome,
// for this folder's browser, so the sandbox stays on.
func (b Browser) AppArmorProfile() (string, error) {
	dir, err := filepath.EvalSymlinks(b.Dir) // AppArmor matches the real path
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("the QA browser is not installed: run `poimo-agent browser install` first")
	}
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(dir, "\"\\*?[]{}^@\n") {
		return "", fmt.Errorf("the path %s has characters an AppArmor profile gives a meaning to: write the profile by hand", dir)
	}
	return fmt.Sprintf(`# Lets poimo-agent's QA browser keep its sandbox on. Printed by poimo-agent browser apparmor.
abi <abi/4.0>,
include <tunables/global>

profile %s "%s/*/browsers/*/*/{chrome-headless-shell,headless_shell}" flags=(unconfined) {
  userns,
}
`, b.Name, dir), nil
}
