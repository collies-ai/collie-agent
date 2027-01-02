package transcript

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// Redacted replaces every secret in a shipped event.
const Redacted = "[REDACTED]"

// MaxToolOutput is the most of a tool result's output that is shipped; ToolResult events carry the original size in
// bytes and truncated when it was cut.
const MaxToolOutput = 4 * 1024

// MaxEventBytes is the largest event shipped as is: a bigger one (a huge message or tool input) has its long strings
// cut to maxStringInBigEvent and is marked truncated.
const (
	MaxEventBytes       = 64 * 1024
	maxStringInBigEvent = 8 * 1024
)

// secretPattern is a secret of a known shape. Each match is replaced whole, except a keep group at its start (a
// header name, a variable name). A match whose name group is an ordinaryKey is not a secret. hints are lower-case strings one of which is in every match, checked first so a long
// text without any skips the regexp.
//
// A change to a pattern, to urlCredentials or to a key-name rule below adds at least one case that must be hidden and one that must be kept
// to TestRedactorOpsSecrets.
type secretPattern struct {
	re    *regexp.Regexp
	hints []string
}

// secretPatterns are secrets of a known shape, whoever's they are.
var secretPatterns = []secretPattern{
	// collie's own session (cms_), machine (cm_) and transcript URL (cmt_) tokens, whatever session they belong to:
	// after a resume only the current session token is known, so an earlier one is only found by its shape. Matched anywhere, even glued to
	// other characters (TOKEN=x$TOKEN, a JSON key, a URL): redacting a little too much is fine, missing one is not.
	{regexp.MustCompile(`cm[st]?_[A-Za-z0-9_-]{43}`), []string{"cm_", "cms_", "cmt_"}},
	// GitHub tokens.
	{regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36,}`), []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"}},
	{regexp.MustCompile(`github_pat_[A-Za-z0-9_]{22,}`), []string{"github_pat_"}},
	// AWS access key ids, and secret keys given by name.
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), []string{"akia", "asia"}},
	{regexp.MustCompile(`(?i)(?P<keep>aws_secret_access_key["']?\s*[:=]\s*["']?)[A-Za-z0-9/+=]{40}`), []string{"aws_secret_access_key"}},
	// Anthropic, OpenAI and Slack keys.
	{regexp.MustCompile(`\bsk-(?:ant-)?[A-Za-z0-9_-]{20,}`), []string{"sk-"}},
	{regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`), []string{"xox"}},
	// Stripe secret and restricted keys, live or test, and webhook signing secrets.
	{regexp.MustCompile(`\b[sr]k_(?:live|test)_[A-Za-z0-9]{10,}`), []string{"sk_live_", "sk_test_", "rk_live_", "rk_test_"}},
	{regexp.MustCompile(`\bwhsec_[A-Za-z0-9+/=]{10,}`), []string{"whsec_"}},
	// Authorization headers.
	{regexp.MustCompile(`(?i)(?P<keep>\b(?:bearer|basic|token)\s+)[A-Za-z0-9._~+/=-]{8,}`), []string{"bearer", "basic", "token"}},
	// Private key blocks, and the start of one cut before its end.
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?s:.*?)(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`), []string{"private key-----"}},
	// collie's one-time upload URLs (create_upload_url): <origin>/uploads/<token>, the token 43 url-safe characters
	// (urlsafe_base64(32)) and the credential itself. The token is also learned (uploadToken), so a copy of it without
	// the route is redacted too.
	{uploadToken, []string{"/uploads/"}},
	// Credentials in a URL's query: tokens, signatures of signed (upload) URLs, keys.
	{regexp.MustCompile(`(?i)(?P<keep>[?&](?:[a-z0-9_.-]*token|sig|signature|x-amz-signature|x-amz-credential|key|api_key|secret)=)(?P<value>[^&\s"'#\\]+)`), []string{"token=", "sig", "key=", "secret="}},
}

// span is where a secret starts and ends in a text.
type span struct{ start, end int }

var urlScheme = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://`)

// urlUser is the user of a URL with a password, and the : after it. It can be empty (redis://:password@host).
var urlUser = regexp.MustCompile(`^(?:[^\s/?#@:"'<>\\]|'[^\s/?#@:"'<>\\,;)\]}])*:`)

// port is what follows the : of a host and port instead of a password.
const port = `[0-9]{1,5}(?:[/?#]|'(?:[\s"<>\\,;:)\]}]|$))`

var urlPort = regexp.MustCompile(`^` + port)

// ipv6Host is a host that is an IPv6 address (http://[::1]:3000/), which has colons of its own.
var ipv6Host = regexp.MustCompile(`(?i)^\[[0-9a-f:.]+(?:%[^\s/?#@\]]*)?\](?:[\s/?#"'<>\\,;)]|$|:` + port + `)`)

// closingQuote is a ' that ends a quoted text.
var closingQuote = regexp.MustCompile(`'(?:[,;:)\]}]|$)`)

// urlCredentials finds the user:password of every URL in s that has one (postgres://user:password@host,
// https://user:token@github.com). The scheme and the @host are not part of it.
//
// A password ends at the last @ before a space, a ", a <, a > or a \. One written as it is can have an @, a / or a ' of its
// own, so when the path has an @ too, the host is hidden with the password rather than a part of the password shown. A '
// ends the URL only when it closes a quote that was opened before the URL.
//
// A password that starts as a port does, with up to 5 digits and then a /, ? or #, cannot be told from a host and port
// (http://localhost:3000/@scope/pkg). The URL without a password wins: such a password is not redacted.
func urlCredentials(s string) []span {
	var found []span
	quoted, seen := false, 0 // whether the word the URL is in has a ' before it, and up to where that was looked at
	wordEnd, lastAt := 0, 0  // where that word ends, and its last @
	for at := 0; ; {
		m := urlScheme.FindStringIndex(s[at:])
		if m == nil {
			return found
		}
		for _, c := range s[seen : at+m[0]] {
			switch c {
			case ' ', '\t', '\r', '\n', '"':
				quoted = false
			case '\'':
				quoted = true
			}
		}
		seen = at + m[0]
		at += m[1]
		user := urlUser.FindString(s[at:])
		if user == "" || ipv6Host.MatchString(s[at:]) || urlPort.MatchString(s[at+len(user):]) {
			continue
		}
		if wordEnd < at {
			wordEnd = len(s)
			if i := strings.IndexAny(s[at:], " \t\r\n\f\"<>\\"); i >= 0 {
				wordEnd = at + i
			}
			lastAt = at + strings.LastIndexByte(s[at:wordEnd], '@')
		}
		if lastAt < at+len(user) {
			at = wordEnd // no other URL of this word has an @ either
			continue
		}
		password := s[at+len(user) : wordEnd]
		if quoted {
			if i := closingQuote.FindStringIndex(password); i != nil {
				password = password[:i[0]]
			}
		}
		if i := strings.LastIndexByte(password, '@'); i > 0 {
			end := at + len(user) + i
			found = append(found, span{at, end})
			at = end
		}
	}
}

// uploadToken is the token of a collie upload URL, in its value group.
var uploadToken = regexp.MustCompile(`(?P<keep>/uploads/)(?P<value>[A-Za-z0-9_-]{40,})`)

// secretKey is the name of a field whose value is a credential, whatever its shape: collie's lease_token (32 hex
// characters, the shape of any md5, so it is only known by its key), session_token, machine_token, the upload_url of a
// signed upload, and the usual token, secret, password, api key and authorization fields. Counters such as
// input_tokens do not match (plural).
const secretKey = `[a-z0-9_-]*(?:[_-]token|[_-]secret|[_-]password|[_-]?api[_-]?key)|token|secret|password|passwd|apikey|authorization|upload_url|private_key`

var secretKeyRe = regexp.MustCompile(`(?i)^(?:` + secretKey + `)$`)

// keyedKey is a secretKey, or a name ending in _key or _key_base (STRIPE_SECRET_KEY, SECRET_KEY_BASE, signing_key),
// written in text, unless it is an ordinaryKey. Only text is matched this way: a structured field named cache_key is not
// taken for a credential.
const keyedKey = secretKey + `|[a-z0-9_-]*[_-]key(?:[_-]base)?`

// ordinaryKey is a whole keyedKey known to name something else than a credential (a column, a cache entry): its value is
// neither redacted nor learned, unless another pattern finds a credential in it. Any other name ending in _key is taken
// for a credential's, such as cosmos_primary_key.
var ordinaryKey = regexp.MustCompile(`(?i)^(?:foreign|primary|sort|cache)[_-]key$`)

// keyedPatterns find the value of a keyedKey written in text: JSON embedded in a string (escaped or not, the way a
// tool output or a tool input given as text carries it), and key=value or key: value for the compound names (a bare
// "token = x" in code is too common to redact). The value group is redacted and remembered, so the same credential
// is redacted wherever it shows up later.
var keyedPatterns = []secretPattern{
	{regexp.MustCompile(`(?i)(?P<keep>\\*"(?P<name>` + keyedKey + `)\\*"\s*:\s*\\*")(?P<value>(?:[^"\\]|\\[^"\\])+)`),
		[]string{"token", "secret", "password", "passwd", "key", "authorization", "upload_url"}},
	{regexp.MustCompile(`(?i)(?P<keep>'(?P<name>` + keyedKey + `)'\s*:\s*')(?P<value>(?:[^'\\]|\\[^'\\])+)`),
		[]string{"token", "secret", "password", "passwd", "key", "authorization", "upload_url"}},
	{regexp.MustCompile(`(?i)(?P<keep>\b(?P<name>[a-z0-9_-]*(?:_token|_secret|_password|_key|_key_base|upload_url))["']?\s*[:=]\s*["']?)(?P<value>[^\s"'\\,;&=][^\s"'\\,;&]*)`),
		[]string{"_token", "_secret", "_password", "_key", "upload_url"}},
}

// find has the matches of p in s that are secrets, as FindAllStringSubmatchIndex gives them. Both what is redacted and
// what is learned come from here, so they cannot disagree. lower is s in lower case.
func (p secretPattern) find(s, lower string) [][]int {
	if !slices.ContainsFunc(p.hints, func(h string) bool { return strings.Contains(lower, h) }) {
		return nil
	}
	name := p.re.SubexpIndex("name")
	if name < 0 {
		return p.re.FindAllStringSubmatchIndex(s, -1)
	}
	var found [][]int
	for at := 0; ; {
		m := p.re.FindStringSubmatchIndex(s[at:])
		if m == nil {
			return found
		}
		for i := range m {
			if m[i] >= 0 {
				m[i] += at
			}
		}
		value := m[2*p.re.SubexpIndex("keep")+1]
		if ordinaryKey.MatchString(s[m[2*name]:m[2*name+1]]) {
			at = value // its value can have a credential with a name of its own
			continue
		}
		found = append(found, m)
		// The value can end with the next name: signing_key: in api_token=signing_key: value.
		at = m[1]
		for at > value && (s[at-1] == ':' || s[at-1] == '=') {
			at--
		}
		for at > value && (alphanumeric(rune(s[at-1])) || s[at-1] == '_' || s[at-1] == '-') {
			at--
		}
	}
}

// spans are the secrets p finds in s, without what it keeps.
func (p secretPattern) spans(s, lower string) []span {
	keep := p.re.SubexpIndex("keep")
	var found []span
	for _, m := range p.find(s, lower) {
		start := m[0]
		if keep >= 0 {
			start = m[2*keep+1]
		}
		found = append(found, span{start, m[1]})
	}
	return found
}

// Redactor removes secrets from events: the exact secrets it is given (the session token, every token a resume
// reissued, the machine token) and secretPatterns.
type Redactor struct {
	mu      sync.Mutex
	secrets []string
	exact   []string       // the ones AddExact was given
	all     *regexp.Regexp // secrets, and exact in every form; nil without any exact, or until String needs it
}

// NewRedactor redacts the given secrets (empty ones are ignored) and the known patterns.
func NewRedactor(secrets ...string) *Redactor {
	r := &Redactor{}
	for _, s := range secrets {
		r.Add(s)
	}
	return r
}

// Add redacts one more secret from now on. Strings shorter than 8 characters are too common to be redacted.
func (r *Redactor) Add(secret string) {
	if len(secret) >= 8 {
		r.add(secret)
	}
}

// AddExact redacts a known credential however short it is (a test account's user or password), also in the forms
// encodedPattern knows: as JSON, JavaScript, HTML, an address, a form or base64 write it.
func (r *Redactor) AddExact(secret string) {
	if secret == "" {
		return
	}
	r.add(secret)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.exact, secret) {
		r.exact = append(r.exact, secret)
		r.all = nil
	}
}

func (r *Redactor) add(secret string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.secrets, secret) {
		r.secrets = append(r.secrets, secret)
		r.all = nil
		// The longest first, so a secret that contains another one is replaced whole.
		slices.SortFunc(r.secrets, func(a, b string) int { return len(b) - len(a) })
	}
}

// learnedPatterns have a value group that learn remembers: the keyed ones and collie's upload token.
var learnedPatterns = append([]secretPattern{{uploadToken, []string{"/uploads/"}}}, keyedPatterns...)

// learnable says whether a value found under a secretKey is redacted everywhere from then on: long enough and of
// one word, so a placeholder ("null", "undefined", a sentence) never is.
func learnable(v string) bool {
	return len(v) >= 16 && len(v) <= 4096 && !strings.ContainsAny(v, " \t\r\n") && !strings.Contains(v, Redacted)
}

// learn remembers every credential found under a secretKey in v (a decoded JSON value): a structured field or one
// written in a string. Prepare learns a whole event before redacting it, so a lease token a tool result returns is
// also redacted in the text of the same event and of every later one.
func (r *Redactor) learn(v any) {
	switch t := v.(type) {
	case string:
		lower := strings.ToLower(t)
		for _, p := range learnedPatterns {
			i := 2 * p.re.SubexpIndex("value")
			for _, m := range p.find(t, lower) {
				if value := t[m[i]:m[i+1]]; learnable(value) {
					r.Add(value)
				}
			}
		}
	case []any:
		for _, x := range t {
			r.learn(x)
		}
	case map[string]any:
		for k, x := range t {
			if s, ok := x.(string); ok && secretKeyRe.MatchString(k) && learnable(s) {
				r.Add(s)
			}
			r.learn(x)
		}
	}
}

// known redacts the exact secrets, in one pass, so a short one is not looked for in what replaced another.
func (r *Redactor) known(s string) string {
	r.mu.Lock()
	secrets, all := r.secrets, r.all
	if all == nil && len(r.exact) > 0 {
		patterns := make([]string, 0, len(secrets))
		for _, secret := range secrets { // the longest first
			if slices.Contains(r.exact, secret) {
				patterns = append(patterns, encodedPattern(secret))
			} else {
				patterns = append(patterns, regexp.QuoteMeta(secret))
			}
		}
		all, _ = regexp.Compile(strings.Join(patterns, "|"))
		r.all = all
	}
	r.mu.Unlock()
	if all != nil {
		return all.ReplaceAllLiteralString(s, Redacted)
	}
	pairs := make([]string, 0, 2*len(secrets))
	for _, secret := range secrets {
		pairs = append(pairs, secret, Redacted)
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

// String redacts one string. Every pattern looks at the same text, and secrets that overlap are replaced as one: what one
// pattern redacts can have the start of what another one needs to see (?token= in what is taken for a password).
func (r *Redactor) String(s string) string {
	s = r.known(s)
	lower := strings.ToLower(s)
	found := urlCredentials(s)
	for _, p := range slices.Concat(secretPatterns, keyedPatterns) {
		found = append(found, p.spans(s, lower)...)
	}
	if len(found) == 0 {
		return s
	}
	slices.SortFunc(found, func(a, b span) int { return a.start - b.start })
	var b strings.Builder
	last := 0
	for i, f := range found {
		if i == 0 || f.start >= last {
			b.WriteString(s[last:f.start])
			b.WriteString(Redacted)
		}
		last = max(last, f.end)
	}
	b.WriteString(s[last:])
	return b.String()
}

// value redacts every string in v (a decoded JSON value), map keys included.
func (r *Redactor) value(v any) any {
	switch t := v.(type) {
	case string:
		return r.String(t)
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = r.value(x)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			if _, ok := x.(string); ok && secretKeyRe.MatchString(k) {
				out[r.String(k)] = Redacted
				continue
			}
			out[r.String(k)] = r.value(x)
		}
		return out
	}
	return v
}

// Learn remembers the credentials found under a secretKey in e without redacting it: after a restart, the events of
// the lines read again were shipped already, but what follows must still redact what they carried.
func (r *Redactor) Learn(e Event) {
	for _, v := range e {
		r.learn(normalize(v))
	}
}

// Prepare makes an event safe and small enough to ship: secrets are redacted everywhere in it, a tool result's
// output is cut to MaxToolOutput (with truncated and its original size in bytes), and an event still bigger than
// MaxEventBytes has its long strings cut.
func (r *Redactor) Prepare(e Event) Event {
	norm := make(map[string]any, len(e))
	for k, v := range e {
		norm[k] = normalize(v)
		r.learn(norm[k])
	}
	out := Event{}
	for k, v := range norm {
		if envelopeKeys[k] {
			out[k] = v
			continue
		}
		out[k] = r.value(v)
	}
	if out.Type() == ToolResult {
		output, _ := e["output"].(string)
		redacted, _ := out["output"].(string)
		out["bytes"] = len(output)
		cut := truncate(redacted, MaxToolOutput)
		out["output"] = cut
		out["truncated"] = len(output) > MaxToolOutput || len(cut) < len(redacted)
	}
	return bound(out)
}

// envelopeKeys are written by poimo-agent and by the agent's API, never by the model, a tool or a page. They are not
// redacted: a short secret (AddExact) would match a part of an event's type or of its time.
var envelopeKeys = map[string]bool{"v": true, "ts": true, "type": true, "state": true, "call_id": true, "message_id": true}

// eventKeys are kept whole by bound: what the event is and what it belongs to.
var eventKeys = map[string]bool{"v": true, "ts": true, "type": true, "call_id": true, "name": true, "message_id": true,
	"state": true, "is_error": true, "bytes": true, "truncated": true}

// bound makes sure an event encodes to at most MaxEventBytes, whatever its shape, keeping what it is (eventKeys): its
// long strings are cut first; a field still big after that (a structured input with many smaller strings) becomes a
// cut copy of its JSON; and if the event is still too big, only eventKeys are left. A bounded event is marked
// truncated.
func bound(e Event) Event {
	size := func() int {
		b, err := json.Marshal(e)
		if err != nil {
			return MaxEventBytes + 1
		}
		return len(b)
	}
	if size() <= MaxEventBytes {
		return e
	}
	e["truncated"] = true
	for k, v := range e {
		if !eventKeys[k] {
			e[k] = shorten(v, maxStringInBigEvent)
		}
	}
	if size() <= MaxEventBytes {
		return e
	}
	for k, v := range e {
		if eventKeys[k] {
			continue
		}
		if b, err := json.Marshal(v); err != nil || len(b) > maxStringInBigEvent {
			e[k] = truncate(string(b), maxStringInBigEvent)
		}
	}
	if size() <= MaxEventBytes {
		return e
	}
	for k := range e {
		if !eventKeys[k] {
			delete(e, k)
		} else if s, ok := e[k].(string); ok {
			e[k] = truncate(s, 256)
		}
	}
	return e
}

// normalize turns a value an adapter built (any Go value) into its decoded JSON form, so every string in it is
// reachable.
func normalize(v any) any {
	switch v.(type) {
	case string, bool, nil, float64, int, int64, map[string]any, []any:
		return v
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// shorten cuts every string in v to max bytes.
func shorten(v any, max int) any {
	switch t := v.(type) {
	case string:
		return truncate(t, max)
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = shorten(x, max)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[truncate(k, max)] = shorten(x, max)
		}
		return out
	}
	return v
}

// truncate cuts s to at most max bytes, on a character boundary.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}
