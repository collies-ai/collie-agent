package discovery

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// Antigravity's CLI, as collie names it and as people read it.
const (
	Agy      = "agy"
	AgyLabel = "Antigravity"
)

// agySSH is the SSH_CONNECTION agy gets when the person's login is in its file token store: agy reads that store only
// when it believes it runs over SSH, and tries the system keyring otherwise (measured with agy 1.6.1, T4437).
const agySSH = "127.0.0.1 1 127.0.0.1 22"

// agyLoginFile matches the files of agy's login, in ~/.gemini and ~/.gemini/antigravity-cli: the token of the file
// store (…-oauth-token-unified) and the empty marker that says a sign-in happened (…-unified-session), without which
// agy looks neither in the file store nor in the macOS keychain. Never the MCP servers' own OAuth tokens.
var agyLoginFile = regexp.MustCompile(`^(antigravity|jetski-standalone)(-oauth-token(-unified)?(-session)?|-unified-session)$`)

// agyLoginDirs are the folders of the person's home agy keeps its login in.
var agyLoginDirs = []string{".gemini", filepath.Join(".gemini", "antigravity-cli")}

// AgyLoginFiles are the files of the person's agy login under home (relative to it), and whether one of them is a
// token of agy's file store (a sign-in made over SSH, or on a machine without a keyring).
func AgyLoginFiles(home string) (files []string, fileStore bool) {
	for _, dir := range agyLoginDirs {
		entries, err := os.ReadDir(filepath.Join(home, dir))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.Type().IsRegular() || !agyLoginFile.MatchString(e.Name()) {
				continue
			}
			files = append(files, filepath.Join(dir, e.Name()))
			fileStore = fileStore || strings.Contains(e.Name(), "-oauth-token")
		}
	}
	return files, fileStore
}

// AgyEnv is the environment of an agy process poimo-agent starts: base with HOME at home (agy has no variable for its
// config folder: it keeps it in $HOME/.gemini) and, when the person's login is in agy's file store, an SSH_CONNECTION
// so agy reads it. An SSH_ variable base already has is kept.
func AgyEnv(base []string, home string, fileStore bool) []string {
	out := make([]string, 0, len(base)+2)
	ssh := false
	for _, kv := range base {
		if strings.HasPrefix(kv, "HOME=") {
			continue
		}
		ssh = ssh || strings.HasPrefix(kv, "SSH_CONNECTION=") || strings.HasPrefix(kv, "SSH_CLIENT=") || strings.HasPrefix(kv, "SSH_TTY=")
		out = append(out, kv)
	}
	out = append(out, "HOME="+home)
	if fileStore && !ssh {
		out = append(out, "SSH_CONNECTION="+agySSH)
	}
	return out
}

// AgyLoginCommand is how a person signs agy in: with --no-browser where no browser can open (over SSH, or a Linux
// machine without a display), which prints the sign-in URL and reads the code back.
func AgyLoginCommand() string {
	headless := os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != ""
	if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		headless = true
	}
	if headless {
		return "agy login --no-browser"
	}
	return "agy login"
}

// agyLogin asks `agy login --status`, which makes no model call: exit 0 ("Signed in as …") is signed in, exit 1 ("not
// signed in") is not. It runs with the person's home, and with SSH_CONNECTION when their login is in the file store.
func agyLogin(ctx context.Context, path string) LoginCheck {
	home, _ := os.UserHomeDir()
	_, fileStore := AgyLoginFiles(home)
	ctx, cancel := context.WithTimeout(ctx, LoginTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "login", "--status")
	cmd.Env = AgyEnv(os.Environ(), home, fileStore)
	cmd.Stdin = eofReader{} // a sign-in prompt must never wait for input
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return LoginCheck{Status: LoginUnknown, Message: "agy login --status did not answer in " + LoginTimeout.String()}
	}
	var exit *exec.ExitError
	switch {
	case err == nil && strings.Contains(string(out), "Signed in"):
		return LoginCheck{Status: LoginOK}
	case err == nil:
		return LoginCheck{Status: LoginUnknown, Message: "agy login --status answered something poimo-agent cannot read"}
	case errors.As(err, &exit):
		// What it printed is not kept when it could hold the person's email: only its "not signed in".
		return LoginCheck{Status: LoginFailed, Message: "agy is not signed in (agy login --status)"}
	}
	return LoginCheck{Status: LoginUnknown, Message: err.Error()}
}

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }
