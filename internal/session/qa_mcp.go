package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/collies-ai/collie-agent/internal/discovery"
)

// The MCP servers poimo-agent runs for a QA session, on stdio: one JSON-RPC message per line.

type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		ProtocolVersion string         `json:"protocolVersion"`
		Name            string         `json:"name"`
		Arguments       map[string]any `json:"arguments"`
	} `json:"params"`
}

func toolText(text string, failed bool) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": failed}
}

// QABrowserServer is Playwright's MCP server for one QA session.
type QABrowserServer struct {
	Node, Server, Executable, Dir, Secrets string
}

// Serve runs Playwright's MCP server between in and out, and keeps from it what would run code in a page: the tools
// that do, and addresses other than web ones (browser_navigate runs a javascript: address in the page that is open, and a
// data: page is a script of the agent's own), and the names of files to write, but for a screenshot's. Claude Code denies
// those tools too; it cannot look at an argument.
func (q QABrowserServer) Serve(ctx context.Context, in io.Reader, out, errw io.Writer) error {
	args := []string{q.Server, "--headless", "--isolated", "--ignore-roots", "--executable-path", q.Executable, "--output-dir", q.Dir}
	if q.Secrets != "" {
		args = append(args, "--secrets", q.Secrets)
	}
	cmd := exec.CommandContext(ctx, q.Node, args...)
	cmd.Dir = q.Dir
	cmd.Env = withoutToken(discovery.BrowserEnv(os.Environ()))
	cmd.Stderr = errw
	// SIGTERM lets Playwright end the browser, which runs in a process group of its own.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	w := &lineWriter{w: out}
	go func() {
		defer stdin.Close() // the session ended: so does Playwright
		_ = eachLine(in, func(line []byte) error {
			forward, refused := guardBrowserCall(line)
			if refused != nil {
				return w.write(refused)
			}
			if forward == nil {
				return nil
			}
			_, err := stdin.Write(append(forward, '\n'))
			return err
		})
	}()
	err = eachLine(stdout, func(line []byte) error { return w.writeLine(withoutDeniedTools(line)) })
	return errors.Join(err, cmd.Wait())
}

// guardBrowserCall is the message to pass on to Playwright, or the answer that refuses it; neither for what is no
// message. A call is passed on as it was understood here, so Playwright cannot read another one in it.
func guardBrowserCall(line []byte) (forward []byte, refused any) {
	var msg map[string]any
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	if d.Decode(&msg) != nil || msg == nil {
		return nil, nil
	}
	if msg["method"] == "tools/call" {
		if why := refusedBrowserCall(msg["params"]); why != "" {
			return nil, map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": toolText(why, true)}
		}
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return nil, nil
	}
	return b, nil
}

func refusedBrowserCall(params any) string {
	p, _ := params.(map[string]any)
	name, _ := p["name"].(string)
	if slices.Contains(qaDeniedTools, name) {
		return name + " is not allowed in a QA session."
	}
	args, _ := p["arguments"].(map[string]any)
	if file, has := args["filename"]; has && file != nil {
		text, _ := file.(string)
		if name != qaScreenshotTool {
			return "A QA session writes no files: leave filename out and read the answer. Only " + qaScreenshotTool + " saves one."
		}
		if !imageName.MatchString(text) {
			return "filename must be a plain image name, such as result.png."
		}
	}
	address, has := args["url"]
	if !has || address == nil {
		return ""
	}
	text, _ := address.(string)
	lower := strings.ToLower(text)
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") || lower == "about:blank" {
		return ""
	}
	return "A QA session opens only whole http:// and https:// addresses."
}

// qaScreenshotTool is the one tool that may name the file it writes: an image, right in the session's folder.
const qaScreenshotTool = "browser_take_screenshot"

var imageName = regexp.MustCompile(`(?i)^[a-z0-9_][a-z0-9_. -]*\.(?:png|jpe?g|webp)$`)

// withoutDeniedTools is a message of Playwright's without the denied tools, nor the file names it would refuse, when it
// is the list of them.
func withoutDeniedTools(line []byte) []byte {
	if !bytes.Contains(line, []byte(`"tools"`)) {
		return line
	}
	var msg map[string]any
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	if d.Decode(&msg) != nil {
		return line
	}
	result, _ := msg["result"].(map[string]any)
	tools, ok := result["tools"].([]any)
	if !ok {
		return line
	}
	result["tools"] = slices.DeleteFunc(tools, func(t any) bool {
		tool, _ := t.(map[string]any)
		name, _ := tool["name"].(string)
		return slices.Contains(qaDeniedTools, name)
	})
	for _, t := range result["tools"].([]any) {
		tool, _ := t.(map[string]any)
		schema, _ := tool["inputSchema"].(map[string]any)
		if props, _ := schema["properties"].(map[string]any); tool["name"] != qaScreenshotTool {
			delete(props, "filename")
		}
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return line
	}
	return b
}

// QAUploadServer has one tool: it sends an image of Dir to an upload address of Origin, and nowhere else. A
// link may name Alias, another domain of the same server: it is sent to Origin all the same.
type QAUploadServer struct {
	Dir           string
	Origin, Alias string
	Client        *http.Client // tests replace it
}

// Serve answers the tool's calls until in ends or ctx does.
func (q QAUploadServer) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	w := &lineWriter{w: out}
	done := make(chan error, 1)
	go func() {
		done <- eachLine(in, func(line []byte) error {
			var m rpcMessage
			if json.Unmarshal(line, &m) != nil || len(m.ID) == 0 {
				return nil // not a request
			}
			answer := map[string]any{"jsonrpc": "2.0", "id": m.ID}
			switch {
			case m.Method == "initialize":
				answer["result"] = map[string]any{"protocolVersion": m.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}},
					"serverInfo": map[string]any{"name": qaUploadServer, "version": "1"}}
			case m.Method == "ping":
				answer["result"] = map[string]any{}
			case m.Method == "tools/list":
				answer["result"] = map[string]any{"tools": []any{map[string]any{
					"name":        qaUploadTool,
					"description": "Send a screenshot you took with the browser to poimo. Get upload_url from create_upload_url first; the answer has the attachment_id for image_ids.",
					"inputSchema": map[string]any{"type": "object", "required": []string{"filename", "upload_url"}, "properties": map[string]any{
						"filename":   map[string]any{"type": "string", "description": "The screenshot's file name, e.g. result.png, or the path the browser saved it to"},
						"upload_url": map[string]any{"type": "string", "description": "The upload_url create_upload_url returned"},
					}},
				}}}
			case m.Method == "tools/call" && m.Params.Name == qaUploadTool:
				name, _ := m.Params.Arguments["filename"].(string)
				to, _ := m.Params.Arguments["upload_url"].(string)
				text, err := q.upload(ctx, name, to)
				if err != nil {
					text = err.Error()
				}
				answer["result"] = toolText(text, err != nil)
			default:
				answer["error"] = map[string]any{"code": -32601, "message": "method not found"}
			}
			return w.write(answer)
		})
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return nil
	}
}

// maxScreenshot is the largest image collie takes.
const maxScreenshot = 5 << 20

var uploadPath = regexp.MustCompile(`^/uploads/[A-Za-z0-9_-]+$`)

func (q QAUploadServer) upload(ctx context.Context, name, to string) (string, error) {
	u, err := url.Parse(to)
	named := originOf(to)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !uploadPath.MatchString(u.Path) || q.Origin == "" || named == "" || (named != q.Origin && named != q.Alias) {
		return "", errors.New("upload_url is not one create_upload_url returned: nothing was sent")
	}
	image, kind, err := q.screenshot(name)
	if err != nil {
		return "", err
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "screenshot."+strings.TrimPrefix(kind, "image/"))
	if err != nil {
		return "", err
	}
	_, _ = part.Write(image)
	_ = form.Close()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.Origin+u.Path, &body)
	if err != nil {
		return "", errors.New("upload_url is not valid: nothing was sent")
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	client := http.Client{}
	if q.Client != nil {
		client = *q.Client
	}
	// A redirect could take the image to another host.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return "", errors.New("the screenshot could not be sent: poimo did not answer. Ask for a new upload_url and try again")
	}
	defer res.Body.Close()
	said, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return "", fmt.Errorf("poimo did not take the screenshot (HTTP %d): %s", res.StatusCode, said)
	}
	return string(said), nil
}

// chromeShots is the folder Claude in Chrome makes in the session's (its TMPDIR) for the screenshots it saves.
var chromeShots = regexp.MustCompile(`^claude-chrome-screenshots-[A-Za-z0-9_-]+$`)

// screenshot reads an image right in Dir, or in Chrome's own folder there. name is a file name, or a path to one; a link
// is refused, wherever it goes, and so is a folder that is one.
func (q QAUploadServer) screenshot(name string) (image []byte, kind string, err error) {
	refused := errors.New("only a screenshot this session took can be sent, by its file name")
	if filepath.IsAbs(name) {
		if name, err = filepath.Rel(q.Dir, name); err != nil {
			return nil, "", refused
		}
	}
	name = filepath.Clean(name)
	folder, name := filepath.Split(name)
	folder = strings.TrimSuffix(folder, string(filepath.Separator))
	if name == "." || name == ".." || (folder != "" && !chromeShots.MatchString(folder)) {
		return nil, "", refused
	}
	root, err := os.OpenRoot(q.Dir)
	if err != nil {
		return nil, "", errors.New("the screenshots folder cannot be read")
	}
	defer func() { root.Close() }()
	if folder != "" {
		seen, err := root.Lstat(folder)
		if err != nil || !seen.IsDir() {
			return nil, "", refused
		}
		sub, err := root.OpenRoot(folder)
		if err != nil {
			return nil, "", refused
		}
		root.Close()
		root = sub
		if opened, err := root.Stat("."); err != nil || !os.SameFile(seen, opened) {
			return nil, "", refused // swapped in between
		}
	}
	seen, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", fmt.Errorf("there is no screenshot named %s", name)
	}
	if err != nil || !seen.Mode().IsRegular() {
		return nil, "", refused
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, "", refused
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(seen, opened) {
		return nil, "", refused // swapped in between
	}
	image, err = io.ReadAll(io.LimitReader(f, maxScreenshot+1))
	if err != nil {
		return nil, "", errors.New("the screenshot cannot be read")
	}
	kind = http.DetectContentType(image)
	switch {
	case !slices.Contains([]string{"image/png", "image/jpeg", "image/webp", "image/gif"}, kind):
		return nil, "", fmt.Errorf("%s is not an image", name)
	case len(image) > maxScreenshot:
		return nil, "", fmt.Errorf("%s is larger than %d MB: take one of the visible page, or as jpeg", name, maxScreenshot>>20)
	}
	return image, kind, nil
}

// lineWriter writes whole messages, one per line, from more than one goroutine.
type lineWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lineWriter) write(message any) error {
	b, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return l.writeLine(b)
}

func (l *lineWriter) writeLine(b []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, err := l.w.Write(append(bytes.TrimRight(b, "\r\n"), '\n'))
	return err
}

// eachLine calls f with every line, however long (a screenshot comes in one).
func eachLine(r io.Reader, f func([]byte) error) error {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if err := f(line); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
