package session

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// fakePlaywrightEnv makes this test binary a stand-in for Playwright's MCP server, which keeps what it was sent in the
// file it names. fakeOriginEnv is where every field is.
const fakePlaywrightEnv, fakeOriginEnv = "POIMO_FAKE_PLAYWRIGHT", "POIMO_FAKE_ORIGIN"

// fakeDialogEnv makes it refuse the end of a passkey request, as with a dialog open.
const fakeDialogEnv = "POIMO_FAKE_DIALOG"

func TestMain(m *testing.M) {
	if os.Getenv(askEnv) != "" {
		askAsAProgram()
		os.Exit(0)
	}
	if log := os.Getenv(fakePlaywrightEnv); log != "" {
		fakePlaywright(log)
		os.Exit(0)
	}
	playwrightEnv = func(base []string) []string {
		env := discovery.PlaywrightEnv(base)
		for _, kv := range base {
			if strings.HasPrefix(kv, "POIMO_FAKE_") {
				env = append(env, kv)
			}
		}
		return env
	}
	os.Exit(m.Run())
}

func fakePlaywright(log string) {
	files := os.Args[slices.Index(os.Args, "--output-dir")+1]
	kept, _ := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	in := bufio.NewReader(os.Stdin)
	nonce := regexp.MustCompile(`nonce: ("[A-Z0-9]+")`)
	armed, stuck := false, false // a passkey request, and one whose key it does not say is gone
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		_, _ = kept.Write(line)
		var m rpcMessage
		_ = json.Unmarshal(line, &m)
		if len(m.ID) == 0 {
			continue
		}
		var result any
		say := func(text string) { result = toolText(text, false) }
		args := m.Params.Arguments
		switch code, _ := args["code"].(string); {
		case m.Method == "initialize":
			result = map[string]any{"protocolVersion": m.Params.ProtocolVersion}
		case m.Method == "tools/list":
			tool := func(name string, props ...string) any {
				ps := map[string]any{}
				for _, p := range props {
					ps[p] = map[string]any{}
				}
				return map[string]any{"name": name, "inputSchema": map[string]any{"properties": ps}}
			}
			result = map[string]any{"tools": []any{tool("browser_evaluate"), tool("browser_snapshot", "depth", "filename"), tool("browser_click"),
				tool("browser_take_screenshot", "filename"), tool("browser_run_code_unsafe"), tool("webmcp_from_a_page")}}
		case m.Params.Name == "browser_run_code_unsafe":
			said := map[string]any{"origin": os.Getenv(fakeOriginEnv), "room": -1}
			if strings.Contains(code, "dispatchEvent") {
				said = map[string]any{"why": "typed"}
			}
			if strings.Contains(code, "DOMSnapshot") {
				said = map[string]any{"drawn": [][]string{{"nothing"}}}
			}
			if os.Getenv(fakeDialogEnv) != "" && armed && strings.Contains(code, "mainFrame") {
				say("### Error\nError: Tool \"browser_run_code_unsafe\" does not handle the modal state.")
				break
			}
			if strings.Contains(code, "poimoPasskeys") {
				if strings.Contains(code, "isUserVerified") {
					armed = true
				} else if strings.Contains(code, "mainFrame") && armed {
					armed, stuck = false, true
				}
				said = map[string]any{"why": "", "origins": []string{os.Getenv(fakeOriginEnv)}, "over": !armed, "clean": !stuck}
			}
			b, _ := json.Marshal(said)
			say("### Result\n{\"nonce\":" + nonce.FindStringSubmatch(code)[1] + "," + string(b[1:]) + "\n### Ran Playwright code\n" + code)
		case m.Params.Name == "browser_wait_for":
			time.Sleep(300 * time.Millisecond)
			_, _ = kept.WriteString("the wait ended\n")
			say("waited")
		case m.Params.Name == "browser_console_messages":
			for name, text := range map[string]string{"page-1.yml": `textbox: "p#'1 of ana@example.com"`, "data.csv": "a,p%23%271\n", "report.pdf": "%PDF\x00\xff p#'1", "p#'1.txt": "x"} {
				_ = os.WriteFile(filepath.Join(files, name), []byte(text), 0o600)
			}
			say("[LOG] p#'1 ana@example.com\n- [Snapshot](../" + filepath.Base(files) + "/page-1.yml) in " + files + "/data.csv")
		default:
			say("ran " + m.Params.Name)
		}
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
		fmt.Printf("{\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n%s\n", b)
	}
}

// qaProfile is a profile with these test accounts.
func qaProfile(t *testing.T, accounts ...config.QAAccount) config.Profile {
	t.Helper()
	p := config.Profile{Name: config.DefaultProfile, Dir: filepath.Join(t.TempDir(), "profile")}
	for _, a := range accounts {
		if err := p.SetQAAccount(a); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

// guarded is a client of the browser server, as Claude Code is.
type guarded struct {
	t    *testing.T
	in   io.WriteCloser
	out  *json.Decoder
	id   int
	done chan error
	said []string // every answer, as it came
}

func openGuarded(t *testing.T, ctx context.Context, q QABrowserServer) *guarded {
	return openGuardedTo(t, ctx, q, io.Discard)
}

func openGuardedTo(t *testing.T, ctx context.Context, q QABrowserServer, errw io.Writer) *guarded {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	g := &guarded{t: t, in: inW, out: json.NewDecoder(outR), done: make(chan error, 1)}
	go func() { err := q.Serve(ctx, inR, outW, errw); outW.Close(); g.done <- err }()
	g.ask("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"roots": map[string]any{}}, "clientInfo": map[string]any{"name": "t", "version": "1"}})
	fmt.Fprintln(g.in, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return g
}

func (g *guarded) ask(method string, params any) string {
	g.id++
	m := map[string]any{"jsonrpc": "2.0", "id": g.id, "method": method}
	if params != nil {
		m["params"] = params
	}
	b, _ := json.Marshal(m)
	fmt.Fprintf(g.in, "%s\n", b)
	return g.next()
}

func (g *guarded) next() string {
	var m json.RawMessage
	if err := g.out.Decode(&m); err != nil {
		g.t.Errorf("no answer: %v", err)
		return ""
	}
	g.said = append(g.said, string(m))
	return string(m)
}

// call is the text a tool answers, after "ERROR: " when it failed, with "<image>" for each image.
func (g *guarded) call(tool string, args map[string]any) string {
	var m struct {
		Result struct {
			Content []struct{ Type, Text string }
			IsError bool
		}
	}
	_ = json.Unmarshal([]byte(g.ask("tools/call", map[string]any{"name": tool, "arguments": args})), &m)
	text := ""
	if m.Result.IsError {
		text = "ERROR: "
	}
	for _, c := range m.Result.Content {
		if text += c.Text; c.Type != "text" {
			text += "<" + c.Type + ">"
		}
	}
	return text
}

// fakeGuarded is the server with the stand-in for Playwright, and what that one was sent.
func fakeGuarded(t *testing.T, account *QAProfileAccount, origin string) (g *guarded, dir string, sent func() string) {
	t.Helper()
	base, _ := filepath.EvalSymlinks(t.TempDir())
	dir = filepath.Join(base, "work")
	_ = os.MkdirAll(dir, 0o700)
	log := filepath.Join(base, "sent")
	t.Setenv(fakePlaywrightEnv, log)
	t.Setenv(fakeOriginEnv, origin)
	g = openGuarded(t, context.Background(), QABrowserServer{Dir: dir, Files: filepath.Join(base, browserFiles), Service: ownService(account, os.Args[0], "mcp", "")})
	t.Cleanup(func() {
		g.in.Close()
		select {
		case <-g.done:
		case <-time.After(10 * time.Second):
			t.Error("the server did not end")
		}
		if left, _ := filepath.Glob(filepath.Join(base, browserFiles+"*")); len(left) > 0 {
			t.Error("the browser's own files were left")
		}
	})
	return g, dir, func() string { b, _ := os.ReadFile(log); return string(b) }
}

// ownService is the service of a session whose task names no account, with this machine's own one, or nil.
func ownService(account *QAProfileAccount, node, server, executable string) *qaService {
	q := newQAService(&heldAccounts{err: machine.ErrNoTestAccounts}, 1, "shop", nil)
	q.own = account
	q.start.Browser.Node, q.start.Browser.Server, q.start.Browser.Executable = node, server, executable
	return q
}

func shopAccount(t *testing.T) *QAProfileAccount {
	return &QAProfileAccount{Profile: qaProfile(t, config.QAAccount{Project: "shop", AppURL: "https://app.example.com", Username: qaUser, Password: qaPassword}), Project: "shop"}
}

func TestTheBrowserServerPassesOnOnlyWhatASessionMayDo(t *testing.T) {
	g, dir, sent := fakeGuarded(t, shopAccount(t), "https://app.example.com")
	list := g.ask("tools/list", map[string]any{})
	for _, not := range []string{"browser_evaluate", "browser_run_code_unsafe", "webmcp_from_a_page"} {
		if strings.Contains(list, not) {
			t.Errorf("%s is listed", not)
		}
	}
	if strings.Count(list, `"filename"`) != 1 || strings.Count(list, `"name"`) != 3+len(passwordTools)+1 {
		t.Errorf("the list is %s", list)
	}
	for _, c := range []struct {
		tool, args, want string // want "" is passed on
	}{
		{"browser_navigate", `{"url":"https://x.example.com/a"}`, ""},
		{"browser_navigate", `{"url":"HTTP://localhost:3000"}`, ""},
		{"browser_navigate", `{"url":"about:blank"}`, ""},
		{"browser_navigate", `{"url":"javascript:alert(1)"}`, "opens only whole http"},
		{"browser_navigate", `{"url":" javascript:alert(1)"}`, "opens only whole http"},
		{"browser_navigate", `{"url":"https://x.example.com","url":"javascript:void"}`, "opens only whole http"},
		{"browser_navigate", `{"url":["javascript:alert(1)"]}`, "opens only whole http"},
		{"browser_navigate", `{"url":"https://x.example.com/?p=QA_PASSWORD"}`, "only as the whole text"},
		{"browser_tabs", `{"action":"new","url":"file:///etc/passwd"}`, "opens only whole http"},
		{"browser_evaluate", `{"function":"1"}`, "not allowed"},
		{"browser_run_code_unsafe", `{"code":"1"}`, "not allowed"},
		{"webmcp_from_a_page", `{}`, "not allowed"},
		{"browser_snapshot", `{"filename":"x.yml"}`, "writes no files"},
		{"browser_snapshot", `{"filename":null}`, ""},
		{"browser_take_screenshot", `{"filename":"notes.txt"}`, "plain image name"},
		{"browser_take_screenshot", `{"filename":"../a.png"}`, "plain image name"},
		{"browser_take_screenshot", `{"filename":"/tmp/a.png"}`, "plain image name"},
		{"browser_file_upload", `{"paths":["result.png"]}`, ""},
		{"browser_file_upload", `{"paths":["` + dir + `/result.png"]}`, ""},
		{"browser_file_upload", `{}`, ""},
		{"browser_file_upload", `{"paths":["../browser-files/page-1.yml"]}`, "only files of its own folder"},
		{"browser_drop", `{"paths":["` + filepath.Dir(dir) + `/browser-files/page-1.yml"]}`, "only files of its own folder"},
		{"browser_drop", `{"data":{"text/plain":"QA_PASSWORD"}}`, "only as the whole text"},
		{"browser_type", `{"target":"e1","text":"hello"}`, ""},
		{"browser_type", `{"target":"e1","text":"x QA_PASSWORD"}`, "only as the whole text"},
		{"browser_type", `{"target":"e1","element":"the QA_PASSWORD field","text":"hello"}`, ""},
		{"browser_fill_form", `{"fields":[{"target":"e1","type":"combobox","value":"QA_USERNAME"}]}`, "only as the whole text"},
		{"browser_find", `{"text":"QA_USERNAME"}`, "written where the page has the value"},
		{"browser_press_key", `{"key":"QA_PASSWORD"}`, "only as the whole text"},
		{"browser_press_key", `{"key":"Enter"}`, ""},
		{"browser_press_key", `{"key":"c"}`, ""},
		{"browser_press_key", `{"key":"Control+a"}`, ""},
		{"browser_press_key", `{"key":"Control+k"}`, ""},
		{"browser_press_key", `{"key":"Control+c"}`, "does not copy"},
		{"browser_press_key", `{"key":"ControlOrMeta+Shift+V"}`, "does not copy"},
		{"browser_press_key", `{"key":"MetaLeft+KeyX"}`, "does not copy"},
		{"browser_press_key", `{"key":"Control+y"}`, "does not copy"},
		{"browser_press_key", `{"key":"Shift+Insert"}`, "does not copy"},
		{"browser_press_key", `{"key":"Shift+Numpad0"}`, "does not copy"},
		{"browser_press_key", `{"key":"Paste"}`, "does not copy"},
		{"browser_drag", `{"startTarget":"e1","endTarget":"e2"}`, "does not copy"},
		{"browser_click", `{"target":"e1","button":"middle"}`, "does not copy"},
		{"browser_click", `{"target":"e1"}`, ""},
	} {
		before := len(sent())
		fmt.Fprintf(g.in, `{"jsonrpc":"2.0","id":12345678901234567890,"method":"tools/call","params":{"name":%q,"arguments":%s}}`+"\n", c.tool, c.args)
		answer, passed := g.next(), len(sent()) > before
		if passed != (c.want == "") || !strings.Contains(answer, c.want) || strings.Contains(answer, `"isError":true`) == passed || !strings.Contains(answer, `"id":12345678901234567890`) {
			t.Errorf("%s %s: passed on %v, %s", c.tool, c.args, passed, answer)
		}
	}
	// A batch or anything else that is no single message goes nowhere, and neither does another method.
	before := sent()
	for _, line := range []string{`[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"browser_evaluate"}}]`, "nonsense", "null", `{"method":"notifications/roots/list_changed"}`} {
		fmt.Fprintln(g.in, line)
	}
	if said := g.ask("resources/read", map[string]any{"uri": "file:///etc/passwd"}); !strings.Contains(said, "-32601") || sent() != before {
		t.Errorf("another method: %s", said)
	}
}

// Without an account the names mean nothing, and keys are not limited.
func TestTheBrowserServerWithoutAnAccount(t *testing.T) {
	g, dir, sent := fakeGuarded(t, nil, "https://app.example.com")
	if said := g.call("browser_type", map[string]any{"target": "e1", "text": "QA_PASSWORD"}); !strings.Contains(said, "no test account for this project") || strings.Contains(sent(), "QA_PASSWORD") {
		t.Errorf("a name: %s", said)
	}
	if said := g.call("browser_press_key", map[string]any{"key": "Control+c"}); said != "ran browser_press_key" {
		t.Errorf("copying: %s", said)
	}
	g.call("browser_console_messages", map[string]any{})
	if b, err := os.ReadFile(filepath.Join(dir, "report.pdf")); err != nil || !strings.HasPrefix(string(b), "%PDF\x00") {
		t.Errorf("a download: %q, %v", b, err)
	}
}

// An account saved by v0.50.0, as that version wrote it, is typed on its root domain with no new step.
func TestAnAccountSavedBeforeIsTypedOnItsOwnSite(t *testing.T) {
	const saved = "{\n  \"accounts\": [\n    {\n      \"project\": \"shop\",\n      \"codebase\": \"web\",\n      \"app_url\": \"https://Staging.Example.com/login\",\n      \"username\": \"ana@example.com\",\n      \"password\": \"p#'1\"\n    }\n  ]\n}\n"
	p := qaProfile(t)
	_ = os.MkdirAll(p.Dir, 0o700)
	if err := os.WriteFile(p.QAPath(), []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	account := &QAProfileAccount{Profile: p, Project: "shop", Codebase: "web"}
	form := map[string]any{"target": "e2", "text": "QA_PASSWORD"}

	g, _, sent := fakeGuarded(t, account, "https://login.example.com:8443")
	if said := g.call("browser_type", form); said != "Typed QA_PASSWORD in the field." || strings.Count(sent(), "p#'1") != 1 {
		t.Errorf("on another host of its site: %s", said)
	}

	g, _, sent = fakeGuarded(t, account, "https://example.net")
	const command = "poimo-agent qa allow-site --project shop --codebase web --site example.net"
	for _, name := range []string{"QA_PASSWORD", "QA_USERNAME"} {
		said := g.call("browser_type", map[string]any{"target": "e2", "text": name})
		if !strings.HasPrefix(said, "ERROR: Nothing was typed: this field is on the site example.net, and "+name+" is typed only on example.com.") || !strings.Contains(said, "\n"+command+"\n") {
			t.Errorf("on another site: %s", said)
		}
	}
	if strings.Contains(sent(), "p#'1") || strings.Contains(sent(), "ana@example.com") {
		t.Error("the account left poimo-agent for another site")
	}
	// Once a person allows it, also for a session that is running.
	if err := p.AllowQASite(config.QAAccount{Project: "shop", Codebase: "web"}, "example.net", true); err != nil {
		t.Fatal(err)
	}
	if said := g.call("browser_type", form); said != "Typed QA_PASSWORD in the field." {
		t.Errorf("on an allowed site: %s", said)
	}
	if b, _ := os.ReadFile(p.QAPath()); string(b) != saved {
		t.Errorf("qa.json was changed:\n%s", b)
	}

	for origin, want := range map[string]string{"http://staging.example.com": "only in https pages", "": "not in a web page", "https://example.com.evil.net": "site evil.net", "https://attacker.vercel.app": "site attacker.vercel.app"} {
		g, _, sent = fakeGuarded(t, account, origin)
		if said := g.call("browser_type", form); !strings.Contains(said, want) || strings.Contains(sent(), "p#'1") {
			t.Errorf("on %q: %s", origin, said)
		}
	}
}

func TestAFormIsFilledInItsOrder(t *testing.T) {
	g, _, sent := fakeGuarded(t, shopAccount(t), "https://app.example.com")
	field := func(target, value string) any {
		return map[string]any{"target": target, "name": target, "type": "textbox", "value": value}
	}
	said := g.call("browser_fill_form", map[string]any{"fields": []any{field("e1", "one"), field("e2", "two"), field("e3", "QA_USERNAME"), field("e4", "QA_PASSWORD"), field("e5", "three")}})
	if said != "ran browser_fill_form\nTyped QA_USERNAME in the field.\nTyped QA_PASSWORD in the field.\nran browser_fill_form" {
		t.Errorf("it says %q", said)
	}
	var order []string
	for _, line := range strings.Split(sent(), "\n") {
		var m rpcMessage
		_ = json.Unmarshal([]byte(line), &m)
		code, _ := m.Params.Arguments["code"].(string)
		if m.Params.Name == "browser_fill_form" || strings.Contains(code, "dispatchEvent") {
			order = append(order, strings.Join(regexp.MustCompile(`"(?:target":"(e\d)|e\d"\))`).FindAllString(line+code, -1), ""))
		}
	}
	if got := strings.Join(order, "|"); len(order) != 4 || !strings.Contains(order[0], "e1") || !strings.Contains(order[0], "e2") || !strings.Contains(order[1], "e3") || !strings.Contains(order[2], "e4") || !strings.Contains(order[3], "e5") {
		t.Errorf("the order is %q", got)
	}
	// Enter is a call of its own, after the value.
	if said := g.call("browser_type", map[string]any{"target": "e4", "text": "QA_PASSWORD", "submit": true, "slowly": true}); said != "Typed QA_PASSWORD in the field.\nran browser_press_key" || !strings.Contains(sent(), `{"key":"Enter"}`) {
		t.Errorf("with submit: %q", said)
	}
	if strings.Contains(strings.Join(g.said, "\n"), qaPassword) {
		t.Error("an answer has the password")
	}
}

func TestTheSessionGetsOnlyCleanedTextFiles(t *testing.T) {
	g, dir, _ := fakeGuarded(t, shopAccount(t), "https://app.example.com")
	said := g.call("browser_console_messages", map[string]any{})
	if want := "[LOG] QA_PASSWORD QA_USERNAME\n- [Snapshot](./page-1.yml) in ./data.csv\n- report.pdf was not kept"; !strings.HasPrefix(said, want) {
		t.Errorf("it says %q", said)
	}
	got := map[string]string{}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		got[e.Name()] = string(b)
	}
	want := map[string]string{"page-1.yml": `textbox: "QA_PASSWORD of QA_USERNAME"`, "data.csv": "a,QA_PASSWORD\n", "QA_PASSWORD.txt": "x"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the session has %q", got)
	}
}

// Calls sent together reach Playwright one after another, and one that was cancelled is not run.
func TestTheBrowserRunsOneCallAtATime(t *testing.T) {
	g, _, sent := fakeGuarded(t, nil, "")
	for i, tool := range []string{"browser_wait_for", "browser_hover", "browser_close"} {
		fmt.Fprintf(g.in, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q}}`+"\n", 100+i, tool)
	}
	fmt.Fprintln(g.in, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":101}}`)
	time.Sleep(100 * time.Millisecond)
	if strings.Contains(sent(), "browser_close") {
		t.Error("the third call did not wait for the first")
	}
	if first, second := g.next(), g.next(); !strings.Contains(first, `"id":100`) || !strings.Contains(second, `"id":102`) {
		t.Errorf("answers %s and %s", first, second)
	}
	if strings.Contains(sent(), "browser_hover") {
		t.Error("the cancelled call was run")
	}
}

// One that goes over its limit still runs: the next one is not sent until it ends.
func TestACallAfterALateOneWaitsForIt(t *testing.T) {
	g, _, sent := fakeGuarded(t, nil, "")
	limit, late := browserCallLimit, lateCallLimit
	defer func() { browserCallLimit, lateCallLimit = limit, late }()
	browserCallLimit, lateCallLimit = 100*time.Millisecond, 20*time.Millisecond
	if said := g.call("browser_wait_for", map[string]any{}); !strings.Contains(said, "did not answer in time") {
		t.Errorf("a slow call: %s", said)
	}
	if said := g.call("browser_hover", map[string]any{}); !strings.Contains(said, "was not run") || strings.Contains(sent(), "browser_hover") {
		t.Errorf("a call while the slow one runs: %s", said)
	}
	browserCallLimit, lateCallLimit = limit, late
	said := g.call("browser_resize", map[string]any{})
	if _, after, ended := strings.Cut(sent(), "the wait ended"); said != "ran browser_resize" || !ended || !strings.Contains(after, "browser_resize") {
		t.Errorf("a call that waited: %s, %s", said, sent())
	}
}

func TestOnlyTheFolderOfThisRunIsRemoved(t *testing.T) {
	files := filepath.Join(t.TempDir(), browserFiles)
	kept := filepath.Join(files, "mine", "notes.txt")
	_ = os.MkdirAll(filepath.Dir(kept), 0o700)
	_ = os.WriteFile(kept, []byte("x"), 0o600)
	q := QABrowserServer{Dir: t.TempDir(), Files: files, Service: ownService(nil, "/nonexistent", "", "")}
	if err := q.Serve(context.Background(), strings.NewReader(""), io.Discard, io.Discard); err == nil {
		t.Error("it started")
	}
	if b, err := os.ReadFile(kept); err != nil || string(b) != "x" {
		t.Errorf("what was there is gone: %v", err)
	}
	if left, _ := filepath.Glob(files + "-*"); len(left) > 0 {
		t.Errorf("it left %v", left)
	}
}

type noService struct{ err error }

func (n noService) Ask(context.Context, QARequest) (QAReply, error) { return QAReply{}, n.err }

func TestTheBrowserDoesNotStartWithoutItsAccount(t *testing.T) {
	for name, service := range map[string]QAService{
		"the lookup fails": noService{errors.New("no account here")},
		"it was removed":   ownService(&QAProfileAccount{Profile: qaProfile(t), Project: "shop"}, "/nonexistent", "", ""),
	} {
		q := QABrowserServer{Dir: t.TempDir(), Files: filepath.Join(t.TempDir(), "f"), Service: service}
		if err := q.Serve(context.Background(), strings.NewReader(""), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "account") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if s := fmt.Sprintf("%v %+v %#v", QAValue{Name: "N", Value: "hush"}, []QAValue{{Name: "N", Value: "hush"}}, QAValue{Name: "N", Value: "hush"}); strings.Contains(s, "hush") {
		t.Errorf("printed: %s", s)
	}
}

func TestAllowSiteCommandIsOneAPersonCanPaste(t *testing.T) {
	got := QAAllowSiteCommand(config.Profile{Name: "work"}, config.QAAccount{Project: "shop", Codebase: "it's $HOME"})
	if want := `poimo-agent qa allow-site --profile work --project shop --codebase 'it'\''s $HOME' --site`; got != want {
		t.Errorf("%s", got)
	}
}
