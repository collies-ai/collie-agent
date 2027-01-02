package discovery

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func putFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// fakeNode makes node (a shell script) the only one this machine has, in PATH and nowhere else.
func fakeNode(t *testing.T, script string) string {
	t.Helper()
	node := filepath.Join(t.TempDir(), "node")
	putFile(t, node, "#!/bin/sh\n[ \"$1\" = --version ] && { echo v24.13.0; exit; }\n"+script, 0o755)
	onlyNode(t, node)
	return node
}

func onlyNode(t *testing.T, node string) {
	t.Helper()
	look, system := LookPath, systemNodes
	t.Cleanup(func() { LookPath, systemNodes = look, system })
	systemNodes = nil
	LookPath = func(name string) (string, error) {
		if name == "node" && node != "" {
			return node, nil
		}
		return "", errors.New("not found")
	}
}

// installedBrowser is a browser folder as `browser install` leaves it, with nothing real in it.
func installedBrowser(t *testing.T) Browser {
	t.Helper()
	b := Browser{Dir: filepath.Join(t.TempDir(), "browser"), Name: "poimo-agent-browser", Home: t.TempDir()}
	putFile(t, b.MCPServer(), "", 0o644)
	putFile(t, filepath.Join(b.Root(), "node_modules", "playwright-core", "package.json"), "{}", 0o644)
	putFile(t, filepath.Join(b.Root(), "browsers", "chromium_headless_shell-1259", "chrome-headless-shell-linux64", "chrome-headless-shell"), "", 0o755)
	return b
}

// What Playwright 1.67.0-alpha-2026-12-17 answered on Ubuntu 26.04 for each failure (T5658).
const (
	saysSandbox = `browserType.launch: Target page, context or browser has been closed\nBrowser logs:\nChromium sandboxing failed!\n  - [pid=1][err] FATAL:zygote_host_impl_linux.cc:145] No usable sandbox!`
	saysLibs    = `browserType.launch: Target page, context or browser has been closed\nBrowser logs:\n\n<launched> pid=1\n[pid=1][err] /b/chrome-headless-shell: error while loading shared libraries: libnspr4.so: cannot open shared object file`
	saysTimeout = `browserType.launch: Timeout 15000ms exceeded.\nCall log:\n  - <launched> pid=1`
	saysMissing = `browserType.launch: Failed to launch chromium because executable doesn't exist at /b/chrome-headless-shell`
	saysOther   = `browserType.launch: Target page, context or browser has been closed\nBrowser logs:\n\n<launched> pid=1`
)

func TestBrowserCheckReasons(t *testing.T) {
	fails := func(said string) string {
		return "cat >/dev/null\ncat <<'EOF'\n{\"ok\":false,\"error\":\"" + said + "\"}\nEOF\nexit 1\n"
	}
	for _, c := range []struct{ name, node, reason, message string }{
		{"works", `cat >/dev/null; echo '{"ok":true,"version":"160.0"}'`, "", ""},
		{"sandbox", fails(saysSandbox), BrowserSandboxBlocked, "Chromium sandboxing failed!"},
		{"libraries", fails(saysLibs), BrowserLibsMissing, "libnspr4.so"},
		{"playwright's own time limit", fails(saysTimeout), BrowserTimeout, "Timeout"},
		{"browser gone", fails(saysMissing), BrowserNotInstalled, "doesn't exist"},
		{"other", fails(saysOther), BrowserLaunchFailed, "has been closed"},
		{"node breaks", "cat >/dev/null; echo 'Error: Cannot find module' >&2; exit 1", BrowserLaunchFailed, "Cannot find module"},
		{"no answer", "cat >/dev/null", BrowserLaunchFailed, "without an answer"},
		// It answered ok and then failed: closing the browser did not work.
		{"ok but exit 1", `cat >/dev/null; echo '{"ok":true}'; exit 1`, BrowserLaunchFailed, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := installedBrowser(t)
			node := fakeNode(t, c.node)
			got := b.Check(context.Background(), 10*time.Second)
			if got.Reason != c.reason || !strings.Contains(got.Message, c.message) || got.Node != node {
				t.Errorf("Check = %+v, want reason %q with %q", got, c.reason, c.message)
			}
			if c.reason != "" && b.BrowserHint(got, "poimo-agent browser") == "" {
				t.Error("no hint")
			}
		})
	}
}

func TestBrowserCheckStopsAtItsLimit(t *testing.T) {
	b := installedBrowser(t)
	fakeNode(t, "exec sleep 60")
	start := time.Now()
	got := b.Check(context.Background(), 300*time.Millisecond)
	if got.Reason != BrowserTimeout || time.Since(start) > 10*time.Second {
		t.Errorf("Check = %+v after %s", got, time.Since(start))
	}
}

// A node wrapper whose child keeps the output open does not hold the check past its limit, and is not left running.
func TestBrowserCheckStopsAtItsLimitWhileLookingForNode(t *testing.T) {
	b := installedBrowser(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	node := filepath.Join(t.TempDir(), "node")
	putFile(t, node, "#!/bin/sh\nsleep 30 &\necho $! > "+pidFile+"\nwait\n", 0o755)
	onlyNode(t, node)
	start := time.Now()
	got := b.Check(context.Background(), 500*time.Millisecond)
	if took := time.Since(start); got.Reason != BrowserTimeout || took > 5*time.Second {
		t.Errorf("Check = %+v after %s", got, took)
	}
	text, _ := os.ReadFile(pidFile)
	pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatalf("the child did not start: %v", err)
	}
	for end := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the wrapper's child still runs")
		}
	}
}

// A wrapper that answers and leaves a child holding the output gives its version all the same.
func TestVersionOfAWrapperThatLeavesAChild(t *testing.T) {
	node := filepath.Join(t.TempDir(), "node")
	putFile(t, node, "#!/bin/sh\nsleep 8 &\necho v24.13.0\n", 0o755)
	start := time.Now()
	if got := cliVersion(context.Background(), node); got != "v24.13.0" || time.Since(start) > 4*time.Second {
		t.Errorf("version %q after %s", got, time.Since(start))
	}
}

func TestBrowserCheckAsksForTheSandbox(t *testing.T) {
	if !bytes.Contains(browserProbe, []byte("chromiumSandbox: true")) || bytes.Contains(browserProbe, []byte("no-sandbox")) {
		t.Error("the probe must start the browser with its sandbox: Playwright leaves it off by default")
	}
}

func TestBrowserCheckWithNothingInstalledStartsNothing(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	node := filepath.Join(t.TempDir(), "node")
	putFile(t, node, "#!/bin/sh\ntouch "+ran+"\n", 0o755)
	onlyNode(t, node)
	b := Browser{Dir: filepath.Join(t.TempDir(), "browser")}
	if got := b.Check(context.Background(), time.Second); got.Reason != BrowserNotInstalled {
		t.Errorf("Check = %+v", got)
	}
	if isFile(ran) {
		t.Error("node was started")
	}
	if _, err := os.Stat(b.Dir); !os.IsNotExist(err) {
		t.Error("the check made the browser's folder")
	}
}

func TestFindNode(t *testing.T) {
	old := Version
	t.Cleanup(func() { Version = old })
	// Each fake node's version is the one in its path.
	Version = func(_ context.Context, path string) string {
		if v := nodeVersionFormat.FindString(path); v != "" {
			return v
		}
		return "v18.20.0"
	}
	b := installedBrowser(t)
	nvm := func(v string) string { return filepath.Join(b.Home, ".nvm/versions/node", v, "bin/node") }

	// PATH names an nvm version that was removed.
	onlyNode(t, nvm("v20.1.0"))
	if got := b.Check(context.Background(), time.Second); got.Reason != BrowserNodeMissing {
		t.Errorf("no node: %+v", got)
	}
	putFile(t, nvm("v9.0.0"), "", 0o755)
	if got := b.Check(context.Background(), time.Second); got.Reason != BrowserNodeTooOld || !strings.Contains(got.Message, "v9.0.0") {
		t.Errorf("only an old node: %+v", got)
	}
	putFile(t, nvm("v22.3.0"), "", 0o755)
	putFile(t, nvm("v22.11.0"), "", 0o755)
	if got, bad := b.FindNode(context.Background()); bad != nil || got != nvm("v22.11.0") {
		t.Errorf("FindNode = %q, %+v, want the newest", got, bad)
	}
	// An old node in PATH does not hide a good one, and a good one in PATH wins.
	path := filepath.Join(t.TempDir(), "node")
	putFile(t, path, "", 0o755)
	onlyNode(t, path)
	if got, _ := b.FindNode(context.Background()); got != nvm("v22.11.0") {
		t.Errorf("with an old node in PATH: %q", got)
	}
	onlyNode(t, nvm("v22.3.0"))
	if got, _ := b.FindNode(context.Background()); got != nvm("v22.3.0") {
		t.Errorf("with a good node in PATH: %q", got)
	}
}

func TestBrowserInstall(t *testing.T) {
	b := Browser{Dir: filepath.Join(t.TempDir(), "browser"), Home: t.TempDir()}
	// node stands in for Playwright's installer, npm for the packages.
	node := fakeNode(t, `[ "$2 $3 $4" = "install --only-shell chromium" ] || exit 9
d="$PLAYWRIGHT_BROWSERS_PATH/chromium_headless_shell-1/linux"; mkdir -p "$d"; touch "$d/headless_shell"
`)
	npm := filepath.Join(filepath.Dir(node), "npm")
	putFile(t, npm, `#!/bin/sh
[ "$1" = ci ] && grep -q '"@playwright/mcp": "`+PlaywrightMCPVersion+`"' package.json && grep -q sha512 package-lock.json || exit 9
mkdir -p node_modules/@playwright/mcp node_modules/playwright-core
touch node_modules/@playwright/mcp/cli.js; echo '{}' > node_modules/playwright-core/package.json
`, 0o755)
	putFile(t, filepath.Join(b.Dir, "0.0.12", "x"), "", 0o644)
	var out bytes.Buffer
	if err := b.Install(context.Background(), &out); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if !b.Installed() {
		t.Fatal("not installed")
	}
	entries, _ := os.ReadDir(b.Dir)
	if len(entries) != 2 { // the version and the lock
		t.Errorf("left in the folder: %v", entries)
	}

	// A download that fails leaves the browser that was there.
	putFile(t, npm, "#!/bin/sh\nexit 1\n", 0o755)
	if err := b.Install(context.Background(), &out); err == nil || !strings.Contains(err.Error(), "npm") {
		t.Errorf("Install = %v", err)
	}
	if !b.Installed() {
		t.Error("a failed install removed the browser")
	}
}

func TestAppArmorProfile(t *testing.T) {
	b := installedBrowser(t)
	got, err := b.AppArmorProfile()
	dir, _ := filepath.EvalSymlinks(b.Dir)
	if err != nil || !strings.Contains(got, `profile poimo-agent-browser "`+dir+`/*/browsers/*/*/{chrome-headless-shell,headless_shell}"`) || !strings.Contains(got, "userns,") {
		t.Errorf("%v:\n%s", err, got)
	}
	if _, err := (Browser{Dir: filepath.Join(t.TempDir(), "none")}).AppArmorProfile(); err == nil {
		t.Error("a profile for a browser that is not installed")
	}
}

func TestPlaywrightGetsOnlyWhatItNeeds(t *testing.T) {
	got := PlaywrightEnv([]string{"PATH=/bin", "DEBUG=pw:protocol", "HTTPS_PROXY=http://proxy", "no_proxy=x=y", "DEBUG_FILE=/tmp/x", "PWDEBUG=1", "NODE_OPTIONS=--inspect", "POIMO_QA_TOKEN=t", "HOME=/h", "NODE_DEBUG=net"})
	if strings.Join(got, " ") != "PATH=/bin HTTPS_PROXY=http://proxy no_proxy=x=y HOME=/h" {
		t.Errorf("it gets %q", got)
	}
}
