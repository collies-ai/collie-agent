package session

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/collies-ai/collie-agent/internal/transcript"
)

// What poimo-agent itself runs in Playwright (browser_run_code_unsafe, which the agent does not have): typing an account
// and looking for a password on the page. It relies on how the pinned version works: the tests with the real browser
// (TestRealQABrowser...) must pass before it changes.

// privateLimit bounds one of these calls, which a page's own script can block.
const privateLimit = 30 * time.Second

var snapshotRef = regexp.MustCompile(`^(?:f\d+)?e\d+$`)

// checkField says why an element is not one to type the value in. It runs in the page.
const checkField = `(el, a) => {
  const w = el.ownerDocument && el.ownerDocument.defaultView;
  if (!el.isConnected || !w) return 'gone';
  const input = el instanceof w.HTMLInputElement;
  if (a.password ? !input || el.type !== 'password'
    : !(el instanceof w.HTMLTextAreaElement) && !(input && ['text', 'email', 'tel', 'search', 'url', 'number', 'password'].includes(el.type))) return 'type';
  if (el.disabled || el.readOnly) return 'locked';
  if (el.maxLength >= 0 && a.length > el.maxLength) return 'long';
  return '';
}`

// whereField is the origin of the frame an element is in, as the browser has it, not the page, whether it is one to type
// in, and its maxlength. It comes before a value is asked for: one that was handed out counts as typed.
const whereField = `async (page) => {
  const say = (more) => ({nonce: {nonce}, ...more});
  let el;
  try { el = await {locator}.elementHandle({timeout: 5000}); } catch (e) { return say({why: 'target'}); }
  try { await el.waitForElementState('visible', {timeout: 2000}); } catch (e) { return say({why: 'hidden'}); }
  try {
    const frame = await el.ownerFrame();
    const why = await el.evaluate({check}, {password: {password}, length: 0});
    const room = why ? -1 : await el.evaluate((el) => el.maxLength);
    return say({why, room, origin: frame ? {origin}(frame.url()) : ''});
  } catch (e) { return say({why: 'gone'}); }
}`

const pageOrigin = `((url) => (/^https?:\/\/[^\/?#]+/i.exec(url) || [''])[0])`

// fillField types a value in one element. First it checks the element and its frame, with the value still here. Then the
// value goes to that same element, never to what has the focus: an element belongs to one document, so after a redirect
// there is none to send it to. One function in the page checks again, focuses, checks again and sets it. A page that moves
// the focus away gets nothing, not even in the right field: Enter would go where the focus is.
const fillField = `async (page) => {
  const until = Date.now() + 10000, say = (why) => ({nonce: {nonce}, why});
  let sent = false;
  try {
    let el;
    try { el = await {locator}.elementHandle({timeout: 5000}); } catch (e) { return say('target'); }
    try { await el.waitForElementState('visible', {timeout: 2000}); } catch (e) { return say('hidden'); }
    const elsewhere = async () => { const f = await el.ownerFrame(); return !f || {origin}(f.url()) !== {approved}; };
    if (await elsewhere()) return say('moved');
    const why = await el.evaluate({check}, {password: {password}, length: {length}});
    if (why) return say(why);
    if (await elsewhere()) return say('moved');
    if (Date.now() > until) return say('late');
    sent = true;
    return say(await el.evaluate((el, a) => {
      const check = {check};
      let why = check(el, a);
      if (why) return why;
      el.focus();
      why = check(el, a);
      if (why) return why;
      const focused = () => {
        if (!el.ownerDocument.hasFocus()) return false;
        for (let at = el; at; ) {
          const root = at.getRootNode();
          if (root.activeElement !== at) return false;
          at = root.host;
        }
        return true;
      };
      if (!focused()) return 'focus';
      const w = el.ownerDocument.defaultView;
      const proto = el instanceof w.HTMLInputElement ? w.HTMLInputElement.prototype : w.HTMLTextAreaElement.prototype;
      Object.getOwnPropertyDescriptor(proto, 'value').set.call(el, a.value);
      const kept = el.value === a.value;
      el.dispatchEvent(new w.InputEvent('input', {bubbles: true, composed: true, inputType: 'insertText'}));
      el.dispatchEvent(new w.Event('change', {bubbles: true}));
      return !kept ? 'changed' : focused() ? 'typed' : 'left';
    }, {password: {password}, length: {length}, value: {value}}));
  } catch (e) {
    return say(sent ? 'unknown' : 'gone');
  }
}`

// readPage is all the text the browser drew, in every frame and in closed shadow roots, and the value of every field but
// the password ones, which it draws as dots.
const readPage = `async (page) => {
  const drawn = [], fields = [];
  const read = async (target) => {
    const session = await page.context().newCDPSession(target);
    try {
      const r = await session.send('DOMSnapshot.captureSnapshot', {computedStyles: []});
      const text = (i) => i >= 0 ? r.strings[i] : '';
      for (const d of r.documents) {
        drawn.push(d.layout.text.map(text).filter((t) => t));
        for (const values of [d.nodes.inputValue, d.nodes.textValue]) {
          if (!values) continue;
          values.index.forEach((node, i) => {
            const attributes = (d.nodes.attributes[node] || []).map(text);
            const at = attributes.findIndex((name, i) => i % 2 === 0 && name.toLowerCase() === 'type');
            if (at >= 0 && attributes[at + 1].trim().toLowerCase() === 'password' && text(d.nodes.nodeName[node]).toUpperCase() === 'INPUT') return;
            fields.push(text(values.value[i]));
          });
        }
      }
    } finally {
      await session.detach().catch(() => {});
    }
  };
  await read(page);
  for (const frame of page.frames()) {
    if (frame === page.mainFrame()) continue;
    try { await read(frame); } catch (e) {
      // One in its parent's process was read with it.
      if (!String(e && e.message).includes('does not have a separate CDP session')) throw e;
    }
  }
  return {nonce: {nonce}, drawn, fields};
}`

// js is a value as a JavaScript literal.
func js(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// private runs code in Playwright and reads what it returned. Everything else Playwright says about the call, its errors
// too, repeats the code, with the value in it: it is dropped here. ok is false when the code returned nothing, as when a
// dialog opened.
func (b *qaBrowser) private(ctx context.Context, code string, with map[string]string, into any) (ok bool) {
	nonce := rand.Text()
	pairs := []string{"{nonce}", js(nonce), "{origin}", pageOrigin, "{check}", checkField}
	for name, text := range with {
		pairs = append(pairs, "{"+name+"}", text)
	}
	ctx, cancel := context.WithTimeout(ctx, privateLimit)
	defer cancel()
	answer, err := b.ask(ctx, "tools/call", map[string]any{"name": "browser_run_code_unsafe", "arguments": map[string]any{"code": strings.NewReplacer(pairs...).Replace(code)}})
	if err != nil || answer.failed != "" {
		return false
	}
	_, result, found := strings.Cut(answer.text(), "### Result\n")
	if !found {
		return false
	}
	result, _, _ = strings.Cut(result, "\n")
	var said struct {
		Nonce string `json:"nonce"`
	}
	return json.Unmarshal([]byte(result), &said) == nil && said.Nonce == nonce && json.Unmarshal([]byte(result), into) == nil
}

const (
	pageNoField = "target does not name one element of the page. Take a browser_snapshot and pass the field's ref (e.g. e5)."
	pageSilent  = "the page did not answer. If it has a dialog open, use browser_handle_dialog; then look at the page and try again."
)

func locatorOf(target string) string {
	if snapshotRef.MatchString(target) {
		return "page.getByRef(" + js(target) + ")"
	}
	return "page.locator(" + js(target) + ")"
}

// place is a field something can be typed in.
type place struct {
	Why, Origin string
	Room        int // its maxlength, less than 0 for none
}

// locate looks at the field target names, before name is typed there. why is for the agent.
func (b *qaBrowser) locate(ctx context.Context, target, name string, password bool) (at place, why string) {
	at.Room = -1
	if !b.private(ctx, whereField, map[string]string{"locator": locatorOf(target), "password": js(password)}, &at) {
		return at, pageSilent
	}
	if at.Why != "" {
		return at, unfit(at.Why, name, password)
	}
	return at, ""
}

// unfit is why a field is not one to type name in.
func unfit(why, name string, password bool) string {
	switch why {
	case "target":
		return pageNoField
	case "type":
		if password {
			return name + " goes only in a password field, and this is not one. If the page shows what is typed, hide it first."
		}
		return "this is not a text field."
	case "locked":
		return "the field is disabled or read-only."
	case "hidden":
		return "the field is not visible."
	case "long":
		return name + " is longer than the field takes (its maxlength)."
	}
	return "the page changed meanwhile. Take a browser_snapshot and try again."
}

// fill types what name stands for in the field target names. why says, for the agent, what kept it from that.
func (b *qaBrowser) fill(ctx context.Context, target, name string) (why string) {
	const nothing = "Nothing was typed: "
	at, why := b.locate(ctx, target, name, name != qaUsernameName)
	if why != "" {
		return nothing + why
	}
	reply, err := b.service(ctx, QARequest{Op: qaFill, Name: name, Origin: at.Origin, Room: at.Room})
	if err != nil {
		return nothing + sentence(err)
	}
	if len(reply.Values) != 1 {
		return nothing + "poimo-agent had no value for it."
	}
	v := reply.Values[0]
	var filled struct{ Why string }
	if !b.private(ctx, fillField, map[string]string{"locator": locatorOf(target), "approved": js(at.Origin), "password": js(v.Password),
		"length": js(utf16Len(v.Value)), "value": js(v.Value)}, &filled) {
		return "It is not known whether " + v.Name + " was typed: " + pageSilent
	}
	switch filled.Why {
	case "typed":
		return ""
	case "focus":
		return nothing + "the page moved the focus away from this field."
	case "left":
		return "Typed " + v.Name + " in the field, and the page then moved the focus: Enter was not pressed, nor any later field filled. Look at the page and go on from there."
	case "changed":
		return "The page changed what was typed for " + v.Name + ": look at the field before you go on."
	case "unknown":
		return "The page changed while " + v.Name + " was being typed: look at it before you go on."
	}
	return nothing + unfit(filled.Why, name, v.Password)
}

// utf16Len is a text's length as a page counts it.
func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// showsPassword says whether a password can be read on the page now; ok is false when that could not be found out.
func (b *qaBrowser) showsPassword(ctx context.Context) (shows, ok bool) {
	var page struct {
		Drawn  [][]string `json:"drawn"`
		Fields []string   `json:"fields"`
	}
	if !b.private(ctx, readPage, nil, &page) || len(page.Drawn) == 0 {
		return false, false
	}
	for _, field := range page.Fields {
		if b.passwords.Found(field) || b.packed.Found(withoutSpaces(field)) {
			return true, true
		}
	}
	for _, drawn := range page.Drawn {
		// Its characters can be in elements of their own, and in more than one line.
		if b.passwords.Found(strings.Join(drawn, "\n")) || b.packed.Found(withoutSpaces(strings.Join(drawn, ""))) {
			return true, true
		}
	}
	return false, true
}

func withoutSpaces(s string) string { return strings.Join(strings.Fields(s), "") }

// remember keeps every value the session was ever given out of what the agent reads from now on.
func (b *qaBrowser) remember(values []QAValue) error {
	added := false
	for _, v := range values {
		if key := v.Name + "\x00" + v.Value; v.Value != "" && !b.known[key] {
			b.known[key] = true
			b.hidden = append(b.hidden, transcript.Hidden{Value: v.Value, As: v.Name})
			if v.Password {
				b.secret = append(b.secret, transcript.Hidden{Value: v.Value, As: v.Name})
				b.pack = append(b.pack, transcript.Hidden{Value: withoutSpaces(v.Value), As: v.Name})
			}
			added = true
		}
	}
	if !added && b.passwords != nil {
		return nil
	}
	all, err := transcript.NewHider(b.hidden...)
	if err != nil {
		return err
	}
	b.hider.Store(all.WithKeys(b.keys...))
	if b.passwords, err = transcript.NewHider(b.secret...); err != nil {
		return err
	}
	b.packed, err = transcript.NewHider(b.pack...)
	return err
}
