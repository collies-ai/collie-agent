package discovery

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// BrowserChrome is the engine of a machine whose owner lets QA sessions use their own Chrome (`browser chrome on`).
const BrowserChrome = "chrome"

// BrowserChromeUnavailable is every reason that Chrome cannot be used for: poimo knows no finer one.
const BrowserChromeUnavailable = "chrome_unavailable"

// chromeNotConnected marks an answer of Claude Code's Chrome server that says no browser is connected.
const chromeNotConnected = "com.anthropic/chrome-not-connected"

// CheckChrome asks Claude Code which browsers its Chrome extension connects it to, within limit, with no model and no
// tab. Only that answer counts: the connection goes through Anthropic's bridge, so a Chrome that runs here or a server
// that starts proves nothing. The bridge also offers the person's Chrome on their other computers, and which one a
// session would use is not known, so it works only when the one browser connected is on this machine.
func CheckChrome(ctx context.Context, limit time.Duration) BrowserCheck {
	bad := func(format string, args ...any) BrowserCheck {
		return BrowserCheck{Engine: BrowserChrome, Reason: BrowserChromeUnavailable, Message: fmt.Sprintf(format, args...)}
	}
	claude, err := LookPath("claude")
	if err != nil {
		return bad("Claude Code is not installed")
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	said, err := connectedBrowsers(ctx, claude)
	if ctx.Err() != nil {
		return bad("no Chrome answered in %s", limit)
	}
	if err != nil {
		return bad("Claude Code could not be asked for its Chrome: %s", shortLine(err.Error()))
	}
	var answer struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool                       `json:"isError"`
		Meta    map[string]json.RawMessage `json:"_meta"`
	}
	if json.Unmarshal(said, &answer) != nil {
		return bad("Claude Code's answer about its Chrome was not understood")
	}
	if _, none := answer.Meta[chromeNotConnected]; none {
		return bad("no Chrome is connected")
	}
	var browsers []struct {
		IsLocal bool `json:"isLocal"`
	}
	if answer.IsError || len(answer.Content) != 1 || json.Unmarshal([]byte(answer.Content[0].Text), &browsers) != nil {
		return bad("Claude Code's answer about its Chrome was not understood")
	}
	switch {
	case len(browsers) == 0:
		return bad("no Chrome is connected")
	case len(browsers) > 1:
		return bad("%d browsers are connected, and a session could use any of them", len(browsers))
	case !browsers[0].IsLocal:
		return bad("the Chrome that is connected is on another computer")
	}
	return BrowserCheck{Engine: BrowserChrome}
}

// connectedBrowsers is the result of list_connected_browsers of `claude --claude-in-chrome-mcp`, an MCP server on
// stdio. The flag is not documented: a Claude Code without it ends with an error.
func connectedBrowsers(ctx context.Context, claude string) (json.RawMessage, error) {
	tmp, err := os.MkdirTemp("", "poimo-chrome-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, claude, "--claude-in-chrome-mcp")
	cmd.Dir = tmp
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// A write to a server that ended fails, and so does the read after it, which says more.
	_, _ = fmt.Fprintln(stdin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"poimo-agent","version":"1"}}}`)
	lines := bufio.NewReader(stdout)
	result, err := rpcResult(lines, 1)
	if err == nil {
		_, _ = fmt.Fprintln(stdin, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		_, _ = fmt.Fprintln(stdin, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_connected_browsers","arguments":{}}}`)
		result, err = rpcResult(lines, 2)
	}
	cancel()
	_ = cmd.Wait() // it was killed: how it ended says nothing
	if text := strings.TrimSpace(stderr.String()); err != nil && text != "" {
		err = fmt.Errorf("%s", text)
	}
	return result, err
}

// rpcResult reads messages up to the answer to request id.
func rpcResult(lines *bufio.Reader, id int) (json.RawMessage, error) {
	for {
		line, err := lines.ReadBytes('\n')
		var m struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(line, &m) == nil && string(m.ID) == fmt.Sprint(id) {
			if m.Error != nil {
				return nil, fmt.Errorf("%s", m.Error.Message)
			}
			return m.Result, nil
		}
		if err != nil {
			return nil, fmt.Errorf("it ended without an answer")
		}
	}
}

// HoldChrome takes the person's Chrome for one QA session: lock is a file every profile of this user shares, and
// release lets go of it. The error is told to collie, so it names nothing of this machine.
func HoldChrome(lock string) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		return nil, errors.New("the person's Chrome cannot be reserved for a session")
	}
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, errors.New("the person's Chrome cannot be reserved for a session")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("this machine runs one QA session at a time: they share the person's Chrome")
	}
	return func() { f.Close() }, nil
}
