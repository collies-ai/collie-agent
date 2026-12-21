package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"time"
)

// LoginTimeout bounds one login check: a CLI that hangs (a network refresh that never answers) is unknown, not failed.
const LoginTimeout = 20 * time.Second

// Login statuses a LoginCheck can have.
const (
	LoginOK      = "ok"
	LoginFailed  = "failed"
	LoginUnknown = "unknown"
)

// LoginCheck is what an agent CLI's own login check said: ok, failed (with what it said) or unknown (the check could
// not run or timed out; Message says why).
type LoginCheck struct {
	Status  string
	Message string
}

// CheckLogin asks the agent's CLI whether it is logged in, with the command that makes no model call and spends no
// tokens: `claude auth status` (JSON, loggedIn), `codex login status` (exit 0 when it has a stored login) and
// `grok whoami --format json` (grokLogin) and `agy login --status` (agyLogin). It never
// reads the stored credentials and keeps nothing of the output but a short reason when the login failed.
//
// Neither of the first two can be trusted alone to say a failed login works again (G286, T2376): codex only reads the stored login and
// never refreshes it, so an expired refresh token still answers ok; claude refreshes, and the first check after a
// failed refresh still answers ok. The caller applies those rules (agent/auth.go).
func CheckLogin(ctx context.Context, agent string) LoginCheck {
	var args []string
	switch agent {
	case "claude":
		args = []string{"auth", "status"}
	case "codex":
		args = []string{"login", "status"}
	case Grok, Agy:
		// grokLogin and agyLogin, below
	default:
		return LoginCheck{Status: LoginUnknown, Message: "no login check for " + agent}
	}
	path, err := LookPath(agent)
	if err != nil {
		return LoginCheck{Status: LoginUnknown, Message: agent + " is not installed"}
	}
	switch agent {
	case Grok:
		return grokLogin(ctx, path)
	case Agy:
		return agyLogin(ctx, path)
	}
	ctx, cancel := context.WithTimeout(ctx, LoginTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return LoginCheck{Status: LoginUnknown, Message: agent + " " + strings.Join(args, " ") + " did not answer in " + LoginTimeout.String()}
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return LoginCheck{Status: LoginUnknown, Message: err.Error()}
	}
	if agent == "claude" {
		return claudeLogin(out, err == nil)
	}
	return codexLogin(out, err == nil)
}

// claudeLogin reads `claude auth status`: exit 0 with loggedIn true is ok; loggedIn false (exit 1) is failed.
func claudeLogin(out []byte, exited0 bool) LoginCheck {
	var st struct {
		LoggedIn   *bool  `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
	}
	if json.Unmarshal(out, &st) != nil || st.LoggedIn == nil {
		if exited0 {
			return LoginCheck{Status: LoginUnknown, Message: "claude auth status answered something poimo-agent cannot read"}
		}
		return LoginCheck{Status: LoginFailed, Message: "claude auth status: " + outLine(out)}
	}
	if *st.LoggedIn && exited0 {
		return LoginCheck{Status: LoginOK}
	}
	return LoginCheck{Status: LoginFailed, Message: "claude is not logged in (claude auth status)"}
}

// codexLogin reads `codex login status`: exit 0 ("Logged in using ChatGPT", "API key configured") is ok, exit 1 ("Not
// logged in", "Error checking login status") failed. Its ok line can show a masked API key: it is never kept.
func codexLogin(out []byte, exited0 bool) LoginCheck {
	if exited0 {
		return LoginCheck{Status: LoginOK}
	}
	return LoginCheck{Status: LoginFailed, Message: "codex login status: " + outLine(out)}
}

// outLine is the first line of out, or "no output".
func outLine(out []byte) string {
	if l := firstLine(string(out)); l != "" {
		return l
	}
	return "no output"
}
