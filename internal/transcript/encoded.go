package transcript

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
)

// encodedPattern matches value as it is and in the ways pages, tools and logs write it: JSON, JavaScript and YAML strings,
// HTML, addresses and forms, and base64, on its own or inside something longer (user:password). It goes character by
// character, so a mix of them, or one inside another (JSON in an address), matches too.
func encodedPattern(value string) string {
	var b strings.Builder
	for _, c := range value {
		b.WriteString(encodedChar(c))
	}
	return "(?:" + strings.Join(append([]string{b.String()}, base64Patterns(value)...), "|") + ")"
}

// escape is the \ of a JSON or JavaScript string's escape, also when an address has the string.
const escape = `(?:\\|%(?:25)*5[Cc])`

func encodedChar(c rune) string {
	forms := []string{regexp.QuoteMeta(string(c))}
	switch {
	case c == '\\':
		forms[0] = escape + `+`
	case c < 0x80 && !alphanumeric(c):
		forms[0] = escape + `*` + forms[0] // more than one when a string is inside another
	}
	// \u0027, \x27 and \u{27}.
	units := ""
	for _, u := range utf16.Encode([]rune{c}) {
		units += escape + fmt.Sprintf(`+u(?i:%04x)`, u)
	}
	forms = append(forms, units, escape+fmt.Sprintf(`+u\{0*(?i:%x)\}`, c))
	if c < 0x100 {
		forms = append(forms, escape+fmt.Sprintf(`+x(?i:%02x)`, c))
	}
	// %27, and %2527 when it was encoded twice.
	percent := ""
	for _, octet := range []byte(string(c)) {
		percent += fmt.Sprintf(`%%(?:25)*(?i:%02x)`, octet)
	}
	if c < 0x80 && !alphanumeric(c) && c != '\\' {
		percent = escape + "*" + percent
	}
	forms = append(forms, percent)
	if c >= 0x80 {
		// %E9 and %u20AC, of JavaScript's old escape().
		old := ""
		for _, u := range utf16.Encode([]rune{c}) {
			old += fmt.Sprintf(`%%(?:25)*u(?i:%04x)`, u)
		}
		if c < 0x100 {
			old = fmt.Sprintf(`%%(?:25)*(?i:%02x)`, c)
		}
		forms = append(forms, old, misread(c))
	}
	// &#39; and &#x27;, and the names HTML has for some.
	amp := `(?:&|` + escape + `+u0026)(?:amp;)*`
	if c < 0x80 && !alphanumeric(c) && c != '\\' {
		amp = escape + `*` + amp
	}
	forms = append(forms, fmt.Sprintf(`%s#0*%d;`, amp, c), fmt.Sprintf(`%s#[xX]0*(?i:%x);`, amp, c))
	if name := map[rune]string{'"': "quot", '\'': "apos", '<': "lt", '>': "gt", '&': "amp", ' ': "nbsp"}[c]; name != "" {
		forms = append(forms, amp+name+";")
	}
	switch c {
	case '\'':
		forms = append(forms, `''`) // YAML
	case ' ':
		forms = append(forms, `\+`, `%(?:25)*2[Bb]`, "\u00a0")
	case '\t':
		forms = append(forms, escape+`+t`)
	}
	// The longest first: Go takes the first that matches.
	slices.Reverse(forms)
	return "(?:" + strings.Join(forms, "|") + ")"
}

// windows1252 is what a browser reads the bytes 0x80 to 0x9f as when it does not know that a page is UTF-8.
var windows1252 = []rune("€\u0081‚ƒ„…†‡ˆ‰Š‹Œ\u008dŽ\u008f\u0090‘’“”•–—˜™š›œ\u009džŸ")

// misread is a character of more than one byte in UTF-8 as text read in another charset has it: é for é.
func misread(c rune) string {
	p := ""
	for _, octet := range []byte(string(c)) {
		if octet < 0xa0 {
			p += fmt.Sprintf(`[\x{%x}\x{%x}]`, octet, windows1252[octet-0x80])
		} else {
			p += fmt.Sprintf(`\x{%x}`, octet)
		}
	}
	return p
}

func alphanumeric(c rune) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// base64Patterns are the value in base64, standard or URL-safe, starting at each of the three places a byte can have in
// its groups. The characters it shares with what is around it match any.
func base64Patterns(value string) []string {
	const char = `(?:[A-Za-z0-9+/_-]|%2[BbFf])`
	// Fewer characters than these, in the middle of other base64, would be found by chance.
	const least = 4
	var out []string
	for before := range 3 {
		encoded := base64.RawStdEncoding.EncodeToString(append(make([]byte, before), value...))
		start, shared := (before*8+5)/6, before > 0
		end, padding := len(encoded), (3-(before+len(value))%3)%3
		if padding > 0 {
			end-- // it has bits of what follows
		}
		if end-start < least && before > 0 {
			continue
		}
		p := ""
		if shared {
			p = char
		}
		for _, c := range encoded[start:end] {
			switch c {
			case '+':
				p += `(?:[+-]|%2[Bb])`
			case '/':
				p += `(?:\\*/|_|%2[Ff])`
			default:
				p += string(c)
			}
		}
		switch {
		case padding > 0 && end-start < least:
			p = `\b` + p + char + fmt.Sprintf(`(?:=|%%3[Dd]){%d}`, padding)
		case padding > 0:
			p += char + `(?:=|%3[Dd]){0,2}`
		case end-start < least:
			p = `\b` + p + `\b`
		}
		out = append(out, p)
	}
	return out
}

var errTooLong = errors.New("the test account is too long to be kept out of what the browser answers")

// Hidden is a value and what is written in its place.
type Hidden struct{ Value, As string }

// Hider replaces known values wherever a text has them, in every form encodedPattern knows.
type Hider struct {
	any  *regexp.Regexp // nil: no values
	each []*regexp.Regexp
	as   []string
}

// NewHider hides the given values (empty ones are ignored).
func NewHider(values ...Hidden) (*Hider, error) {
	values = slices.DeleteFunc(slices.Clone(values), func(v Hidden) bool { return v.Value == "" })
	// The longest first, so a value that contains another one is replaced whole.
	slices.SortStableFunc(values, func(a, b Hidden) int { return len(b.Value) - len(a.Value) })
	h := &Hider{}
	var all []string
	for _, v := range values {
		p := encodedPattern(v.Value)
		one, err := regexp.Compile(`^(?:` + p + `)$`)
		if err != nil {
			return nil, errTooLong // the error would quote the value
		}
		h.each, h.as, all = append(h.each, one), append(h.as, v.As), append(all, p)
	}
	if len(all) == 0 {
		return h, nil
	}
	var err error
	if h.any, err = regexp.Compile(strings.Join(all, "|")); err != nil {
		return nil, errTooLong
	}
	return h, nil
}

// String is s with every value replaced.
func (h *Hider) String(s string) string {
	if h.any == nil {
		return s
	}
	return h.any.ReplaceAllStringFunc(s, func(found string) string {
		for i, one := range h.each {
			if one.MatchString(found) {
				return h.as[i]
			}
		}
		return Redacted
	})
}

// Found says whether s has any of the values.
func (h *Hider) Found(s string) bool { return h.any != nil && h.any.MatchString(s) }
