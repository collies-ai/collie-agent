package discovery

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// chromeServer is a claude whose Chrome server gives this result to list_connected_browsers.
func chromeServer(result string) string {
	return `#!/bin/sh
[ "$*" = --claude-in-chrome-mcp ] || exit 9
read -r line; echo '{"jsonrpc":"2.0","method":"notifications/message"}'; echo '{"result":{"protocolVersion":"2025-06-18"},"jsonrpc":"2.0","id":1}'
read -r line; read -r line
case "$line" in *list_connected_browsers*) ;; *) exit 9;; esac
cat <<'EOT'
{"result":` + result + `,"jsonrpc":"2.0","id":2}
EOT
exec sleep 60
`
}

// What Claude Code 2.1.358 answered on a Mac with its Chrome, and on a Linux machine with none (T5687).
const (
	localChrome  = `{\"deviceId\":\"d1\",\"name\":\"Browser 1\",\"osPlatform\":\"macOS\",\"connectedAt\":1,\"isLocal\":true,\"inUse\":true}`
	remoteChrome = `{\"deviceId\":\"d2\",\"name\":\"Browser 2\",\"osPlatform\":\"macOS\",\"connectedAt\":1,\"isLocal\":false,\"inUse\":true}`
)

func browsersAnswer(list string) string {
	return `{"content":[{"type":"text","text":"[` + list + `]"}]}`
}

func TestCheckChrome(t *testing.T) {
	look := LookPath
	t.Cleanup(func() { LookPath = look })
	for _, c := range []struct{ name, claude, says string }{
		{"one here", chromeServer(browsersAnswer(localChrome)), ""},
		{"on another computer", chromeServer(browsersAnswer(remoteChrome)), "on another computer"},
		{"here and on another computer", chromeServer(browsersAnswer(localChrome + "," + remoteChrome)), "2 browsers are connected"},
		{"two here", chromeServer(browsersAnswer(localChrome + "," + localChrome)), "2 browsers are connected"},
		{"none", chromeServer(browsersAnswer("")), "no Chrome is connected"},
		{"not connected", chromeServer(`{"content":[{"type":"text","text":"Browser extension is not connected."}],"_meta":{"com.anthropic/chrome-not-connected":true}}`), "no Chrome is connected"},
		{"an error", chromeServer(`{"content":[{"type":"text","text":"[` + localChrome + `]"}],"isError":true}`), "not understood"},
		{"no isLocal", chromeServer(browsersAnswer(`{\"deviceId\":\"d1\"}`)), "on another computer"},
		{"another shape", chromeServer(`{"content":[]}`), "not understood"},
		{"hangs", "#!/bin/sh\nexec sleep 60\n", "no Chrome answered in 1s"},
		{"no such flag", "#!/bin/sh\necho \"error: unknown option '--claude-in-chrome-mcp'\" >&2\nexit 1\n", "unknown option"},
		{"ends at once", "#!/bin/sh\n", "ended without an answer"},
		{"no claude", "", "not installed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "claude")
			if c.claude != "" {
				putFile(t, path, c.claude, 0o755)
			}
			LookPath = func(string) (string, error) {
				if c.claude == "" {
					return "", errors.New("not found")
				}
				return path, nil
			}
			limit := 20 * time.Second
			if c.name == "hangs" {
				limit = time.Second
			}
			start := time.Now()
			got := CheckChrome(context.Background(), limit)
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("it took %s", took)
			}
			reason := BrowserChromeUnavailable
			if c.says == "" {
				reason = ""
			}
			if got.Engine != BrowserChrome || got.Reason != reason || !strings.Contains(got.Message, c.says) {
				t.Errorf("got %+v, want %q saying %q", got, reason, c.says)
			}
		})
	}
}
