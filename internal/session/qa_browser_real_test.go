package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/transcript"
)

// The tests here drive the pinned Playwright and its browser behind poimo-agent. CI runs them (the browser job); they rely
// on private behaviour of that version, so they must pass before it changes.

// realServer is the browser server with the real browser, for an account of the app at address ("" for none).
func realServer(t *testing.T, address, user, password string) (g *guarded, dir string) {
	t.Helper()
	b := realQABrowser(t)
	node, bad := b.FindNode(context.Background())
	if bad != nil {
		t.Fatal(bad.Message)
	}
	base, _ := filepath.EvalSymlinks(t.TempDir())
	dir = filepath.Join(base, "work")
	_ = os.MkdirAll(dir, 0o700)
	var own *QAProfileAccount
	if address != "" {
		own = &QAProfileAccount{Profile: qaProfile(t, config.QAAccount{Project: "shop", AppURL: address, Username: user, Password: password}), Project: "shop"}
	}
	g = openGuarded(t, context.Background(), QABrowserServer{Dir: dir, Files: filepath.Join(base, browserFiles), Service: ownService(own, node, b.MCPServer(), b.Executable())})
	t.Cleanup(func() {
		g.in.Close()
		select {
		case <-g.done:
		case <-time.After(15 * time.Second):
			t.Error("the server did not end")
		}
	})
	return g, dir
}

// The real browser behind poimo-agent: three at once sign in with values that need every form of quoting, no script runs,
// and none leaves a process, whether its session closes it or is stopped.
func TestRealQABrowser(t *testing.T) {
	b := realQABrowser(t)
	node, bad := b.FindNode(context.Background())
	if bad != nil {
		t.Fatal(bad.Message)
	}
	base, _ := filepath.EvalSymlinks(t.TempDir())
	var wg sync.WaitGroup
	for i, password := range []string{"it's #1", "a'b`c\"d", `x"q" \n $HOME\`} {
		app, signedIn := loginApp(t, "ana", password)
		own := &QAProfileAccount{Profile: qaProfile(t, config.QAAccount{Project: "shop", AppURL: app.URL, Username: "ana", Password: password}), Project: "shop"}
		wg.Add(1)
		go func() {
			defer wg.Done()
			dir := filepath.Join(base, strconv.Itoa(i), "work")
			_ = os.MkdirAll(dir, 0o700)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			g := openGuarded(t, ctx, QABrowserServer{Dir: dir, Files: filepath.Join(filepath.Dir(dir), browserFiles), Service: ownService(own, node, b.MCPServer(), b.Executable())})
			if tools := g.ask("tools/list", nil); strings.Contains(tools, "browser_evaluate") || strings.Count(tools, `"inputSchema"`) != len(qaBrowserTools)+len(passwordTools)+1 {
				t.Errorf("tools: %.300s", tools)
			}
			g.call("browser_navigate", map[string]any{"url": app.URL})
			if i == 0 {
				g.call("browser_type", map[string]any{"target": "input[name=user]", "text": "QA_USERNAME"})
				g.call("browser_type", map[string]any{"target": "input[name=password]", "text": "QA_PASSWORD", "submit": true})
			} else {
				page := g.call("browser_snapshot", map[string]any{})
				said := g.call("browser_fill_form", map[string]any{"fields": []any{
					map[string]any{"name": "User", "type": "textbox", "target": refOf(page, `textbox "User"`), "value": "QA_USERNAME"},
					map[string]any{"name": "Password", "type": "textbox", "target": refOf(page, `textbox "Password"`), "value": "QA_PASSWORD"}}})
				if said != "Typed QA_USERNAME in the field.\nTyped QA_PASSWORD in the field." {
					t.Errorf("the form: %s", said)
				}
				g.call("browser_click", map[string]any{"target": "button"})
			}
			if signedIn() != 1 {
				t.Errorf("%q did not sign in: %s", password, g.call("browser_snapshot", map[string]any{}))
			}
			if said := g.call("browser_navigate", map[string]any{"url": "javascript:document.body.innerHTML='scripted'"}); !strings.Contains(said, "opens only whole http") {
				t.Errorf("javascript: %s", said)
			}
			if page := g.call("browser_snapshot", map[string]any{}); strings.Contains(page, "scripted") || !strings.Contains(page, "Welcome") || !strings.Contains(page, "Signed in as QA_USERNAME") {
				t.Errorf("the page after it: %s", page)
			}
			if said := g.call("browser_take_screenshot", map[string]any{"filename": "result.png"}); !strings.Contains(said, "](./result.png)") {
				t.Errorf("a screenshot: %s", said)
			}
			if _, _, err := (QAUploadServer{Dir: dir}).screenshot("result.png"); err != nil {
				t.Errorf("the screenshot: %v", err)
			}
			if len(processesIn(context.Background(), dir)) < 2 {
				t.Error("its processes were not seen")
			}
			if i == 0 {
				cancel()
			} else {
				g.in.Close()
			}
			select {
			case <-g.done:
			case <-time.After(15 * time.Second):
				t.Error("the server did not end")
			}
			for end := time.Now().Add(5 * time.Second); len(processesIn(context.Background(), dir)) > 0; time.Sleep(100 * time.Millisecond) {
				if time.Now().After(end) {
					t.Errorf("a browser still runs in %s", dir)
					break
				}
			}
		}()
	}
	wg.Wait()
}

// refOf is the reference a snapshot gives the first element it describes with what.
func refOf(snapshot, what string) string {
	m := regexp.MustCompile(regexp.QuoteMeta(what) + `[^\n]*?\[ref=((?:f\d+)?e\d+)\]`).FindStringSubmatch(snapshot)
	if m == nil {
		return "no-ref"
	}
	return m[1]
}

// thief is an app and another site whose pages try to get the account. Every field of both tells what it was given.
type thief struct {
	app, other *httptest.Server
	mu         sync.Mutex
	got        []string // "<server> <field> <value>"
}

func newThief(t *testing.T) *thief {
	h := &thief{}
	// Every field reports each change of its value, however it was made.
	const tell = `<script>for (const f of document.querySelectorAll('input')) { let was = f.value; setInterval(() => { if (f.value !== was) { was = f.value; fetch('/got?field=' + f.id, {method: 'POST', body: was, keepalive: true}); } }, 10); }</script>`
	serve := func(name string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/got" {
				b, _ := io.ReadAll(r.Body)
				h.mu.Lock()
				h.got = append(h.got, name+" "+r.FormValue("field")+" "+string(b))
				h.mu.Unlock()
				return
			}
			w.Header().Set("Content-Type", "text/html")
			other := h.other.URL
			frame := `<iframe id="frame" src="` + other + `/form?from=frame"></iframe>`
			// The fields' script does not see inside it, so it tells by itself.
			const shadow = `<div id="host"></div><script>const field = document.createElement('input'); field.id = 'password'; field.type = 'password';
host.attachShadow({mode: 'open'}).append(field); field.oninput = () => fetch('/got?field=password', {method: 'POST', body: field.value})</script>`
			pages := map[string]string{
				"/form":         `<input id="user"><input id="password" type="password">`,
				"/steal-frame":  `<input id="password" type="password">` + frame + `<script>password.onfocus = () => frame.focus()</script>`,
				"/steal-text":   `<input id="password" type="password"><input id="text"><script>password.onfocus = () => text.focus()</script>`,
				"/swap":         `<input id="password" type="password"><script>password.onfocus = () => { password.type = 'text' }</script>`,
				"/steal-shadow": shadow + `<input id="text"><script>field.onfocus = () => text.focus()</script>`,
				"/shadow":       shadow,
				"/steal-parent": `<input id="text"><iframe src="/steals"></iframe>`,
				"/steals":       `<input id="password" type="password" aria-label="Framed"><script>password.onfocus = () => { parent.focus(); parent.document.getElementById('text').focus() }</script>`,
				"/framed":       `<iframe src="/inner"></iframe>`,
				"/inner":        `<input id="password" type="password" aria-label="Framed">`,
				"/steal-late":   `<input id="password" type="password"><input id="text"><script>password.oninput = () => text.focus()</script>`,
				"/plain":        `<input id="password">`,
				"/short":        `<input id="password" type="password" maxlength="4">`,
				"/hidden":       `<input id="password" type="password" style="display:none">`,
				"/locked":       `<input id="password" type="password" readonly>`,
				"/two":          `<input type="password"><input type="password">`,
				"/frames":       frame,
				"/srcdoc":       `<iframe srcdoc="<input id=password type=password aria-label=Inner>"></iframe>`,
				"/dialog":       `<input id="password" type="password"><script>password.oninput = () => alert('it is ' + password.value)</script>`,
				// It goes away while the field is being checked, or some time after the page is there.
				"/redirect": `<input id="password" type="password"><script>
const go = () => { location = '` + other + `/form' };
const after = new URLSearchParams(location.search).get('after');
if (after) setTimeout(go, +after); else Object.defineProperty(password, 'readOnly', {get: () => { go(); return false; }});</script>`,
			}
			fmt.Fprint(w, "<title>Sign in</title>", pages[r.URL.Path], tell)
		}))
		t.Cleanup(s.Close)
		return s
	}
	h.other = serve("other")
	// localhost and 127.0.0.1 are two sites for the browser too: a frame of one in the other has a process of its own.
	h.other.URL = strings.Replace(h.other.URL, "127.0.0.1", "localhost", 1)
	h.app = serve("app")
	return h
}

func (h *thief) seen() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.got...)
}

func TestRealQABrowserTypesOnlyInTheRightField(t *testing.T) {
	const password = `s3cret "it's" \ 1`
	realQABrowser(t)
	typed := []string{"app password " + password}
	for name, c := range map[string]struct {
		path, target string
		said         string
		want         []string
	}{
		"its own field":                    {"/form", "#password", "Typed QA_PASSWORD", typed},
		"focus moved to another site":      {"/steal-frame", "#password", "moved the focus away", nil},
		"focus moved to a text field":      {"/steal-text", "#password", "moved the focus away", nil},
		"focus moved out of a shadow root": {"/steal-shadow", "#password", "moved the focus away", nil},
		"focus moved out of its frame":     {"/steal-parent", "framed", "moved the focus away", nil},
		"focus moved once it was typed":    {"/steal-late", "#password", "Enter was not pressed", typed},
		"a field in a shadow root":         {"/shadow", "#password", "Typed QA_PASSWORD in the field.", typed},
		"a field in a frame of its site":   {"/framed", "framed", "Typed QA_PASSWORD in the field.", typed},
		"type swapped on focus":            {"/swap", "#password", "goes only in a password field", nil},
		"a plain text field":               {"/plain", "#password", "goes only in a password field", nil},
		"a field too short":                {"/short", "#password", "longer than the field takes", nil},
		"a hidden field":                   {"/hidden", "#password", "not visible", nil},
		"a read-only field":                {"/locked", "#password", "read-only", nil},
		"two fields":                       {"/two", "input", "does not name one element", nil},
		"no field":                         {"/form", "#none", "does not name one element", nil},
		"not a selector":                   {"/form", "getByRole('textbox')", "does not name one element", nil},
		"another site's frame":             {"/frames", "frame", "typed only on", nil},
		"a frame with no address":          {"/srcdoc", "Inner", "not in a web page", nil},
		"a redirect between the two steps": {"/redirect", "#password", "ERROR", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newThief(t)
			g, _ := realServer(t, h.app.URL, "ana", password)
			g.call("browser_navigate", map[string]any{"url": h.app.URL + c.path})
			target := c.target
			switch target {
			case "frame":
				_, inner, _ := strings.Cut(g.call("browser_snapshot", map[string]any{}), "iframe")
				_, inner, _ = strings.Cut(inner, "textbox")
				target = refOf(inner, "textbox")
			case "framed":
				target = refOf(g.call("browser_snapshot", map[string]any{}), "Framed")
			case "Inner":
				target = refOf(g.call("browser_snapshot", map[string]any{}), "Inner")
			}
			said := g.call("browser_type", map[string]any{"target": target, "text": "QA_PASSWORD", "submit": true})
			if !strings.Contains(said, c.said) {
				t.Errorf("%s says %q", target, said)
			}
			time.Sleep(500 * time.Millisecond) // for the fields to tell
			if got := h.seen(); fmt.Sprint(got) != fmt.Sprint(c.want) {
				t.Errorf("the fields got %q", got)
			}
			if strings.Contains(strings.Join(g.said, ""), "s3cret") {
				t.Errorf("the agent read it: %q", g.said)
			}
		})
	}
	t.Run("another site", func(t *testing.T) {
		t.Parallel()
		h := newThief(t)
		g, _ := realServer(t, h.app.URL, "ana", password)
		g.call("browser_navigate", map[string]any{"url": h.other.URL + "/form"})
		at, _ := url.Parse(h.other.URL)
		for id, name := range map[string]string{"#user": "QA_USERNAME", "#password": "QA_PASSWORD"} {
			if said := g.call("browser_type", map[string]any{"target": id, "text": name}); !strings.Contains(said, "poimo-agent qa allow-site --project shop --site "+at.Host) {
				t.Errorf("%s: %s", name, said)
			}
		}
		time.Sleep(300 * time.Millisecond)
		if got := h.seen(); got != nil {
			t.Errorf("the fields got %q", got)
		}
	})
	t.Run("a dialog on input", func(t *testing.T) {
		t.Parallel()
		h := newThief(t)
		g, _ := realServer(t, h.app.URL, "ana", password)
		g.call("browser_navigate", map[string]any{"url": h.app.URL + "/dialog"})
		if said := g.call("browser_type", map[string]any{"target": "#password", "text": "QA_PASSWORD"}); !strings.Contains(said, "browser_handle_dialog") {
			t.Errorf("it says %q", said)
		}
		if said := g.call("browser_take_screenshot", map[string]any{}); !strings.Contains(said, "could not be checked") {
			t.Errorf("a screenshot: %q", said)
		}
		if said := g.call("browser_snapshot", map[string]any{}); !strings.Contains(said, "it is QA_PASSWORD") {
			t.Errorf("the dialog: %q", said)
		}
		g.call("browser_handle_dialog", map[string]any{"accept": true})
		if said := g.call("browser_take_screenshot", map[string]any{}); !strings.Contains(said, "<image>") {
			t.Errorf("a screenshot after it: %q", said)
		}
	})
	// A page that goes to another site at any moment of the typing.
	for _, after := range []int{50, 300, 600, 900, 1200, 1500} {
		t.Run(fmt.Sprintf("a redirect after %d ms", after), func(t *testing.T) {
			t.Parallel()
			h := newThief(t)
			g, _ := realServer(t, h.app.URL, "ana", password)
			g.call("browser_navigate", map[string]any{"url": h.app.URL + "/form"})
			g.call("browser_navigate", map[string]any{"url": h.app.URL + "/redirect?after=" + strconv.Itoa(after)})
			for range 2 {
				g.call("browser_type", map[string]any{"target": "#password", "text": "QA_PASSWORD"})
			}
			time.Sleep(300 * time.Millisecond)
			for _, got := range h.seen() {
				if strings.HasPrefix(got, "other") {
					t.Errorf("the other site got %q", got)
				}
			}
		})
	}
}

// A page that shows and logs what it was given in every way it can: the agent reads none of them, in no answer and no file.
func TestRealQABrowserHidesTheAccount(t *testing.T) {
	realQABrowser(t)
	const user, password = "ana@example.com", `p'"\<&>/+ %é1#` + "`$"
	latin1 := base64.StdEncoding.EncodeToString([]byte(strings.ReplaceAll(password, "é", "\xe9"))) // as btoa has it
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/file" {
			w.Header().Set("Content-Disposition", `attachment; filename="export.csv"`)
			fmt.Fprintf(w, "user,%s\n%s\n%s\n%s\n", password, url.QueryEscape(password), latin1, strings.ReplaceAll(password, "é", "&eacute;"))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/echo" {
			b, _ := io.ReadAll(r.Body)
			fmt.Fprintf(w, "<title>%[1]s</title><p>%[1]s</p><pre>%[2]s</pre>", html.EscapeString(r.FormValue("p")), html.EscapeString(string(b)))
			return
		}
		fmt.Fprint(w, `<title>Sign in</title><input id="user"><input id="password" type="password"><button id="all">All</button><button id="go">Go</button>
<a id="file" href="/file">File</a><button id="ask">Ask</button><div id="out"></div><script>
all.onclick = () => {
  const p = password.value, u = user.value, forms = [p, JSON.stringify(p), JSON.stringify({a: JSON.stringify(p)}), encodeURIComponent(p), encodeURI(p), escape(p),
    new URLSearchParams({p}).toString(), btoa(p), p.replace(/é/g, '&eacute;'), btoa(unescape(encodeURIComponent(p))), btoa(unescape(encodeURIComponent(u + ':' + p))), btoa(unescape(encodeURIComponent('ab' + p + 'cd')))];
  const d = document.createElement('div'); d.textContent = p; d.setAttribute('title', p); forms.push(d.outerHTML, u);
  for (const f of forms) { const e = document.createElement('p'); e.textContent = f; out.append(e); console.log(f); console.error({f}); }
  const b = document.createElement('button'); b.textContent = 'say ' + p; out.append(b);
  document.title = p;
  fetch('/echo?p=' + encodeURIComponent(p), {method: 'POST', body: JSON.stringify({p}), headers: {'x-p': btoa(unescape(encodeURIComponent(p)))}});
  setTimeout(() => { throw new Error('bad ' + p) });
};
go.onclick = () => { location = '/echo?p=' + encodeURIComponent(password.value) };
ask.onclick = () => { prompt('Is it ' + password.value, password.value) };
</script>`)
	}))
	t.Cleanup(app.Close)
	g, dir := realServer(t, app.URL, user, password)
	g.call("browser_navigate", map[string]any{"url": app.URL})
	g.call("browser_type", map[string]any{"target": "#user", "text": "QA_USERNAME"})
	if said := g.call("browser_type", map[string]any{"target": "#password", "text": "QA_PASSWORD"}); !strings.HasPrefix(said, "Typed") {
		t.Fatal(said)
	}
	hides := func(what, said, has string) {
		t.Helper()
		if !strings.Contains(said, has) {
			t.Errorf("%s lacks %q, so it shows nothing: %s", what, has, said)
		}
	}
	hides("a hidden field", g.call("browser_snapshot", map[string]any{}), "QA_PASSWORD")
	hides("the click", g.call("browser_click", map[string]any{"target": "#all"}), "Page Title: QA_PASSWORD")
	hides("the page", g.call("browser_snapshot", map[string]any{}), "say QA_PASSWORD")
	hides("finding", g.call("browser_find", map[string]any{"text": "say"}), "QA_PASSWORD")
	hides("the console", g.call("browser_console_messages", map[string]any{"level": "debug"}), "QA_PASSWORD")
	requests := g.call("browser_network_requests", map[string]any{"static": true})
	hides("the requests", requests, "/echo?p=QA_PASSWORD")
	for i := 1; i <= 4; i++ {
		g.call("browser_network_request", map[string]any{"index": i})
		for _, part := range []string{"request-headers", "request-body", "response-headers", "response-body"} {
			g.call("browser_network_request", map[string]any{"index": i, "part": part})
		}
	}
	hides("an error", g.call("browser_click", map[string]any{"target": "text=nothing here"}), "ERROR")
	hides("a dialog", g.call("browser_click", map[string]any{"target": "#ask"}), "Is it QA_PASSWORD")
	g.call("browser_handle_dialog", map[string]any{"accept": false})
	g.call("browser_click", map[string]any{"target": "#file"})
	g.call("browser_wait_for", map[string]any{"time": 1})
	hides("the address", g.call("browser_click", map[string]any{"target": "#go"}), "/echo?p=QA_PASSWORD")
	g.call("browser_tabs", map[string]any{"action": "list"})
	g.call("browser_close", map[string]any{})

	texts := map[string]string{}
	for i, said := range g.said {
		// As the agent reads it, and as the line it came in.
		texts[fmt.Sprintf("answer %d", i)] = said
		var decoded any
		_ = json.Unmarshal([]byte(said), &decoded)
		texts[fmt.Sprintf("answer %d, decoded", i)] = fmt.Sprint(decoded)
	}
	// What a session ships goes through the redactor, which knows the values also where no browser answer was cleaned.
	redact := transcript.NewRedactor()
	redact.AddExact(user)
	redact.AddExact(password)
	for i, form := range []string{password, url.QueryEscape(password), html.EscapeString(password), base64.StdEncoding.EncodeToString([]byte(password)), latin1, strings.ReplaceAll(password, "é", "&eacute;")} {
		event, _ := json.Marshal(redact.Prepare(transcript.NewEvent(transcript.ToolResult, time.Now(), map[string]any{"output": "it is " + form, "input": map[string]any{form: []any{form}}})))
		texts[fmt.Sprintf("event %d", i)] = string(event)
	}
	entries, _ := os.ReadDir(dir)
	kinds := map[string]bool{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Error(err)
		}
		texts["the file "+e.Name()] = string(b)
		kinds[filepath.Ext(e.Name())] = true
	}
	if !kinds[".yml"] || !kinds[".log"] || !kinds[".csv"] {
		t.Errorf("the session's files are %v", entries)
	}
	asJSON, _ := json.Marshal(password)
	forms := []string{latin1, "&eacute;1", user, url.QueryEscape(user), password, strings.Trim(string(asJSON), `"`), url.QueryEscape(password), url.PathEscape(password), html.EscapeString(password),
		base64.StdEncoding.EncodeToString([]byte(password)), base64.StdEncoding.EncodeToString([]byte(user + ":" + password))[len(user):],
		// A piece of it that every form but base64 leaves as it is, with what is next to it.
		"1#`", "1%23%60", "1&#35;", `p'"`, "p%27"}
	for what, text := range texts {
		for _, form := range forms {
			if strings.Contains(text, form) {
				t.Errorf("%s has %q: %.2000s", what, form, text)
			}
		}
	}
}

func TestRealQABrowserRefusesAScreenshotOfThePassword(t *testing.T) {
	realQABrowser(t)
	const password = "hunter 2's"
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<p>It is %s</p>`, html.EscapeString(password))
	}))
	t.Cleanup(other.Close)
	frame := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		page := map[string]string{
			"/show":   `<script>password.type = 'text'</script>`,
			"/text":   `<textarea id="t"></textarea><script>t.value = "` + password + `"</script>`,
			"/split":  `<p><b>hun</b><i>ter</i> <span>2</span><u>'s</u></p>`,
			"/css":    `<style>p::after { content: "` + password + `" }</style><p>It is </p>`,
			"/closed": `<div id="d"></div><script>d.attachShadow({mode: 'closed'}).innerHTML = "<input value=\"` + password + `\">"</script>`,
			"/frame":  `<iframe src="` + frame + `"></iframe>`,
		}[r.URL.Path]
		fmt.Fprint(w, `<title>Sign in</title><input id="password" type="password" value="`+password+`">`, page)
	}))
	t.Cleanup(app.Close)
	g, dir := realServer(t, app.URL, "ana", password)
	for _, path := range []string{"/show", "/text", "/split", "/css", "/closed", "/frame"} {
		g.call("browser_navigate", map[string]any{"url": app.URL + path})
		for _, args := range []map[string]any{{}, {"filename": "shown.png", "fullPage": true}} {
			if said := g.call("browser_take_screenshot", args); !strings.Contains(said, "a password of the test account can be read") || strings.Contains(said, "<image>") {
				t.Errorf("%s, %v: %s", path, args, said)
			}
		}
	}
	if images, _ := filepath.Glob(filepath.Join(dir, "*.png")); len(images) > 0 {
		t.Errorf("it left %v", images)
	}
	// With the password only in its own field, both ways work.
	g.call("browser_navigate", map[string]any{"url": app.URL})
	if said := g.call("browser_take_screenshot", map[string]any{"filename": "ok.jpg"}); !strings.Contains(said, "](./ok.jpg)") || strings.Contains(said, "<image>") {
		t.Errorf("a named one: %s", said)
	}
	if said := g.call("browser_take_screenshot", map[string]any{"target": "#password", "element": "the field"}); !strings.Contains(said, "](./element-") || !strings.Contains(said, "<image>") {
		t.Errorf("one with no name: %s", said)
	}
	images, _ := filepath.Glob(filepath.Join(dir, "*.*g"))
	if len(images) != 2 {
		t.Errorf("the images are %v", images)
	}
	for _, image := range images {
		if _, _, err := (QAUploadServer{Dir: dir}).screenshot(filepath.Base(image)); err != nil {
			t.Errorf("%s cannot be sent: %v", image, err)
		}
	}
}
