package session

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/collies-ai/collie-agent/internal/secrets"
)

// use_passkey: poimo-agent is the device of a passkey prompt. It drives the browser's virtual authenticator with code of
// its own in Playwright, as in qa_page.go, and the same warning holds: TestRealQABrowserPasskeys... must pass before the
// pinned version changes.
//
// A page can use a loaded passkey with no click. So until the first call the browser has no authenticator, and after each
// request the one it has is empty and answers nothing.

const qaPasskeyTool = "use_passkey"

const (
	// passkeyLimit is how long a request waits for the page, unless the server has another.
	passkeyLimit = 2 * time.Minute
	// passkeyGrace is how much longer it can take to hear that it ended, before the browser is closed.
	passkeyGrace = 20 * time.Second
	// passkeyPoll is how often the browser is asked what came of a request while the agent asks for nothing.
	passkeyPoll = 300 * time.Millisecond
)

var passkeyTool = map[string]any{
	"name": qaPasskeyTool,
	"description": "Answers the passkey prompts of the app you test, which you cannot see nor press. It prepares the next one, and then you press the app's own button. You never see a key. " +
		"A named account's passkeys are kept on this machine for the next sessions. Without a call, a page that asks for a passkey gets none.\n" +
		"- Call it in the tab and on the page that asks, right before you press the button. Reload the page after the call if the app hides its passkey button or uses autofill. A pop-up that asks as it opens may not work.\n" +
		"- It is for one request: it ends at the first use, after about 2 minutes, at your next call of this tool, or when the tab closes.\n" +
		"- After a sign-in, look at what the app did and call it with worked or refused. After refused, call sign_in again: it takes the next saved passkey, until one works or none is left. An app that lost its accounts, such as a development database that was reset, is right to refuse old ones. One made in this same session and then refused is worth reporting.\n" +
		"- A new domain needs a new passkey: that is not an error of the app.\n" +
		"- If the page has a dialog open, use browser_handle_dialog before you call this tool: otherwise the browser may be closed.\n" +
		"- With no passkey and no other way in, say so and hand the check on with pass_task.",
	"inputSchema": map[string]any{"type": "object", "required": []string{"action"}, "properties": map[string]any{
		"action": map[string]any{"type": "string", "enum": []string{"sign_in", "create", "cancel", "worked", "refused"},
			"description": "sign_in: the next request gets a saved passkey. create: the next request makes a new one. cancel: requests fail as if the person closed the prompt, which is also what a page sees on a device with no passkey for it. " +
				"worked, refused: what the app did with the passkey used last"},
		"account": map[string]any{"type": "string", "description": "The account's name, as in test_accounts. Left out: a passkey kept only in this session's memory"},
	}},
}

// passkeyRequest is the one request the browser answers now.
type passkeyRequest struct {
	action, account string
	origins         []string
	until           time.Time
	saved, used     int // how many of what the browser told were handled
}

// passkeyKeep is where the code below keeps a request between its calls: an object of Playwright's that every tab shares.
// No page can reach it.
const passkeyKeep = `((page) => page.context().browser() || page.context())(page)`

// endPasskeys ends the request there is, if any, and says what page is open.
const endPasskeys = `async (page) => {
  const box = {keep}.poimoPasskeys;
  if (box) await box.end();
  const at = [], frames = page.frames();
  for (const f of [page.mainFrame(), ...frames]) { const o = {origin}(f.url()); if (at.length === 0 || o && !at.includes(o)) at.push(o); }
  return {nonce: {nonce}, origins: at, clean: !box || box.clean};
}`

// passkeyReport runs in every document of the tab while a new passkey is awaited, before the page's own code in the ones
// that open meanwhile. It tells the id of each passkey the document makes, and the browser says which document told it.
// What it tells with is taken from the page, and the page sees the same results as without it. A page that kept its own
// create from before is not heard, and then the origin is unknown.
const passkeyReport = `(() => {
  const tell = globalThis[{report}];
  delete globalThis[{report}];
  const on = globalThis.CredentialsContainer && CredentialsContainer.prototype, create = on && on.create;
  if (!tell || !create) return;
  const text = btoa, chars = String.fromCharCode, bytes = Uint8Array;
  on.create = function (...all) {
    const made = create.apply(this, all);
    made.then((c) => { if (c && c.rawId) tell(text(chars(...new bytes(c.rawId)))); }).catch(() => {});
    return made;
  };
})()`

// startPasskeys makes an empty authenticator that answers nothing, then gives it the key, and only then lets it answer.
//
// Its end is here, in Playwright, so that it waits for no call: presence off, no keys, and the browser asked whether any is
// left. Without that answer the browser is closed.
const startPasskeys = `async (page) => {
  const keep = {keep}, say = (why) => ({nonce: {nonce}, why}), old = keep.poimoPasskeys;
  if (old && !old.over) return say('busy');
  if ({origin}(page.url()) !== {approved}) return say('moved');
  const key = {key};
  const soon = (p, ms) => { let t; return Promise.race([p, new Promise((_, no) => { t = setTimeout(() => no(new Error('late')), ms); })]).finally(() => clearTimeout(t)); };
  const box = {page, cdp: null, id: '', added: [], used: [], finding: [], made: new Map(), contexts: new Map(), quiet: null, over: false, clean: false};
  const send = (method, more) => soon(box.cdp.send('WebAuthn.' + method, {authenticatorId: box.id, ...more}), 5000);
  let ending;
  box.end = () => ending = ending || (async () => {
    clearTimeout(box.timer);
    try {
      const off = send('setAutomaticPresenceSimulation', {enabled: false}), none = send('clearCredentials');
      await Promise.all([off, none]);
      box.clean = (await send('getCredentials')).credentials.length === 0;
    } catch (e) {
      // The browser drops the authenticator with its tab, and with the session that made it.
      box.clean = page.isClosed() || await soon(box.cdp.detach(), 5000).then(() => true, () => page.isClosed());
      box.cdp = null;
    }
    if (!box.clean) await soon(keep.close(), 10000).catch(() => {});
    const cdp = box.cdp;
    box.quiet = Promise.all(box.finding).then(async () => {
      if (!cdp || !box.script) return;
      await soon(cdp.send('Page.removeScriptToEvaluateOnNewDocument', {identifier: box.script}), 2000);
      await soon(cdp.send('Runtime.removeBinding', {name: {report}}), 2000);
    }).catch(() => {});
    box.over = true;
  })();
  // Where a passkey was made. The browser does not say it with the passkey. When the rpId is valid for one origin of the page
  // alone, it is that one. Otherwise it is the one of the document that told this passkey's id, or unknown: never a guess.
  // The frames are looked at before anything is awaited, as the page goes on once it has the passkey.
  const madeAt = async ({credentialId, rpId}) => {
    const all = new Set(), fit = new Set();
    for (const frame of page.frames()) {
      let f = frame, o = '';
      while (f && !(o = {origin}(f.url()))) f = f.parentFrame();
      if (!o) continue;
      const host = new URL(o).hostname;
      all.add(o);
      if (host === rpId || host.endsWith('.' + rpId)) fit.add(o);
    }
    const could = fit.size ? fit : all;
    if (could.size === 1) return [...could][0];
    for (const until = Date.now() + 3000; !box.made.has(credentialId) && Date.now() < until;) await new Promise((ok) => setTimeout(ok, 50));
    return box.made.get(credentialId) || '';
  };
  // Without it only the origin of a passkey made in a page with frames is lost.
  const listen = async () => {
    const ask = (method, more) => soon(box.cdp.send(method, more), 2000);
    await ask('Runtime.disable'); // so that it names the documents there are again
    await ask('Runtime.enable');
    await ask('Runtime.addBinding', {name: {report}});
    box.script = (await ask('Page.addScriptToEvaluateOnNewDocument', {source: {script}, runImmediately: true})).identifier;
  };
  try {
    if (old && old.page === page && old.cdp) {
      // The same session: without one for a moment, a request the page has pending would fail.
      old.stop();
      await old.quiet;
      box.cdp = old.cdp;
      old.cdp = null;
      await soon(box.cdp.send('WebAuthn.removeVirtualAuthenticator', {authenticatorId: old.id}), 5000);
    } else {
      if (old && old.cdp) { old.stop(); await soon(old.cdp.detach(), 5000).catch(() => {}); }
      box.cdp = await soon(page.context().newCDPSession(page), 5000);
      await soon(box.cdp.send('WebAuthn.enable', {enableUI: false}), 5000);
    }
    box.id = (await soon(box.cdp.send('WebAuthn.addVirtualAuthenticator', {options: {protocol: 'ctap2', transport: 'internal', hasResidentKey: true,
      hasUserVerification: true, isUserVerified: {verified}, automaticPresenceSimulation: false}}), 5000)).authenticatorId;
    keep.poimoPasskeys = box;
    const added = (e) => {
      if (e.authenticatorId !== box.id || key && e.credential.credentialId === key.credentialId) return;
      const one = {...e.credential, origin: ''};
      box.added.push(one);
      box.finding.push(madeAt(e.credential).then((o) => { one.origin = o; }, () => {}));
      box.end();
    };
    const used = (e) => {
      if (e.authenticatorId !== box.id) return;
      box.used.push({id: e.credential.credentialId, count: e.credential.signCount});
      box.end();
    };
    const closed = () => { box.end(); };
    const opened = ({context: c}) => { if (c.auxData && c.auxData.isDefault) box.contexts.set(c.id, c.origin); };
    const cleared = () => box.contexts.clear();
    const told = (e) => { if (e.name === {report} && !box.made.has(e.payload)) box.made.set(e.payload, box.contexts.get(e.executionContextId) || ''); };
    const heard = [['WebAuthn.credentialAdded', added], ['WebAuthn.credentialAsserted', used], ['Runtime.executionContextCreated', opened],
      ['Runtime.executionContextsCleared', cleared], ['Runtime.bindingCalled', told]];
    for (const [event, f] of heard) box.cdp.on(event, f);
    page.on('close', closed);
    box.stop = () => { page.off('close', closed); if (box.cdp) for (const [event, f] of heard) box.cdp.off(event, f); };
    box.timer = setTimeout(() => box.end(), {limit});
    if ({create}) await listen().catch(() => {});
    if (key) await send('addCredential', {credential: key});
    await send('setAutomaticPresenceSimulation', {enabled: true});
    return say('');
  } catch (e) {
    if (keep.poimoPasskeys === box) await box.end();
    else if (box.cdp) await soon(box.cdp.detach(), 5000).catch(() => soon(keep.close(), 10000).catch(() => {}));
    return say('failed');
  }
}`

// readPasskeys is what came of the request: all of it each time, since an answer can be lost.
const readPasskeys = `async (page) => {
  const box = {keep}.poimoPasskeys;
  if (!box) return {nonce: {nonce}, over: true, clean: true};
  if (box.added.length + box.used.length) await box.end();
  await Promise.all(box.finding);
  return {nonce: {nonce}, over: box.over, clean: box.clean, used: box.used, added: box.added.map((c) =>
    ({credential: c.credentialId, rp_id: c.rpId || '', user: c.userHandle || '', key: c.privateKey, counter: c.signCount, origin: c.origin}))};
}`

// passkeyCode runs one of the pieces above.
func (b *qaBrowser) passkeyCode(ctx context.Context, code string, with map[string]string, into any) bool {
	all := map[string]string{"keep": passkeyKeep}
	for name, text := range with {
		all[name] = text
	}
	return b.private(ctx, code, all, into)
}

func (b *qaBrowser) usePasskey(ctx context.Context, args map[string]any) map[string]any {
	action, _ := args["action"].(string)
	who, _ := args["account"].(string)
	const nothing = "Nothing was prepared: "
	switch action {
	case "worked", "refused":
		// Also with nothing to note: a request the page did not use ends here as with any other call.
		if _, why := b.endPasskey(ctx); why != "" {
			return toolText("Nothing was noted: "+why, true)
		}
		reply, err := b.service(ctx, QARequest{Op: qaPasskeyResult, Account: who, Accepted: action == "worked"})
		if err != nil {
			return toolText("Nothing was noted: "+sentence(err), true)
		}
		return toolText(reply.Said, false)
	case "sign_in", "create", "cancel":
	default:
		return toolText(nothing+"action is one of sign_in, create, cancel, worked and refused.", true)
	}

	found, why := b.endPasskey(ctx)
	switch {
	case why != "":
		return toolText(nothing+why, true)
	case len(found) == 0:
		return toolText(nothing+"try again.", true)
	}
	shown, origins := found[0], make([]string, len(found))
	for i, o := range found {
		origins[i] = originOf(o)
	}
	r := QARequest{Op: qaPasskeyReady, Account: who, Origins: origins}
	if action == "sign_in" {
		r.Op = qaPasskeyLoad
	}
	reply, err := b.service(ctx, r)
	if err != nil {
		return toolText(nothing+sentence(err), true)
	}
	key := "null"
	if p := reply.Passkey; p != nil {
		credential := map[string]any{"credentialId": p.Credential, "isResidentCredential": true, "rpId": p.RPID, "privateKey": p.Key, "signCount": p.Counter}
		if p.User != "" {
			credential["userHandle"] = p.User
		}
		key = js(credential)
	} else if action == "sign_in" {
		return toolText(nothing+"poimo-agent had no passkey for it.", true)
	}
	// Before the code runs: if its answer is lost, what it did is still asked for, and ended.
	limit := passkeyLimit
	if b.q.passkeyLimit > 0 {
		limit = b.q.passkeyLimit
	}
	b.passkey = &passkeyRequest{action: action, account: who, origins: origins, until: time.Now().Add(limit)}
	var started struct{ Why string }
	report := js("poimo" + rand.Text())
	ok := b.passkeyCode(ctx, startPasskeys, map[string]string{"approved": js(shown), "key": key, "create": js(action == "create"),
		"report": report, "script": js(strings.ReplaceAll(passkeyReport, "{report}", report)),
		"verified": js(action != "cancel"), "limit": js(limit.Milliseconds())}, &started)
	switch {
	case !ok:
		return toolText("It is not known whether it was prepared: "+pageSilent, true)
	case started.Why == "moved":
		b.passkey = nil
		return toolText(nothing+"the page changed meanwhile. Look at it and try again.", true)
	case started.Why != "":
		b.passkey = nil
		return toolText(nothing+"the browser did not take it. Try again; if it stays so, call pass_task and say so.", true)
	}
	const ends = " It is for one request, and ends by itself after about 2 minutes."
	const press = " Now press the app's own passkey button in this tab; if the app hides the button or uses autofill, reload the page first."
	whose := "the one of this session"
	if who != "" {
		whose = "one of " + who
	}
	switch action {
	case "sign_in":
		return toolText(fmt.Sprintf("Ready: a saved passkey, %s, made at %s.%s%s", whose, secrets.Passkey{Origin: reply.Passkey.Origin}.MadeAt(), press, ends), false)
	case "create":
		return toolText(fmt.Sprintf("Ready: the next passkey the app asks to make is made and kept as %s.%s%s", whose, press, ends), false)
	}
	return toolText("Ready: passkey requests of this tab now fail as if the person closed the prompt, or had no passkey for the app."+press+" It lasts until you call use_passkey again, or about 2 minutes.", false)
}

// endPasskey ends the request there is, if any, notes what came of it and gives the origins of the page that is open, none
// when the browser was closed. why is what the agent is told when the page did not answer. A browser that did not run the
// end, as with a dialog open, has confirmed nothing: it is closed if a request was there, which the page could use later.
func (b *qaBrowser) endPasskey(ctx context.Context) (origins []string, why string) {
	var page struct {
		Origins []string
		Clean   bool
	}
	had := b.passkey != nil
	if !b.passkeyCode(ctx, endPasskeys, nil, &page) {
		if !had {
			return nil, pageSilent
		}
		b.closeForPasskey(ctx)
		return nil, "the page did not answer, so it is not known what came of the last request. Before you call " + qaPasskeyTool + ", use browser_handle_dialog if the page has a dialog open."
	}
	heard := b.passkeyNews(ctx)
	if page.Clean {
		if !heard {
			return nil, pageSilent
		}
		return page.Origins, ""
	}
	if !had || b.passkey != nil { // or passkeyNews has closed it
		b.closeForPasskey(ctx)
	}
	return nil, ""
}

// passkeyNews asks the browser what came of the request, saves it and leaves what the agent is told in b.news. It is false
// when the browser did not say.
func (b *qaBrowser) passkeyNews(ctx context.Context) bool {
	r := b.passkey
	if r == nil {
		return true
	}
	var seen struct {
		Over, Clean bool
		Added       []QAPasskey
		Used        []struct {
			ID    string
			Count uint32
		}
	}
	if b.late != nil || !b.passkeyCode(ctx, readPasskeys, nil, &seen) {
		if time.Now().After(r.until.Add(passkeyGrace)) {
			b.closeForPasskey(ctx)
		}
		return false
	}
	for ; r.saved < len(seen.Added); r.saved++ {
		p := seen.Added[r.saved]
		b.learnKey(p.Key)
		p.Origin = originOf(p.Origin)
		reply, err := b.service(ctx, QARequest{Op: qaPasskeySave, Account: r.account, Origins: r.origins, Passkey: &p})
		if err != nil {
			b.news = append(b.news, "The app made a passkey, and it was not saved: "+sentence(err)+" The app has a passkey now that nobody can use.")
			continue
		}
		b.news = append(b.news, reply.Said)
	}
	for ; r.used < len(seen.Used); r.used++ {
		u := seen.Used[r.used]
		reply, err := b.service(ctx, QARequest{Op: qaPasskeyUsed, Passkey: &QAPasskey{Credential: u.ID, Counter: u.Count}})
		switch {
		case err != nil:
			b.news = append(b.news, "The page used a passkey, and poimo-agent did not note it: "+sentence(err))
		case r.used == 0:
			b.news = append(b.news, reply.Said)
		}
	}
	if !seen.Over {
		return true
	}
	if r.saved+r.used == 0 && !time.Now().Before(r.until) {
		b.news = append(b.news, "The passkey request you prepared ended after about 2 minutes, and the page used nothing. Call "+qaPasskeyTool+" again if you still need it.")
	}
	b.passkey = nil
	if !seen.Clean {
		b.closeForPasskey(ctx)
	}
	return true
}

// closeForPasskey closes the browser, or ends Playwright when it does not close: a passkey may still be in it.
func (b *qaBrowser) closeForPasskey(ctx context.Context) {
	b.passkey = nil
	a, err := b.ask(ctx, "tools/call", map[string]any{"name": "browser_close", "arguments": map[string]any{}})
	if err != nil || a.isError() {
		b.kill()
	}
	b.news = append(b.news, "The browser was closed, because it did not confirm that a passkey was taken out of it. You are signed out: open the app and sign in again. That is not an error of the app.")
}

// withPasskeys runs a call of the agent's with what there is to know about a passkey before and after it.
func (b *qaBrowser) withPasskeys(ctx context.Context, name string, args map[string]any) map[string]any {
	if name == "browser_close" {
		b.passkeyNews(ctx) // a passkey made and not read yet goes with the browser
	}
	answer := b.call(ctx, name, args)
	if failed, _ := answer["isError"].(bool); name == "browser_close" && !failed {
		b.passkey = nil // asking would open the browser again
	}
	if name != qaPasskeyTool {
		b.passkeyNews(ctx)
	}
	if len(b.news) > 0 {
		content, _ := answer["content"].([]any)
		answer["content"] = slices.Insert(content, min(1, len(content)), any(map[string]any{"type": "text", "text": strings.Join(b.news, "\n")}))
		b.news = nil
	}
	return answer
}

// learnKey keeps a passkey's key out of all the agent reads and Playwright logs.
func (b *qaBrowser) learnKey(key string) {
	if key == "" || slices.Contains(b.keys, key) {
		return
	}
	b.keys = append(b.keys, key)
	b.hider.Store(b.hider.Load().WithKeys(b.keys...))
}
