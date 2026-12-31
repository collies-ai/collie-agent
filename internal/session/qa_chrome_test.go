package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/dispatch"
)

// In the person's Chrome a session has the same limits, no account and no Playwright, whatever the owner switches after it starts.
func TestAQASessionInThePersonsChrome(t *testing.T) {
	m, _, out, _ := qaEnv(t)
	m.QA.Browser.Dir += "-gone" // not needed
	on := true
	m.QA.OwnChrome = func() bool { return on }
	m.MaxConcurrency = 3
	t.Setenv("FAKE_STAY", "1")
	if err := m.Start(context.Background(), inChrome(qaSession(1, "shop", "web", "web")), nil); err != nil {
		t.Fatal(err)
	}
	fakeBrowserPid(t, out, "1")
	got, work := filepath.Join(out, "1"), ScratchPath(filepath.Join(m.Dir, "1"))
	args := strings.Split(read(t, filepath.Join(got, "args")), "\n")
	if !slices.Contains(args, "--chrome") || slices.Contains(args, "--no-chrome") {
		t.Errorf("arguments %q", args)
	}
	for flag, want := range map[string]string{
		"--permission-mode": "dontAsk", "--setting-sources": "", "--tools": "Read",
		"--allowedTools": "mcp__poimo_agent,mcp__claude-in-chrome,mcp__poimo_screenshots,Read(/" + work + "/**)," + claudeToolResultsRule(argAfter(args, "--session-id")),
	} {
		if v := argAfter(args, flag); v != want {
			t.Errorf("%s %q, want %q", flag, v, want)
		}
	}
	denied := strings.Split(argAfter(args, "--disallowedTools"), ",")
	for _, tool := range []string{"Bash", "Write", "Edit", "mcp__claude-in-chrome__javascript_tool", "mcp__claude-in-chrome__select_browser", "mcp__claude-in-chrome__switch_browser",
		"mcp__claude-in-chrome__file_upload", "mcp__claude-in-chrome__upload_image", "mcp__claude-in-chrome__gif_creator"} {
		if !slices.Contains(denied, tool) {
			t.Errorf("%s is not denied", tool)
		}
	}
	for _, want := range []string{"save_to_disk: true", "close every tab you opened", "call pass_task with what happened", "https://web.example.com", "If claim_task returns no test_accounts: there is no test account here",
		"If claim_task returns test_accounts, do not sign in with them here", "call pass_task and say that the task names test accounts"} {
		if !strings.Contains(strings.Join(args, "\n"), want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}
	if mcp := read(t, filepath.Join(got, "mcp.json")); strings.Contains(mcp, "playwright") || !strings.Contains(mcp, "poimo_screenshots") {
		t.Errorf("MCP servers: %s", mcp)
	}
	if _, err := os.Stat(filepath.Join(got, "secrets")); err == nil {
		t.Error("it was given the test account")
	}
	environ := read(t, filepath.Join(got, "env"))
	if !strings.Contains(environ, "TMPDIR="+work+"\n") || strings.Contains(environ+strings.Join(args, "\n"), qaPassword) || strings.Contains(environ, qaUser) {
		t.Errorf("environment:\n%s", environ)
	}

	// Turning it off does not touch the one that runs.
	on = false
	m.Stop(1, "enough")
	m.Wait()
}

// inChrome is a session whose offer was checked with the person's Chrome.
func inChrome(s dispatch.Session) dispatch.Session {
	s.Chrome = true
	return s
}

// The browser is the one the offer was checked with, and the person's Chrome only while they still let it.
func TestTheOwnerSwitchesAfterTheOfferWasChecked(t *testing.T) {
	m, _, out, logs := qaEnv(t)
	m.QA.OwnChrome = func() bool { return true }
	run(t, m, qaSession(1, "shop", "web", "web"))
	if args := strings.Split(read(t, filepath.Join(out, "1", "args")), "\n"); !slices.Contains(args, "--no-chrome") || slices.Contains(args, "--chrome") {
		t.Errorf("turned on after the check: arguments %q", args)
	}
	for id, own := range map[int64]func() bool{2: func() bool { return false }, 3: nil} {
		m.QA.OwnChrome = own
		run(t, m, inChrome(qaSession(id, "shop", "web", "web")))
		if _, err := os.Stat(filepath.Join(out, fmt.Sprint(id), "args")); err == nil {
			t.Error("turned off after the check: the agent was started")
		}
	}
	if !strings.Contains(logs.String(), "turned off QA in their own Chrome") {
		t.Errorf("log:\n%s", logs)
	}
}

// The app's address goes to the model, so one written by hand in qa.json with a password in it does not.
func TestAnAddressWithAPasswordIsNotGivenToASessionInChrome(t *testing.T) {
	for _, address := range []string{"https://ana:s3cret-pw@web.example.com", "file:///etc/passwd", "javascript:alert(1)"} {
		m, _, out, logs := qaEnv(t)
		m.QA.OwnChrome = func() bool { return true }
		m.QA.Accounts = func() ([]config.QAAccount, error) {
			return []config.QAAccount{{Project: "shop", AppURL: address, Username: qaUser, Password: qaPassword}}, nil
		}
		run(t, m, inChrome(qaSession(1, "shop", "web", "web")))
		if _, err := os.Stat(filepath.Join(out, "1", "args")); err == nil {
			t.Errorf("%s: the agent was started", address)
		}
		if strings.Contains(logs.String(), address) || !strings.Contains(logs.String(), "the app's address must") {
			t.Errorf("%s: log:\n%s", address, logs)
		}
	}
}

func TestScreenshotsChromeSaved(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	dir, shots := filepath.Join(base, "work"), "claude-chrome-screenshots-Ab3_x"
	jpeg := []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01")
	for _, path := range []string{filepath.Join(dir, shots, "screenshot-1.jpg"), filepath.Join(dir, shots, "deep", "a.jpg"), filepath.Join(dir, "other", "a.jpg"), filepath.Join(base, "out", "a.jpg")} {
		_ = os.MkdirAll(filepath.Dir(path), 0o700)
		if err := os.WriteFile(path, jpeg, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{
		filepath.Join(dir, shots, "link.jpg"):                 filepath.Join(base, "out", "a.jpg"),
		filepath.Join(dir, shots, "near.jpg"):                 "screenshot-1.jpg",
		filepath.Join(dir, "claude-chrome-screenshots-out"):   filepath.Join(base, "out"),
		filepath.Join(dir, "claude-chrome-screenshots-other"): "other",
	} {
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	}
	q := QAUploadServer{Dir: dir}
	for name, ok := range map[string]bool{
		shots + "/screenshot-1.jpg":                   true,
		filepath.Join(dir, shots, "screenshot-1.jpg"): true,
		shots + "/link.jpg":                           false,
		shots + "/near.jpg":                           false,
		shots + "/deep/a.jpg":                         false,
		shots + "/deep":                               false,
		shots:                                         false,
		shots + "/../../out/a.jpg":                    false,
		"claude-chrome-screenshots-out/a.jpg":         false,
		"claude-chrome-screenshots-other/a.jpg":       false,
		"other/a.jpg":                                 false,
		"claude-chrome-screenshots-none/a.jpg":        false,
		"../work/" + shots + "/screenshot-1.jpg":      false,
		filepath.Join(base, "out", "a.jpg"):           false,
	} {
		_, kind, err := q.screenshot(name)
		if (err == nil) != ok || (ok && kind != "image/jpeg") {
			t.Errorf("%s: %q, %v", name, kind, err)
		}
	}
}
