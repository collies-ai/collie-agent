package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Grok Build (formerly Cursor CLI), as collie names it and as people read it.
const (
	Grok      = "grok"
	GrokLabel = "Grok Build (formerly Cursor CLI)"
)

// IsGrokVersion says whether line, the first line a program printed for --version, is Grok Build's ("grok 2.0.21
// (…)"). Other programs are called grok too, so the file's name says nothing.
func IsGrokVersion(line string) bool { return strings.HasPrefix(line, "grok ") }

// GrokEnv is the environment every grok process poimo-agent starts gets: base without any GROK_ variable (an inherited
// GROK_FOLDER_TRUST=0 or GROK_AGENT_HOST_HOSTED_MCP=1 would undo a session's limits), with GROK_HOME at home, a folder
// of poimo-agent's, the person's login, and the account's connectors off. Grok keeps its config, sessions and logs in
// GROK_HOME, so the person's own ~/.grok is left alone but for their login, which Grok refreshes in place.
func GrokEnv(base []string, home string) []string {
	out := make([]string, 0, len(base)+3)
	for _, kv := range base {
		if !strings.HasPrefix(kv, "GROK_") {
			out = append(out, kv)
		}
	}
	return append(out, "GROK_HOME="+home, "GROK_AUTH_PATH="+GrokAuthPath(), "GROK_AGENT_HOST_HOSTED_MCP=0")
}

// GrokAuthPath is where the person's grok keeps its login: $GROK_AUTH_PATH, or auth.json in $GROK_HOME or ~/.grok.
// poimo-agent never opens it.
func GrokAuthPath() string {
	if p := os.Getenv("GROK_AUTH_PATH"); p != "" {
		return p
	}
	if dir := os.Getenv("GROK_HOME"); dir != "" {
		return filepath.Join(dir, "auth.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".grok", "auth.json")
}

// grokLogin asks `grok whoami --format json`, which makes no model call. Only a clear isAuthenticated true is signed
// in (D688): it exits 0 signed out too, and whatever else it answers, or no answer in time, is not signed in.
func grokLogin(ctx context.Context, path string) LoginCheck {
	if v := Version(ctx, path); !IsGrokVersion(v) {
		return LoginCheck{Status: LoginUnknown, Message: path + " is not Grok Build"}
	}
	home, err := os.MkdirTemp("", "poimo-grok-")
	if err != nil {
		return LoginCheck{Status: LoginUnknown, Message: err.Error()}
	}
	defer os.RemoveAll(home)
	ctx, cancel := context.WithTimeout(ctx, LoginTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "whoami", "--format", "json")
	cmd.Dir = home
	cmd.Env = GrokEnv(os.Environ(), home)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return LoginCheck{Status: LoginFailed, Message: "grok whoami did not answer in " + LoginTimeout.String()}
	}
	var who struct {
		IsAuthenticated *bool `json:"isAuthenticated"`
	}
	// What it printed is not kept: it can hold the person's name and email.
	switch jsonErr := json.Unmarshal(out, &who); {
	case jsonErr != nil || who.IsAuthenticated == nil:
		return LoginCheck{Status: LoginFailed, Message: "grok whoami answered something poimo-agent cannot read"}
	case !*who.IsAuthenticated:
		return LoginCheck{Status: LoginFailed, Message: "grok is not signed in (grok whoami)"}
	case err != nil:
		return LoginCheck{Status: LoginFailed, Message: fmt.Sprintf("grok whoami failed: %v", err)}
	}
	return LoginCheck{Status: LoginOK}
}
