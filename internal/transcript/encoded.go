package transcript

import (
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
)

// encodedPattern matches value as it is and in the ways pages, tools and logs write it: JSON, JavaScript and YAML strings,
// HTML, addresses and forms, and base64, on its own or inside something longer (user:password). It goes character by
// character, so a mix of them, or one inside another (JSON in an address), matches too.
func encodedPattern(value string) string {
	var b strings.Builder
	runes := []rune(value)
	for i := 0; i < len(runes); i++ {
		p := encodedChar(runes[i])
		// A few names of HTML are for two characters. No pair starts with what another one ends with.
		if i+1 < len(runes) {
			if names := entities()[string(runes[i:i+2])]; len(names) > 0 {
				p = "(?:" + p + encodedChar(runes[i+1]) + "|" + ampersand + "(?:" + strings.Join(names, "|") + "))"
				i++
			}
		}
		b.WriteString(p)
	}
	return "(?:" + strings.Join(append([]string{b.String()}, base64Patterns(value)...), "|") + ")"
}

// escape is the \ of a JSON or JavaScript string's escape, also when an address has the string.
const escape = `(?:\\|%(?:25)*5[Cc])`

// What an HTML reference starts and ends with, also when HTML, a string or an address has the HTML. The end can be missing:
// a browser reads &#39 and &eacute too.
const (
	ampersand = `(?:&|` + escape + `+(?:u0026|x26)|%(?:25)*26)(?:(?:amp|AMP|` + number + `(?:0*38|[xX]0*26))` + semicolon + `)*`
	number    = `(?:#|%(?:25)*23)`
	semicolon = `(?:;|%(?:25)*3[Bb])`
)

// encodedChar has what the forms share only once: Go's regexp follows every alternative that can start at each character of
// a text, so it is much faster.
func encodedChar(c rune) string {
	symbol := c < 0x80 && !alphanumeric(c) && c != '\\'
	octets, units := []byte(string(c)), utf16.Encode([]rune{c})
	each := func(format, between string) string { // a character of several octets has the mark before each
		var all []string
		for _, octet := range octets {
			all = append(all, fmt.Sprintf(format, octet))
		}
		return strings.Join(all, between)
	}

	// After a \, or several when a string is inside another: \u0027, \x27, \u{27}, \U00000027 and \47; and by octet, as
	// Python, git and ls write what is not ASCII.
	utf16s := ""
	for i, u := range units {
		if i > 0 {
			utf16s += escape + `+`
		}
		utf16s += fmt.Sprintf(`u(?i:%04x)`, u)
	}
	escaped := []string{utf16s, fmt.Sprintf(`u(?:\{|%%(?:25)*7[Bb])0*(?i:%x)(?:\}|%%(?:25)*7[Dd])`, c), fmt.Sprintf(`U(?i:%08x)`, c), each(`x(?i:%02x)`, escape+`+`), each(`0?%03o`, escape+`+`)}
	if c < 0x100 {
		escaped = append(escaped, fmt.Sprintf(`x(?i:%02x)`, c), fmt.Sprintf(`0*%o`, c))
	}
	if short := map[rune]string{'\t': "t", '\b': "b", '\f': "f", '\v': "v", '\n': "n", '\r': "r"}[c]; short != "" {
		escaped = append(escaped, short)
	}

	// %27, and %2527 when it was encoded twice; %E9 and %u20AC, of JavaScript's old escape().
	percents := []string{each(`(?i:%02x)`, `%(?:25)*`)}
	switch {
	case c == ' ':
		percents = append(percents, `2[Bb]`)
	case c >= 0x80 && c < 0x100:
		percents = append(percents, fmt.Sprintf(`(?i:%02x)`, c))
	case c >= 0x100:
		old := ""
		for i, u := range units {
			if i > 0 {
				old += `%(?:25)*`
			}
			old += fmt.Sprintf(`u(?i:%04x)`, u)
		}
		percents = append(percents, old)
	}

	// &#39; and &#x27;, and the names HTML has for some.
	numbers := fmt.Sprintf(`0*%d|[xX]0*(?i:%x)`, c, c)
	if at := slices.Index(windows1252, c); at >= 0 {
		numbers += fmt.Sprintf(`|0*%d|[xX]0*(?i:%x)`, 0x80+at, 0x80+at) // a browser reads &#128; as €
	}
	references := append([]string{number + `(?:` + numbers + `)` + semicolon + `?`}, entities()[string(c)]...)

	// The longest first: Go takes the first that matches.
	forms := []string{ampersand + "(?:" + strings.Join(references, "|") + ")", `%(?:25)*(?:` + strings.Join(percents, "|") + ")"}
	switch {
	case c == ' ':
		forms = append(forms, `\+`, "\u00a0")
	case c == '\'':
		forms = append(forms, `''`) // YAML
	case c >= 0x80:
		forms = append(forms, misread(c))
	}
	if c == '\\' {
		return "(?:" + escape + `+(?:` + strings.Join(escaped, "|") + ")|" + strings.Join(forms, "|") + "|" + escape + "+)"
	}
	forms = append(forms, regexp.QuoteMeta(string(c)))
	if symbol {
		// It can have a \ of its own, and so can any of its forms.
		return "(?:" + escape + "+(?:" + strings.Join(append(escaped, forms...), "|") + ")|" + strings.Join(forms, "|") + ")"
	}
	return "(?:" + escape + "+(?:" + strings.Join(escaped, "|") + ")|" + strings.Join(forms, "|") + ")"
}

// entityList has every name of the HTML standard (html.spec.whatwg.org/entities.json, which it never changes), a line each,
// and its characters: with its ; or, for the old ones, also without it. Go's html does not export its own and lacks two.
//
//go:embed entities.txt
var entityList string

// entities are the patterns of those names, by the one or two characters they stand for.
var entities = sync.OnceValue(func() map[string][]string {
	names := map[string][]string{" ": {"nbsp" + semicolon + "?"}} // what a page shows for a space
	for line := range strings.Lines(entityList) {
		fields := strings.Fields(line)
		p, ends := strings.CutSuffix(fields[0], ";")
		if ends {
			p += semicolon
		}
		c := ""
		for _, code := range fields[1:] {
			n, _ := strconv.ParseInt(code, 16, 32)
			c += string(rune(n))
		}
		names[c] = append(names[c], p)
	}
	for _, all := range names {
		slices.SortStableFunc(all, func(a, b string) int { return len(b) - len(a) }) // the one with ; first
	}
	return names
})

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
// its groups. The characters it shares with what is around it match any. Its bytes are UTF-8 and, as btoa has them in a
// browser, Latin-1.
func base64Patterns(value string) []string {
	out := base64Of([]byte(value))
	var latin1 []byte
	for _, c := range value {
		if c > 0xff {
			return out
		}
		latin1 = append(latin1, byte(c))
	}
	if string(latin1) != value {
		out = append(out, base64Of(latin1)...)
	}
	return out
}

func base64Of(value []byte) []string {
	plus, slash := `(?:-|`+encodedChar('+')+`)`, `(?:_|`+encodedChar('/')+`)`
	char, equals := `(?:[A-Za-z0-9]|`+plus+`|`+slash+`)`, encodedChar('=')
	var out []string
	for before := range 3 {
		encoded := base64.RawStdEncoding.EncodeToString(append(make([]byte, before), value...))
		start := (before*8 + 5) / 6
		end, padding := len(encoded), (3-(before+len(value))%3)%3
		if padding > 0 {
			end-- // it has bits of what follows
		}
		if end-start < 2 && before > 0 {
			continue // one byte in the middle of others leaves no character of its own
		}
		p := ""
		if before > 0 {
			p = char
		}
		for _, c := range encoded[start:end] {
			switch c {
			case '+':
				p += plus
			case '/':
				p += slash
			default:
				p += string(c)
			}
		}
		switch {
		case padding > 0 && end-start < 2:
			// One character is nothing: it needs its padding, or its exact last one.
			p += `(?:` + char + equals + `{2}|` + encoded[end:] + `)`
		case padding > 0:
			p += char + equals + `{0,2}`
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
	keys *strings.Replacer // nil: no keys
}

// WithKeys also replaces private keys, in the forms Redactor.AddKey knows.
func (h *Hider) WithKeys(keys ...string) *Hider {
	var pairs []string
	for _, key := range keys {
		for _, form := range keyForms(key) {
			pairs = append(pairs, form, Redacted)
		}
	}
	with := *h
	with.keys = strings.NewReplacer(pairs...)
	return &with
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
	if h.keys != nil {
		s = h.keys.Replace(s)
	}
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
