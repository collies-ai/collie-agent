package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/transcript"
)

// QABrowserServer is Playwright's MCP server for one QA session, with poimo-agent between it and the agent.
type QABrowserServer struct {
	// Dir is the session's folder, which the agent reads.
	Dir string
	// Files is where Serve makes a new folder, with a name that starts like this, for all Playwright writes: pages, logs and
	// downloads can have the password. It is next to Dir and not in it, and it is removed at the end.
	Files string
	// Service names the browser and hands out what the session types.
	Service QAService

	passkeyLimit time.Duration // for tests; 0 is the usual one
}

// qaBrowserTools are the tools of Playwright's a QA session gets. One that is not here (a new version's, one a page
// registers) is neither listed nor called. The two that run code in a page are left out: a script can hand over the
// password in a shape nothing recognises.
var qaBrowserTools = []string{
	"browser_click", "browser_close", "browser_console_messages", "browser_drag", "browser_drop", "browser_emulate_media",
	"browser_file_upload", "browser_fill_form", "browser_find", "browser_handle_dialog", "browser_hover", "browser_navigate",
	"browser_navigate_back", "browser_network_request", "browser_network_requests", "browser_press_key", "browser_resize",
	"browser_select_option", "browser_snapshot", "browser_tabs", qaScreenshotTool, "browser_type", "browser_wait_for",
}

// qaScreenshotTool is the one tool that may name the file it writes: an image, right in the session's folder.
const qaScreenshotTool = "browser_take_screenshot"

var imageName = regexp.MustCompile(`(?i)^[a-z0-9_][a-z0-9_. -]*\.(?:png|jpe?g|webp)$`)

var (
	// browserCallLimit bounds a call of the agent's: Playwright's own limits are shorter, but a page can keep it from
	// answering at all.
	browserCallLimit = 3 * time.Minute
	// lateCallLimit is how long a call waits for the end of one before it that went over its limit.
	lateCallLimit = 30 * time.Second
)

const (
	// maxTextFile is the largest file Playwright wrote that the session gets.
	maxTextFile = 20 << 20
)

// qaBrowser is one run of QABrowserServer. Only its worker, one call at a time, uses what is not guarded.
type qaBrowser struct {
	q  QABrowserServer
	to *lineWriter // Playwright's stdin

	mu      sync.Mutex
	last    int64
	waiting map[int64]chan browserAnswer
	gone    chan struct{} // closed when Playwright says no more

	late chan browserAnswer // a call that went over its limit and may still run

	hider             atomic.Pointer[transcript.Hider] // every value, for what the agent reads
	passwords, packed *transcript.Hider                // the passwords, and without their spaces, for screenshots
	known             map[string]bool
	account           bool     // the session has a test account
	names             []string // what stands for the passwords of the accounts its task names, once that is known
	hidden            []transcript.Hidden
	secret, pack      []transcript.Hidden
	copied            map[string]os.FileInfo // Playwright's files, as they were when they were looked at last

	passkey *passkeyRequest // nil for none
	news    []string        // what the next answer says about passkeys
	keys    []string        // the private keys of the passkeys it was given or made
	kill    func()          // ends Playwright, and with it the browser
}

// browserAnswer is Playwright's answer to one request.
type browserAnswer struct {
	result map[string]any
	failed string // the message of a JSON-RPC error
}

// text is all the text of a tool's answer.
func (a browserAnswer) text() string {
	var texts []string
	content, _ := a.result["content"].([]any)
	for _, c := range content {
		if part, _ := c.(map[string]any); part["type"] == "text" {
			text, _ := part["text"].(string)
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n")
}

// images are the images of a tool's answer.
func (a browserAnswer) images() []any {
	content, _ := a.result["content"].([]any)
	return slices.DeleteFunc(slices.Clone(content), func(c any) bool { part, _ := c.(map[string]any); return part["type"] != "image" })
}

func (a browserAnswer) isError() bool {
	failed, _ := a.result["isError"].(bool)
	return failed || a.failed != ""
}

// clientMessage is a message of the agent's.
type clientMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params map[string]any  `json:"params"`
}

// playwrightEnv is Playwright's environment. Tests add to it what their stand-in needs.
var playwrightEnv = discovery.PlaywrightEnv

// Serve runs Playwright's MCP server and answers the agent on out what it asks on in. Nothing is passed on as it came:
// each call is understood here, one at a time, and each answer is written here, from Playwright's text with the account
// taken out.
func (q QABrowserServer) Serve(ctx context.Context, in io.Reader, out, errw io.Writer) error {
	b := &qaBrowser{q: q, waiting: map[int64]chan browserAnswer{}, gone: make(chan struct{}), known: map[string]bool{}, copied: map[string]os.FileInfo{}}
	if q.Service == nil {
		return errors.New("no session started this browser")
	}
	start, err := b.service(ctx, QARequest{Op: qaStart})
	if err != nil {
		return err
	}
	// Always a new one, which only this run has: what is removed at the end is only what it made.
	files, err := os.MkdirTemp(filepath.Dir(q.Files), filepath.Base(q.Files)+"-")
	if err != nil {
		return errors.New("the folder for the browser's files could not be made")
	}
	defer os.RemoveAll(files)
	q.Files, b.q.Files = files, files
	running, kill := context.WithCancel(ctx)
	defer kill()
	b.kill = kill
	cmd := exec.CommandContext(running, start.Browser.Node, start.Browser.Server, "--headless", "--isolated", "--ignore-roots", "--no-webmcp",
		"--executable-path", start.Browser.Executable, "--output-dir", q.Files)
	// The session's folder: its processes are found by it, and the files a page is given (browser_file_upload) are there.
	cmd.Dir = q.Dir
	cmd.Env = playwrightEnv(os.Environ())
	log := &hidingWriter{w: errw, hider: &b.hider}
	cmd.Stderr = log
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
	b.to = &lineWriter{w: stdin}
	work, stop := context.WithCancel(ctx)
	defer stop()
	calls := make(chan clientMessage, 1024)
	var dropped sync.Map // the ids of calls the agent cancelled
	go func() {
		defer stdin.Close() // the session ended: so does Playwright
		defer stop()
		_ = eachLine(in, func(line []byte) error {
			var m clientMessage
			d := json.NewDecoder(bytes.NewReader(line))
			d.UseNumber()
			if d.Decode(&m) != nil {
				return nil // no message
			}
			if m.Method == "notifications/cancelled" {
				dropped.Store(js(m.Params["requestId"]), true)
				return nil
			}
			select {
			case calls <- m:
				return nil
			case <-work.Done():
				return work.Err()
			}
		})
	}()
	worker := make(chan struct{})
	go func() {
		defer close(worker)
		w := &lineWriter{w: out}
		poll := time.NewTicker(passkeyPoll)
		defer poll.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-b.gone:
				return
			case <-poll.C:
				// What a page made is saved as soon as it is there, not at the agent's next call.
				if b.passkey != nil {
					b.passkeyNews(work)
				}
			case m := <-calls:
				if len(m.ID) == 0 {
					if m.Method == "notifications/initialized" {
						_ = b.send(map[string]any{"jsonrpc": "2.0", "method": m.Method})
					}
					continue
				}
				// One that is running goes on, so that the next one does not run next to it; nobody waits for its answer.
				if _, cancelled := dropped.Load(string(m.ID)); cancelled {
					continue
				}
				answer := b.serve(work, m)
				if _, cancelled := dropped.LoadAndDelete(string(m.ID)); cancelled {
					continue
				}
				answer["jsonrpc"], answer["id"] = "2.0", m.ID
				if w.write(answer) != nil {
					return
				}
			}
		}
	}()
	err = eachLine(stdout, b.answered)
	close(b.gone)
	<-worker
	err = errors.Join(err, cmd.Wait())
	log.flush()
	return err
}

func (b *qaBrowser) send(message any) error {
	return b.to.write(message)
}

// answered takes a line of Playwright's: an answer goes to who waits for it. Its notifications are dropped.
func (b *qaBrowser) answered(line []byte) error {
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result map[string]any  `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	if d.Decode(&m) != nil || len(m.ID) == 0 {
		return nil
	}
	if m.Method == "ping" {
		_ = b.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{}})
		return nil
	}
	if m.Method != "" {
		_ = b.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
		return nil
	}
	var id int64
	if json.Unmarshal(m.ID, &id) != nil {
		return nil
	}
	b.mu.Lock()
	to := b.waiting[id]
	delete(b.waiting, id)
	b.mu.Unlock()
	if to == nil {
		return nil // nobody waits for it any more
	}
	a := browserAnswer{result: m.Result}
	if m.Error != nil {
		a.failed = "error: " + m.Error.Message
	}
	to <- a
	return nil
}

// ask sends Playwright a request and waits for its answer. One that takes too long still runs there: until it ends no other
// is sent, or a password typed late could meet the page or the screenshot of the next call.
func (b *qaBrowser) ask(ctx context.Context, method string, params any) (browserAnswer, error) {
	if b.late != nil {
		select {
		case <-b.late:
			b.late = nil
		case <-b.gone:
			return browserAnswer{}, errors.New("the browser ended")
		case <-ctx.Done():
			return browserAnswer{}, errors.New("the browser is still busy with a call before this one, so this one was not run")
		case <-time.After(lateCallLimit):
			return browserAnswer{}, errors.New("the browser is still busy with a call before this one, so this one was not run. Try again later; if it stays so, call pass_task")
		}
	}
	answer := make(chan browserAnswer, 1)
	b.mu.Lock()
	b.last++
	id := b.last
	b.waiting[id] = answer
	b.mu.Unlock()
	if err := b.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return browserAnswer{}, errors.New("the browser ended")
	}
	select {
	case a := <-answer:
		return a, nil
	case <-b.gone:
		return browserAnswer{}, errors.New("the browser ended")
	case <-ctx.Done():
		b.late = answer
		return browserAnswer{}, errors.New("the browser did not answer in time")
	}
}

// serve is the answer to one request of the agent's, but for its id.
func (b *qaBrowser) serve(ctx context.Context, m clientMessage) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, browserCallLimit)
	defer cancel()
	fails := func(code int, message string) map[string]any {
		return map[string]any{"error": map[string]any{"code": code, "message": message}}
	}
	if m.Params == nil {
		m.Params = map[string]any{} // Claude Code leaves them out, and Playwright takes no null
	}
	switch m.Method {
	case "ping":
		return map[string]any{"result": map[string]any{}}
	case "initialize", "tools/list":
		a, err := b.ask(ctx, m.Method, m.Params)
		if err != nil {
			return fails(-32603, err.Error())
		}
		if a.failed != "" {
			return fails(-32603, a.failed)
		}
		if m.Method == "tools/list" {
			onlyQATools(a.result)
			tools, _ := a.result["tools"].([]any)
			a.result["tools"] = append(append(tools, passwordTools...), passkeyTool)
		}
		return map[string]any{"result": a.result}
	case "tools/call":
		name, _ := m.Params["name"].(string)
		args, _ := m.Params["arguments"].(map[string]any)
		if args == nil {
			args = map[string]any{}
		}
		return map[string]any{"result": b.withPasskeys(ctx, name, args)}
	}
	return fails(-32601, "method not found")
}

// onlyQATools takes out of a list of tools the ones a session does not get, and the file names it would refuse.
func onlyQATools(result map[string]any) {
	tools, _ := result["tools"].([]any)
	result["tools"] = slices.DeleteFunc(tools, func(t any) bool {
		tool, _ := t.(map[string]any)
		name, _ := tool["name"].(string)
		if !slices.Contains(qaBrowserTools, name) {
			return true
		}
		schema, _ := tool["inputSchema"].(map[string]any)
		if props, _ := schema["properties"].(map[string]any); name != qaScreenshotTool {
			delete(props, "filename")
		}
		return false
	})
}

// service asks poimo-agent's service. What it hands out is kept out of all the agent reads from here on.
func (b *qaBrowser) service(ctx context.Context, r QARequest) (QAReply, error) {
	reply, err := b.q.Service.Ask(ctx, r)
	if err != nil {
		return QAReply{}, err
	}
	if len(reply.Names) > 0 {
		b.names = reply.Names
	}
	b.account = b.account || len(reply.Names)+len(reply.Values) > 0
	if reply.Passkey != nil {
		b.learnKey(reply.Passkey.Key)
	}
	return reply, b.remember(reply.Values)
}

// call runs one tool of the agent's.
func (b *qaBrowser) call(ctx context.Context, name string, args map[string]any) map[string]any {
	if why := b.refused(ctx, name, args); why != "" {
		return toolText(why, true)
	}
	switch name {
	case qaCreateTool:
		return b.createPassword(ctx, args)
	case qaResultTool:
		return b.passwordResult(ctx, args)
	case qaPasskeyTool:
		return b.usePasskey(ctx, args)
	case qaScreenshotTool:
		return b.screenshot(ctx, args)
	case "browser_type":
		if v := nameIn(args["text"]); v != "" {
			return b.typeValue(ctx, v, args)
		}
	case "browser_fill_form":
		fields, _ := args["fields"].([]any)
		if slices.ContainsFunc(fields, func(f any) bool { return nameIn(field(f)["value"]) != "" }) {
			return b.fillForm(ctx, fields)
		}
	}
	return b.pass(ctx, name, args)
}

func field(f any) map[string]any { m, _ := f.(map[string]any); return m }

// valueName is how a name looks: the ones of this machine's account, and one for each account a task names.
var valueName = regexp.MustCompile(`\b(?:QA_USERNAME|[A-Z0-9_]+_PASSWORD)\b`)

// nameIn is the name that is the whole of a text, or "".
func nameIn(text any) string {
	s, _ := text.(string)
	if s == "" || valueName.FindString(s) != s {
		return ""
	}
	return s
}

// pass runs a call as the agent made it.
func (b *qaBrowser) pass(ctx context.Context, name string, args map[string]any) map[string]any {
	a, err := b.ask(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return toolText(err.Error(), true)
	}
	return b.clean(a)
}

// clean is Playwright's answer as the agent gets it: its text, without the account, with its files where the agent reads
// them. An image is left out: only screenshot hands one over.
func (b *qaBrowser) clean(a browserAnswer) map[string]any {
	text := b.forAgent(a)
	for _, name := range b.copyFiles() {
		text += "\n- " + name + " was not kept: a session with a test account gets only text files."
	}
	return toolText(text, a.isError())
}

func (b *qaBrowser) forAgent(a browserAnswer) string {
	text := a.text()
	if a.failed != "" {
		text = a.failed
	}
	if rel, err := filepath.Rel(b.q.Dir, b.q.Files); err == nil {
		text = strings.ReplaceAll(text, rel+string(filepath.Separator), "./")
	}
	text = strings.ReplaceAll(text, b.q.Files+string(filepath.Separator), "./")
	return b.hider.Load().String(text)
}

// typeValue is browser_type with a name as its text.
func (b *qaBrowser) typeValue(ctx context.Context, name string, args map[string]any) map[string]any {
	target, _ := args["target"].(string)
	if why := b.fill(ctx, target, name); why != "" {
		return toolText(why, true)
	}
	done := "Typed " + name + " in the field."
	if submit, _ := args["submit"].(bool); !submit {
		return toolText(done, false)
	}
	return withFirst(done, b.pass(ctx, "browser_press_key", map[string]any{"key": "Enter"}))
}

// fillForm is browser_fill_form with names among its values: in its order, each name on its own and what is between them
// as Playwright fills it. It ends at the first field that fails.
func (b *qaBrowser) fillForm(ctx context.Context, fields []any) map[string]any {
	var said []string
	var rest []any
	flush := func() (failed bool) {
		if len(rest) == 0 {
			return false
		}
		a := b.pass(ctx, "browser_fill_form", map[string]any{"fields": rest})
		rest = nil
		said = append(said, firstText(a))
		failed, _ = a["isError"].(bool)
		return failed
	}
	for _, f := range fields {
		name := nameIn(field(f)["value"])
		if name == "" {
			rest = append(rest, f)
			continue
		}
		if flush() {
			return toolText(strings.Join(said, "\n"), true)
		}
		target, _ := field(f)["target"].(string)
		if why := b.fill(ctx, target, name); why != "" {
			return toolText(strings.Join(append(said, why), "\n"), true)
		}
		said = append(said, "Typed "+name+" in the field.")
	}
	failed := flush()
	return toolText(strings.Join(said, "\n"), failed)
}

func firstText(answer map[string]any) string {
	content, _ := answer["content"].([]any)
	if len(content) == 0 {
		return ""
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	return text
}

func withFirst(text string, answer map[string]any) map[string]any {
	failed, _ := answer["isError"].(bool)
	return toolText(text+"\n"+firstText(answer), failed)
}

var pageImage = regexp.MustCompile(`\]\(\./([^()/]+\.(?:png|jpeg|webp))\)`)

// screenshot takes one into Playwright's folder and hands it over only when no password could be read on the page, right
// before nor right after.
func (b *qaBrowser) screenshot(ctx context.Context, args map[string]any) map[string]any {
	const shown = "The screenshot was not taken: a password of the test account can be read on the page, or in text of it that is out of view. Hide it or leave the page, and take it again."
	const unknown = "The screenshot was not taken: it could not be checked whether the page shows a password. If it has a dialog open, use browser_handle_dialog, and take it again."
	secret := len(b.secret) > 0
	check := func() (refused string) {
		if !secret {
			return ""
		}
		switch shows, ok := b.showsPassword(ctx); {
		case !ok:
			return unknown
		case shows:
			return shown
		}
		return ""
	}
	if why := check(); why != "" {
		return toolText(why, true)
	}
	name, _ := args["filename"].(string)
	if name != "" {
		args["filename"] = filepath.Join(b.q.Files, name)
	}
	a, err := b.ask(ctx, "tools/call", map[string]any{"name": qaScreenshotTool, "arguments": args})
	if err != nil {
		return toolText(err.Error(), true)
	}
	text := b.forAgent(a)
	if m := pageImage.FindStringSubmatch(text); name == "" && m != nil {
		name = m[1]
	}
	taken := ""
	if name != "" {
		taken = filepath.Join(b.q.Files, name)
		defer os.Remove(taken)
	}
	if a.isError() {
		return b.clean(a)
	}
	if why := check(); why != "" {
		return toolText(why, true)
	}
	image, err := os.ReadFile(taken)
	if err == nil {
		err = b.write(name, image)
	}
	if err != nil {
		return toolText("The screenshot could not be saved.", true)
	}
	os.Remove(taken) // before clean looks at what is there
	answer := b.clean(a)
	answer["content"] = append(answer["content"].([]any), a.images()...)
	return answer
}

// copyFiles gives the session what Playwright wrote since the last time: its text files, without the account. It returns
// the names of the ones that are left out. A session with no account gets every file as it is.
func (b *qaBrowser) copyFiles() (left []string) {
	entries, err := os.ReadDir(b.q.Files)
	if err != nil {
		return nil
	}
	hider := b.hider.Load()
	for _, e := range entries {
		now, err := e.Info()
		if err != nil || !now.Mode().IsRegular() {
			continue
		}
		if was := b.copied[e.Name()]; was != nil && was.Size() == now.Size() && was.ModTime().Equal(now.ModTime()) {
			continue
		}
		b.copied[e.Name()] = now
		name := hider.String(e.Name())
		content, ok := []byte(nil), now.Size() <= maxTextFile
		if ok {
			content, err = os.ReadFile(filepath.Join(b.q.Files, e.Name()))
			ok = err == nil
		}
		if ok && len(b.hidden) > 0 {
			if ok = utf8.Valid(content) && !bytes.ContainsRune(content, 0); ok {
				content = []byte(hider.String(string(content)))
			}
		}
		if !ok || b.write(name, content) != nil {
			left = append(left, name)
		}
	}
	return left
}

// write puts a file right in the session's folder.
func (b *qaBrowser) write(name string, content []byte) error {
	if name != filepath.Base(name) {
		return errors.New("not a file name")
	}
	root, err := os.OpenRoot(b.q.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	return errors.Join(err, f.Close())
}

// refused says why a call is not passed on, or "".
func (b *qaBrowser) refused(ctx context.Context, tool string, args map[string]any) string {
	if tool == qaCreateTool || tool == qaResultTool || tool == qaPasskeyTool {
		return ""
	}
	if !slices.Contains(qaBrowserTools, tool) {
		return tool + " is not allowed in a QA session."
	}
	if file, has := args["filename"]; has && file != nil {
		text, _ := file.(string)
		if tool != qaScreenshotTool {
			return "A QA session writes no files: leave filename out and read the answer. Only " + qaScreenshotTool + " saves one."
		}
		if !imageName.MatchString(text) {
			return "filename must be a plain image name, such as result.png."
		}
	}
	if paths, has := args["paths"]; has && paths != nil {
		list, ok := paths.([]any)
		for _, p := range list {
			// Playwright would also take them from its own folder, whose files have not been cleaned.
			path, isText := p.(string)
			if rel, err := filepath.Rel(b.q.Dir, path); filepath.IsAbs(path) && err == nil {
				path = rel
			}
			ok = ok && isText && filepath.IsLocal(path)
		}
		if !ok {
			return "A QA session gives a page only files of its own folder."
		}
	}
	if address, has := args["url"]; has && address != nil {
		// browser_navigate runs a javascript: address in the page that is open, and a data: page is a script of the agent's.
		text, _ := address.(string)
		lower := strings.ToLower(text)
		if !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") && lower != "about:blank" {
			return "A QA session opens only whole http:// and https:// addresses."
		}
	}
	if why := b.misplacedName(ctx, tool, args); why != "" {
		return why
	}
	// What a page shows for a moment could be carried to a field of another site.
	key, _ := args["key"].(string)
	if tool != "browser_drag" && !(tool == "browser_press_key" && carriesText(key)) &&
		!(tool == "browser_click" && args["button"] == "middle") { // it pastes the selection on Linux
		return ""
	}
	if !b.account {
		// The task may name accounts, and nothing asked for them yet.
		if _, err := b.service(ctx, QARequest{Op: qaNames}); err != nil {
			return "Nothing was copied, cut, pasted or dragged: " + err.Error()
		}
	}
	if b.account {
		return "A session with a test account does not copy, cut, paste or drag: type the text instead."
	}
	return ""
}

// carriesText says whether a key, as browser_press_key takes it (Control+Shift+v), copies, cuts or pastes.
func carriesText(key string) bool {
	parts := strings.Split(strings.ToLower(key), "+")
	last, held := strings.TrimSpace(parts[len(parts)-1]), parts[:len(parts)-1]
	holds := func(names ...string) bool {
		return slices.ContainsFunc(held, func(h string) bool {
			return slices.ContainsFunc(names, func(name string) bool { return strings.HasPrefix(strings.TrimSpace(h), name) })
		})
	}
	switch strings.TrimPrefix(last, "key") {
	case "copy", "cut", "paste":
		return true
	case "c", "x", "v", "y": // on macOS Control+y pastes what Control+k cut
		return holds("control", "meta")
	case "insert", "delete", "numpad0", "numpaddecimal":
		return holds("control", "meta", "shift")
	}
	return false
}

// describes are the arguments that only tell a person what a target is.
var describes = []string{"element", "startElement", "endElement"}

// misplacedName says why a call with a name anywhere but where it is typed is refused: it would do something else than
// the agent thinks, as looking for the name on a page.
func (b *qaBrowser) misplacedName(ctx context.Context, tool string, args map[string]any) string {
	var found []string
	var look func(v any)
	look = func(v any) {
		switch t := v.(type) {
		case string:
			found = append(found, valueName.FindAllString(t, -1)...)
		case []any:
			for _, x := range t {
				look(x)
			}
		case map[string]any:
			for k, x := range t {
				look(k)
				look(x)
			}
		}
	}
	for k, v := range args {
		switch {
		case slices.Contains(describes, k):
		case tool == "browser_type" && k == "text":
			if nameIn(v) == "" {
				look(v)
			}
		case tool == "browser_fill_form" && k == "fields":
			fields, _ := v.([]any)
			for _, f := range fields {
				for k, x := range field(f) {
					kind, _ := field(f)["type"].(string)
					if k == "name" || k == "value" && nameIn(x) != "" && (kind == "" || kind == "textbox") {
						continue
					}
					look(x)
				}
			}
		default:
			look(v)
		}
	}
	own := func(name string) bool { return name == qaUsernameName || name == qaPasswordName }
	if slices.ContainsFunc(found, func(name string) bool { return !own(name) && !slices.Contains(b.names, name) }) {
		// An app can have a text like it (WRONG_PASSWORD). It is a name only when an account has it.
		_, _ = b.service(ctx, QARequest{Op: qaNames})
	}
	i := slices.IndexFunc(found, func(name string) bool { return own(name) || slices.Contains(b.names, name) })
	if i < 0 {
		return ""
	}
	return fmt.Sprintf("%s stands for a test account only as the whole text of browser_type, or the whole value of a textbox in browser_fill_form. In what the browser answers, it is written where the page has the value.", found[i])
}

// The two tools of poimo-agent's own, next to the browser's.
const (
	qaCreateTool = "create_password"
	qaResultTool = "password_result"
)

var passwordTools = []any{
	map[string]any{
		"name": qaCreateTool,
		"description": "Makes and saves a new password for a test account your task names, to sign up or to reset it. You never see it: the answer has the name to type in its place. " +
			"Call it with the sign-up or reset form on screen.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"account", "target"}, "properties": map[string]any{
			"account": map[string]any{"type": "string", "description": "The account's name, as in test_accounts"},
			"target":  map[string]any{"type": "string", "description": "The ref of the form's password field in the page snapshot, e.g. e5. It says which site the password is for"},
			"pattern": map[string]any{"type": "string", "description": "What the app takes, as characters, classes and repeats: [A-Za-z0-9/]{16}. A repeat such as {12,20} gives its longest. 8 to 128 characters. Left out: " + defaultPattern},
			"must_match": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
				"description": "Regular expressions (Go's, with no lookahead) the password must match, one for each rule the pattern does not say: [\"^[^/]*/[^/]*$\"] for exactly one slash, [\"[0-9]\", \"[A-Z]\"] for a digit and a capital"},
		}},
	},
	map[string]any{
		"name": qaResultTool,
		"description": "Says whether the app took the password of a named test account that was typed last. Call it after every sign-in with one: true once the app let the account in, false when it said the password is wrong. " +
			"After false, the answer says whether there is another saved password to type.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"account", "accepted"}, "properties": map[string]any{
			"account":  map[string]any{"type": "string", "description": "The account's name, as in test_accounts"},
			"accepted": map[string]any{"type": "boolean"},
		}},
	},
}

func (b *qaBrowser) createPassword(ctx context.Context, args map[string]any) map[string]any {
	const nothing = "No password was made: "
	r := QARequest{Op: qaCreate}
	r.Account, _ = args["account"].(string)
	r.Pattern, _ = args["pattern"].(string)
	switch must := args["must_match"].(type) {
	case nil:
	case string:
		r.MustMatch = []string{must}
	case []any:
		for _, m := range must {
			text, ok := m.(string)
			if !ok {
				return toolText(nothing+"must_match takes a list of regular expressions.", true)
			}
			r.MustMatch = append(r.MustMatch, text)
		}
	default:
		return toolText(nothing+"must_match takes a list of regular expressions.", true)
	}
	target, _ := args["target"].(string)
	at, why := b.locate(ctx, target, "The password", true)
	if why != "" {
		return toolText(nothing+why, true)
	}
	r.Origin, r.Room = at.Origin, at.Room
	reply, err := b.service(ctx, r)
	if err != nil {
		return toolText(nothing+sentence(err), true)
	}
	return toolText(reply.Said, false)
}

func (b *qaBrowser) passwordResult(ctx context.Context, args map[string]any) map[string]any {
	r := QARequest{Op: qaResult}
	r.Account, _ = args["account"].(string)
	accepted, ok := args["accepted"].(bool)
	if !ok {
		return toolText("accepted must be true or false.", true)
	}
	r.Accepted = accepted
	reply, err := b.service(ctx, r)
	if err != nil {
		return toolText("Nothing was saved: "+sentence(err), true)
	}
	return toolText(reply.Said, false)
}

// sentence is an error as one the agent reads.
func sentence(err error) string { return strings.TrimSuffix(err.Error(), ".") + "." }

// hidingWriter writes whole lines without the account: what Playwright says on stderr ends in a log of Claude Code's.
type hidingWriter struct {
	mu    sync.Mutex
	w     io.Writer
	hider *atomic.Pointer[transcript.Hider]
	line  []byte
}

func (h *hidingWriter) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.line = append(h.line, p...)
	if end := bytes.LastIndexByte(h.line, '\n'); end >= 0 {
		_, _ = io.WriteString(h.w, h.hider.Load().String(string(h.line[:end+1])))
		h.line = append([]byte(nil), h.line[end+1:]...)
	}
	return len(p), nil
}

func (h *hidingWriter) flush() {
	if len(h.line) > 0 {
		_, _ = h.Write([]byte("\n"))
	}
}
