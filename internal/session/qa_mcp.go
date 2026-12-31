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
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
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
