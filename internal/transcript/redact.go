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

// secretPattern is a secret of a known shape. Each match is replaced whole, except a keep group (a header name, a
// variable name): only what follows it is. hints are lower-case strings one of which is in every match, checked first
// so a long text without any skips the regexp.
type secretPattern struct {
	re    *regexp.Regexp
	hints []string
}

// secretPatterns are secrets of a known shape, whoever's they are.
var secretPatterns = []secretPattern{
	// collie's own session (cms_) and machine (cm_) tokens, whatever session they belong to (a resumed session's earlier
	// token is no longer known).
	{regexp.MustCompile(`\bcms?_[A-Za-z0-9_-]{43}`), []string{"cm_", "cms_"}},
	// GitHub tokens.
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,}`), []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"}},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{22,}`), []string{"github_pat_"}},
	// AWS access key ids, and secret keys given by name.
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), []string{"akia", "asia"}},
	{regexp.MustCompile(`(?i)(?P<keep>aws_secret_access_key["']?\s*[:=]\s*["']?)[A-Za-z0-9/+=]{40}`), []string{"aws_secret_access_key"}},
	// Anthropic, OpenAI and Slack keys.
	{regexp.MustCompile(`\bsk-(?:ant-)?[A-Za-z0-9_-]{20,}`), []string{"sk-"}},
	{regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`), []string{"xox"}},
	// Authorization headers.
	{regexp.MustCompile(`(?i)(?P<keep>\b(?:bearer|basic|token)\s+)[A-Za-z0-9._~+/=-]{8,}`), []string{"bearer", "basic", "token"}},
	// Private key blocks, and the start of one cut before its end.
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?s:.*?)(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`), []string{"private key-----"}},
}

// Redactor removes secrets from events: the exact secrets it is given (the session token, every token a resume
// reissued, the machine token) and secretPatterns.
type Redactor struct {
	mu      sync.Mutex
	secrets []string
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
	if len(secret) < 8 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.secrets, secret) {
		r.secrets = append(r.secrets, secret)
		// The longest first, so a secret that contains another one is replaced whole.
		slices.SortFunc(r.secrets, func(a, b string) int { return len(b) - len(a) })
	}
}

// String redacts one string.
func (r *Redactor) String(s string) string {
	r.mu.Lock()
	secrets := r.secrets
	r.mu.Unlock()
	for _, secret := range secrets {
		s = strings.ReplaceAll(s, secret, Redacted)
	}
	lower := strings.ToLower(s)
	for _, p := range secretPatterns {
		if !slices.ContainsFunc(p.hints, func(h string) bool { return strings.Contains(lower, h) }) {
			continue
		}
		if keep := p.re.SubexpIndex("keep"); keep >= 0 {
			s = p.re.ReplaceAllString(s, "${keep}"+Redacted)
		} else {
			s = p.re.ReplaceAllString(s, Redacted)
		}
		lower = strings.ToLower(s)
	}
	return s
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
			out[r.String(k)] = r.value(x)
		}
		return out
	}
	return v
}

// Prepare makes an event safe and small enough to ship: secrets are redacted everywhere in it, a tool result's
// output is cut to MaxToolOutput (with truncated and its original size in bytes), and an event still bigger than
// MaxEventBytes has its long strings cut.
func (r *Redactor) Prepare(e Event) Event {
	out := Event{}
	for k, v := range e {
		out[k] = r.value(normalize(v))
	}
	if out.Type() == ToolResult {
		output, _ := e["output"].(string)
		redacted, _ := out["output"].(string)
		out["bytes"] = len(output)
		cut := truncate(redacted, MaxToolOutput)
		out["output"] = cut
		out["truncated"] = len(output) > MaxToolOutput || len(cut) < len(redacted)
	}
	if b, err := json.Marshal(out); err == nil && len(b) > MaxEventBytes {
		for k, v := range out {
			if k == "v" || k == "ts" || k == "type" {
				continue
			}
			out[k] = shorten(v, maxStringInBigEvent)
		}
		out["truncated"] = true
	}
	return out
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
