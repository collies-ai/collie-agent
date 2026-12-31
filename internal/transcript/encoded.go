package transcript

import (
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"regexp"
	"slices"
	"strings"
	"sync"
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
	if names := entities()[c]; len(names) > 0 {
		forms = append(forms, amp+"(?:"+strings.Join(names, "|")+");")
	}
	switch c {
	case '\'':
		forms = append(forms, `''`) // YAML
	case ' ':
		forms = append(forms, `\+`, `%(?:25)*2[Bb]`, "\u00a0")
	}
	if short := map[rune]string{'\t': "t", '\b': "b", '\f': "f", '\v': "v", '\n': "n", '\r': "r"}[c]; short != "" {
		forms = append(forms, escape+`+`+short)
	}
	// The longest first: Go takes the first that matches.
	slices.Reverse(forms)
	return "(?:" + strings.Join(forms, "|") + ")"
}

// entityNames are the names HTML 4 has for characters, and the ones HTML 5 adds for those of a keyboard.
const entityNames = `quot amp apos lt gt nbsp iexcl cent pound curren yen brvbar sect uml copy ordf laquo not shy reg macr deg plusmn sup2
sup3 acute micro para middot cedil sup1 ordm raquo frac14 frac12 frac34 iquest Agrave Aacute Acirc Atilde Auml Aring AElig Ccedil Egrave
Eacute Ecirc Euml Igrave Iacute Icirc Iuml ETH Ntilde Ograve Oacute Ocirc Otilde Ouml times Oslash Ugrave Uacute Ucirc Uuml Yacute THORN
szlig agrave aacute acirc atilde auml aring aelig ccedil egrave eacute ecirc euml igrave iacute icirc iuml eth ntilde ograve oacute ocirc
otilde ouml divide oslash ugrave uacute ucirc uuml yacute thorn yuml OElig oelig Scaron scaron Yuml fnof circ tilde Alpha Beta Gamma Delta
Epsilon Zeta Eta Theta Iota Kappa Lambda Mu Nu Xi Omicron Pi Rho Sigma Tau Upsilon Phi Chi Psi Omega alpha beta gamma delta epsilon zeta eta
theta iota kappa lambda mu nu xi omicron pi rho sigmaf sigma tau upsilon phi chi psi omega thetasym upsih piv ensp emsp thinsp zwnj zwj lrm
rlm ndash mdash lsquo rsquo sbquo ldquo rdquo bdquo dagger Dagger bull hellip permil prime Prime lsaquo rsaquo oline frasl euro image weierp
real trade alefsym larr uarr rarr darr harr crarr lArr uArr rArr dArr hArr forall part exist empty nabla isin notin ni prod sum minus lowast
radic prop infin ang and or cap cup int there4 sim cong asymp ne equiv le ge sub sup nsub sube supe oplus otimes perp sdot lceil rceil
lfloor rfloor lang rang loz spades clubs hearts diams
Tab NewLine excl QUOT num dollar percnt AMP lpar rpar ast midast plus comma period sol colon semi LT equals GT quest commat lsqb lbrack bsol
rsqb rbrack Hat lowbar UnderBar grave DiacriticalGrave lcub lbrace verbar vert VerticalLine rcub rbrace`

// entities are those names by character.
var entities = sync.OnceValue(func() map[rune][]string {
	names := map[rune][]string{' ': {"nbsp"}} // what a page shows for a space
	for _, name := range strings.Fields(entityNames) {
		if c := []rune(html.UnescapeString("&" + name + ";")); len(c) == 1 {
			names[c[0]] = append(names[c[0]], name)
		}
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
			// On its own it needs its padding, or its exact last character.
			p = `\b` + p + `(?:` + char + fmt.Sprintf(`(?:=|%%3[Dd]){%d}|`, padding) + encoded[end:] + `\b)`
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
