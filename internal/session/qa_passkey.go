package session

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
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
  const box = {page, cdp: null, id: '', added: [], used: [], finding: [], over: false, clean: false};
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
    box.over = true;
  })();
  // Which frame asked: the browser does not say. One that the rpId is valid for and, of several, the one with the focus.
  const asked = async (rpId) => {
    const all = [];
    for (const frame of page.frames()) {
      let f = frame, o = '';
      while (f && !(o = {origin}(f.url()))) f = f.parentFrame();
      const host = o && new URL(o).hostname;
      if (host && (host === rpId || host.endsWith('.' + rpId))) all.push({frame, o});
    }
    const main = {origin}(page.url());
    if (new Set(all.map((a) => a.o)).size < 2) return all.length ? all[0].o : main;
    for (const a of all) {
      const has = a.frame.evaluate(() => document.hasFocus() && !/^i?frame$/i.test((document.activeElement || {}).tagName || ''));
      if (await soon(has, 1000).catch(() => false)) return a.o;
    }
    return all[0].o;
  };
  try {
    if (old && old.page === page && old.cdp) {
      // The same session: without one for a moment, a request the page has pending would fail.
      old.stop();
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
      box.finding.push(asked(e.credential.rpId).then((o) => { one.origin = o; }, () => { one.origin = {approved}; }));
      box.end();
    };
    const used = (e) => {
      if (e.authenticatorId !== box.id) return;
      box.used.push({id: e.credential.credentialId, count: e.credential.signCount});
      box.end();
    };
    const closed = () => { box.end(); };
    box.cdp.on('WebAuthn.credentialAdded', added);
    box.cdp.on('WebAuthn.credentialAsserted', used);
    page.on('close', closed);
    box.stop = () => { page.off('close', closed); if (box.cdp) { box.cdp.off('WebAuthn.credentialAdded', added); box.cdp.off('WebAuthn.credentialAsserted', used); } };
    box.timer = setTimeout(() => box.end(), {limit});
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
		if !b.passkeyNews(ctx) {
			return toolText("Nothing was noted: "+pageSilent, true)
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

	var page struct {
		Origins []string
		Clean   bool
	}
	if !b.passkeyCode(ctx, endPasskeys, nil, &page) {
		return toolText(nothing+pageSilent, true)
	}
	// What came of the one before, now that it is over.
	b.passkeyNews(ctx)
	if !page.Clean {
		b.closeForPasskey(ctx)
		return toolText(nothing+"try again.", true)
	}
	shown := page.Origins[0]
	for i, o := range page.Origins {
		page.Origins[i] = originOf(o)
	}
	r := QARequest{Op: qaPasskeyReady, Account: who, Origins: page.Origins}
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
	b.passkey = &passkeyRequest{action: action, account: who, origins: page.Origins, until: time.Now().Add(limit)}
	var started struct{ Why string }
	ok := b.passkeyCode(ctx, startPasskeys, map[string]string{"approved": js(shown), "key": key,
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
		return toolText(fmt.Sprintf("Ready: a saved passkey, %s, made at %s.%s%s", whose, reply.Passkey.Origin, press, ends), false)
	case "create":
		return toolText(fmt.Sprintf("Ready: the next passkey the app asks to make is made and kept as %s.%s%s", whose, press, ends), false)
	}
	return toolText("Ready: passkey requests of this tab now fail as if the person closed the prompt, or had no passkey for the app."+press+" It lasts until you call use_passkey again, or about 2 minutes.", false)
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
		if p.Origin = originOf(p.Origin); p.Origin == "" {
			p.Origin = r.origins[0]
		}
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
	b.news = append(b.news, "The browser was closed, because it did not confirm that a passkey was taken out of it. Open the app again; you are signed out.")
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
