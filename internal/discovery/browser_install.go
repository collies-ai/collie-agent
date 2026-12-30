package discovery

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// The packages `browser install` downloads: exact versions, with the hash npm checks each one against.
var (
	//go:embed qabrowser/package.json
	browserPackage []byte
	//go:embed qabrowser/package-lock.json
	browserLock []byte
)

const (
	browserStaging = ".installing"
	browserOld     = ".replaced"
	browserLocked  = "install.lock"
)

// Install downloads the pinned Playwright MCP server and its Chromium headless shell into Root, writing what npm and
// Playwright say to out. It works in a folder next to Root and moves it into place when it is complete, so an install
// that fails or is stopped leaves the browser that was there. Only `poimo-agent browser install` calls it: poimo-agent
// downloads nothing by itself.
func (b Browser) Install(ctx context.Context, out io.Writer) error {
	node, bad := b.FindNode(ctx)
	if bad != nil {
		return errors.New(bad.Message)
	}
	npm := filepath.Join(filepath.Dir(node), "npm")
	if !isFile(npm) {
		var err error
		if npm, err = LookPath("npm"); err != nil {
			return fmt.Errorf("npm is neither next to %s nor in PATH", node)
		}
	}
	if err := os.MkdirAll(b.Dir, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(b.Dir, browserLocked), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close() // releases the lock
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another `poimo-agent browser install` is running")
	}

	staging, old := filepath.Join(b.Dir, browserStaging), filepath.Join(b.Dir, browserOld)
	for _, left := range []string{staging, old} {
		if err := os.RemoveAll(left); err != nil {
			return err
		}
	}
	if err := os.Mkdir(staging, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(staging) // gone once moved
	for name, content := range map[string][]byte{"package.json": browserPackage, "package-lock.json": browserLock} {
		if err := os.WriteFile(filepath.Join(staging, name), content, 0o600); err != nil {
			return err
		}
	}
	env := append(BrowserEnv(os.Environ()), "PATH="+filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"),
		"PLAYWRIGHT_BROWSERS_PATH="+filepath.Join(staging, "browsers"))
	run := func(what, program string, args ...string) error {
		cmd := exec.CommandContext(ctx, program, args...)
		cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = staging, env, out, out
		// A process group of its own, so stopping the install stops the download too.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
		cmd.WaitDelay = 5 * time.Second
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return errors.New("the install was stopped")
			}
			return fmt.Errorf("%s: %w", what, err)
		}
		return nil
	}
	if err := run("npm could not install Playwright", npm, "ci", "--ignore-scripts", "--no-audit", "--no-fund"); err != nil {
		return err
	}
	if err := run("Playwright could not download its browser", node, filepath.Join(staging, "node_modules", "playwright-core", "cli.js"), "install", "--only-shell", "chromium"); err != nil {
		return err
	}
	if browserIn(staging) == "" {
		return errors.New("Playwright downloaded no browser this poimo-agent knows")
	}

	if err := os.Rename(b.Root(), old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(staging, b.Root()); err != nil {
		_ = os.Rename(old, b.Root())
		return err
	}
	// The versions earlier poimo-agents installed are of no more use.
	entries, _ := os.ReadDir(b.Dir)
	for _, e := range entries {
		if e.IsDir() && e.Name() != PlaywrightMCPVersion && (e.Name() == browserOld || nodeVersionFormat.MatchString(e.Name())) {
			_ = os.RemoveAll(filepath.Join(b.Dir, e.Name()))
		}
	}
	return nil
}
