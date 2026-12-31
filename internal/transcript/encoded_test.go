package transcript

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"maps"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// awkward needs escaping in every form.
const awkward = `p'"\<&>/+ %é€😀` + "`$" + `{x}#1`

// encodings are the ways a page, a tool or a log writes v.
func encodings(v string) map[string]string {
	asJSON := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	plainJSON := func(s string) string {
		var b strings.Builder
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(false)
		_ = e.Encode(s)
		return strings.TrimSpace(b.String())
	}
	units, points, hex, old, misread := "", "", "", "", ""
	for _, c := range v {
		switch {
		case c < 0x80:
			old += url.QueryEscape(string(c))
		case c < 0x100:
			old += fmt.Sprintf("%%%02X", c)
		default:
			for _, u := range utf16.Encode([]rune{c}) {
				old += fmt.Sprintf("%%u%04X", u)
			}
		}
		if c > 0xffff {
			c -= 0x10000
			units += fmt.Sprintf(`\u%04X\u%04x`, 0xd800+c>>10, 0xdc00+c&0x3ff)
			c += 0x10000
		} else {
			units += fmt.Sprintf(`\u%04X`, c)
		}
		points += fmt.Sprintf(`\u{%x}`, c)
		hex += fmt.Sprintf("&#x%X;", c)
	}
	for _, octet := range []byte(v) {
		if octet >= 0x80 && octet < 0xa0 {
			misread += string(windows1252[octet-0x80])
		} else {
			misread += string(rune(octet))
		}
	}
	js := strings.NewReplacer(`\"`, `"`, `'`, `\'`).Replace(strings.Trim(plainJSON(v), `"`))
	component := strings.NewReplacer("+", "%20", "%27", "'").Replace(url.QueryEscape(v))
	b64, b64url := base64.StdEncoding, base64.RawURLEncoding
	return map[string]string{
		"escape()": old, "read in another charset": misread, "plain": v, "JSON": plainJSON(v), "JSON for HTML": asJSON(v), "JSON in JSON": asJSON(asJSON(v)), "JSON with \\/": strings.ReplaceAll(plainJSON(v), "/", `\/`),
		"JavaScript": js, "JavaScript, by unit": units, "JavaScript, by code point": points, "YAML": strings.ReplaceAll(v, "'", "''"),
		"HTML": html.EscapeString(v), "HTML names": strings.NewReplacer("&", "&amp;", "'", "&apos;", `"`, "&quot;", "<", "&lt;", ">", "&gt;").Replace(v),
		"HTML text": strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(v), "HTML by number": hex, "HTML in JSON": asJSON(html.EscapeString(v)), "JSON in HTML": html.EscapeString(asJSON(v)), "plain JSON in HTML": html.EscapeString(plainJSON(v)), "HTML twice": html.EscapeString(html.EscapeString(v)),
		"form": url.QueryEscape(v), "path": url.PathEscape(v), "encodeURIComponent": component,
		"address twice": url.QueryEscape(url.QueryEscape(v)), "JSON in an address": url.QueryEscape(asJSON(v)),
		"base64": b64.EncodeToString([]byte(v)), "base64 for URLs": b64url.EncodeToString([]byte(v)), "base64 in a form": url.QueryEscape(b64.EncodeToString([]byte(v))),
		"Basic, 1": b64.EncodeToString([]byte("ab:" + v)), "Basic, 2": b64.EncodeToString([]byte("abc:" + v)), "Basic, 3": b64.EncodeToString([]byte("abcd:" + v)),
		"base64, more after": b64.EncodeToString([]byte("a:" + v + ":more")), "base64 of JSON's middle": b64.EncodeToString([]byte(`{"a":1,"b":"` + v + `!"}`)),
	}
}

func TestAKnownValueIsHiddenInEveryForm(t *testing.T) {
	for _, v := range []string{awkward, "zq#7'kW", "correct horse", "p#'1", "ñandú", "abc123"} {
		h, err := NewHider(Hidden{"ana@example.com", "QA_USERNAME"}, Hidden{v, "QA_PASSWORD"}, Hidden{"", "NOTHING"})
		if err != nil {
			t.Fatal(err)
		}
		r := NewRedactor("another-secret")
		r.AddExact(v)
		for form, text := range encodings(v) {
			whole := "before=" + text + "&after"
			if got := h.String(whole); !h.Found(whole) || !strings.Contains(got, "QA_PASSWORD") || strings.Contains(got, v) || !strings.HasPrefix(got, "before=") {
				t.Errorf("%q as %s: %q is %q", v, form, whole, got)
			}
			if got := r.String(whole); !strings.Contains(got, Redacted) || strings.Contains(got, v) {
				t.Errorf("%q as %s, redacted: %q", v, form, got)
			}
		}
	}
}

// Forms a value is written in that depend on what it has.
func TestHiderFormsOfSomeValues(t *testing.T) {
	for _, c := range []struct{ value, text string }{
		{"café123", "caf&eacute;123"}, {"café123", "caf&amp;eacute;123"}, {"café123", "Y2Fm6TEyMw=="}, {"café123", "Y2Fm6TEyMw"}, {"café123", "dXNlcjpjYWbpMTIz"},
		{"pw", "cHc"}, {"pw", "cHc="}, {"pw", "cHc%3D"}, {"pw", `"cHc"`}, {"x", "eA"}, {"x", "eA=="},
		{"a\bb\fc\vd", `a\bb\fc\vd`}, {"a\bb\fc", `{"p":"a\\bb\\fc"}`}, {"a\bb\fc", `a\u0008b\u000cc`},
		{"pass✓123", "pass&check;123"}, {"ÿ!", "/yE="}, {"ÿ!", "/yE"},
		{"p€$1!", "p&euro;&dollar;1&excl;"}, {"a|b", "a&vert;b"}, {"a|b", "a&verbar;b"}, {"[x]", "&lsqb;x&rbrack;"},
	} {
		h, err := NewHider(Hidden{c.value, "QA_PASSWORD"})
		if err != nil {
			t.Fatal(err)
		}
		if got := h.String("it is " + c.text + " there"); !h.Found(c.text) || !strings.Contains(got, "QA_PASSWORD") {
			t.Errorf("%q in %q: %q", c.value, c.text, got)
		}
		r := NewRedactor()
		r.AddExact(c.value)
		event, _ := json.Marshal(r.Prepare(NewEvent(ToolResult, time.Now(), map[string]any{"output": "it is " + c.text + " there"})))
		if !strings.Contains(string(event), Redacted) {
			t.Errorf("%q in %q was shipped: %s", c.value, c.text, event)
		}
	}
}

// hides fails when one of the texts, which all have value in some form, goes through the Hider or a shipped event.
func hides(t *testing.T, h *Hider, r *Redactor, value string, texts ...string) {
	t.Helper()
	list := make([]any, len(texts))
	for i, text := range texts {
		list[i] = text
		if got := h.String(text); !strings.Contains(got, "QA_PASSWORD") {
			t.Errorf("%q in %q: %q", value, text, got)
		}
	}
	event, _ := json.Marshal(r.Prepare(NewEvent(ToolCall, time.Now(), map[string]any{"input": map[string]any{"list": list}})))
	// A value of one letter is in the names of the event's fields too, so the list is found by its length.
	var shipped []any
	var find func(any)
	find = func(v any) {
		switch v := v.(type) {
		case []any:
			shipped = v
		case map[string]any:
			for _, in := range v {
				find(in)
			}
		}
	}
	var got any
	_ = json.Unmarshal(event, &got)
	if find(got); len(shipped) != len(texts) {
		t.Fatalf("the event is %s", event)
	}
	for i, text := range shipped {
		if !strings.Contains(text.(string), Redacted) {
			t.Errorf("%q in %q was shipped: %q", value, texts[i], text)
		}
	}
}

// together gives test the parts in groups, each a value with an a between them, and how to write that value with another
// text for one part. A value for each part would take minutes with the race detector.
func together(parts []string, test func(value string, group []string, with func(i int, text string) string)) {
	for group := range slices.Chunk(parts, 12) {
		test("p"+strings.Join(group, "a")+"5w", group, func(i int, text string) string {
			other := slices.Clone(group)
			other[i] = text
			return `"p` + strings.Join(other, "a") + `5w"`
		})
	}
}

func hiders(t *testing.T, value string) (*Hider, *Redactor) {
	t.Helper()
	h, err := NewHider(Hidden{value, "QA_PASSWORD"})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRedactor()
	r.AddExact(value)
	return h, r
}

// Every name HTML has, alone in HTML, twice in it, in JSON and in an address.
func TestEveryNameOfHTMLIsHidden(t *testing.T) {
	t.Parallel()
	values, count := map[string][]string{}, 0
	for line := range strings.Lines(entityList) {
		name, codes, _ := strings.Cut(strings.TrimSpace(line), " ")
		var c string
		for _, code := range strings.Fields(codes) {
			var n rune
			if _, err := fmt.Sscanf(code, "%x", &n); err != nil {
				t.Fatal(line, err)
			}
			c += string(n)
		}
		// Go's own table agrees, but for the two it lacks.
		if got := html.UnescapeString("&" + name); got != c && name != "nGt;" && name != "nLt;" {
			t.Errorf("%s is %q, and %q in the list", name, got, c)
		}
		values[c] = append(values[c], name)
		count++
	}
	if count != 2231 { // the standard's
		t.Fatalf("%d names", count)
	}
	together(slices.Sorted(maps.Keys(values)), func(value string, group []string, with func(int, string) string) {
		h, r := hiders(t, value)
		var texts []string
		for i, c := range group {
			for _, name := range values[c] {
				for _, text := range []string{"&" + name, "&amp;" + name, "&#38;" + name, `\u0026` + name, url.QueryEscape("&" + name)} {
					texts = append(texts, with(i, text))
				}
			}
		}
		hides(t, h, r, value, texts...)
	})
}

// Base64 of values of one to four bytes that give every character, in every place and next to anything.
func TestEveryStartOfBase64IsHidden(t *testing.T) {
	t.Parallel()
	for i := range 256 {
		for _, rest := range []string{"", "!", "\u00ff?", "~~~"} {
			if len(rest) > 1 && i%8 != 0 {
				continue
			}
			latin1 := string(rune(i)) + rest
			raw := make([]byte, 0, 4)
			for _, c := range latin1 {
				raw = append(raw, byte(c))
			}
			h, r := hiders(t, latin1)
			var texts []string
			for _, octets := range [][]byte{raw, []byte(latin1)} {
				for _, e := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
					text := e.EncodeToString(octets)
					for _, around := range []string{"%s", " %s ", `"%s"`, "x=%s&y", "%%3D%s%%26", `\n%s\n`, "_%s_", "/%s/", "a%sb"} {
						texts = append(texts, fmt.Sprintf(around, text))
					}
					texts = append(texts, "x="+url.QueryEscape(text))
					texts = append(texts, strings.NewReplacer("+", "&plus;", "/", "&#x2F;", "=", "&equals;").Replace(text))
					if len(octets) < 2 {
						continue // one byte leaves nothing of its own inside others
					}
					for _, before := range []string{"u:", "us:", "usr:"} {
						texts = append(texts, e.EncodeToString(append([]byte(before), octets...)))
						texts = append(texts, e.EncodeToString(append(append([]byte(before), octets...), ":more"...)))
					}
				}
			}
			hides(t, h, r, latin1, texts...)
		}
	}
}

// Every character of Latin-1 and Windows-1252 by its number, in the ways strings and HTML have.
func TestEveryNumberOfACharacterIsHidden(t *testing.T) {
	t.Parallel()
	chars := slices.Clone(windows1252)
	for i := range 256 {
		chars = append(chars, rune(i))
	}
	forms := func(c rune) []string {
		texts := []string{fmt.Sprintf("&#%d;", c), fmt.Sprintf("&#%d", c), fmt.Sprintf("&#x%X;", c), fmt.Sprintf("&#x%x", c), fmt.Sprintf("&#0%d;", c), fmt.Sprintf(`\U%08x`, c), fmt.Sprintf(`\u{%x}`, c)}
		hex, octal := "", ""
		for _, octet := range []byte(string(c)) {
			hex, octal = hex+fmt.Sprintf(`\x%02x`, octet), octal+fmt.Sprintf(`\%03o`, octet)
		}
		if texts = append(texts, hex, octal); c < 256 {
			texts = append(texts, fmt.Sprintf(`\x%02X`, c), fmt.Sprintf(`\%o`, c))
		}
		if at := slices.Index(windows1252, c); at >= 0 {
			texts = append(texts, fmt.Sprintf("&#%d;", 0x80+at), fmt.Sprintf("&#x%x;", 0x80+at))
		}
		return texts
	}
	var parts []string
	for _, c := range append(chars, '✓', '😀') {
		parts = append(parts, string(c))
	}
	together(parts, func(value string, group []string, with func(int, string) string) {
		h, r := hiders(t, value)
		var texts []string
		for i, c := range group {
			for _, text := range forms([]rune(c)[0]) {
				texts = append(texts, with(i, text), with(i, url.QueryEscape(text)))
			}
		}
		hides(t, h, r, value, texts...)
	})
}

func TestHiderNamesEachValue(t *testing.T) {
	h, err := NewHider(Hidden{"ana", "QA_USERNAME"}, Hidden{"ana-1'x", "QA_PASSWORD"})
	if err != nil {
		t.Fatal(err)
	}
	if got := h.String(`ana typed "ana-1\'x" and ana-1&#39;x: an apple`); got != `QA_USERNAME typed "QA_PASSWORD" and QA_PASSWORD: an apple` {
		t.Errorf("%q", got)
	}
	if none, err := NewHider(); err != nil || none.Found("x") || none.String("x") != "x" {
		t.Errorf("no values: %v", err)
	}
	// Other base64 stays as it is, and so does text with a part of the value.
	h, _ = NewHider(Hidden{"ana1", "X"})
	for _, text := range []string{"QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo", "YW5hYQ==", "ana&#50;", "ana&check;"} {
		if h.Found(text) {
			t.Errorf("found in %q", text)
		}
	}
}

// Every answer of the browser goes through it.
func BenchmarkHiding(b *testing.B) {
	h, _ := NewHider(Hidden{"owner@example.com", "U"}, Hidden{"kT7-vq'Zé_x92m!", "P"})
	page := strings.Repeat(`- textbox "Name" [ref=e12]: an answer from the page, with 'quotes' and \"more\" &amp; %20 `, 1200)
	b.SetBytes(int64(len(page)))
	for b.Loop() {
		h.String(page)
	}
}

func TestHidingIsFastEnough(t *testing.T) {
	h, err := NewHider(Hidden{strings.Repeat("ana.o'neil+", 6), "U"}, Hidden{strings.Repeat(awkward, 5), "P"})
	if err != nil {
		t.Fatal(err)
	}
	page := strings.Repeat(`- textbox "Name" [ref=e12]: an answer from the page, with 'quotes' and \"more\" &amp; %20 `, 3000)
	start := time.Now()
	h.String(page)
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("%d bytes took %s", len(page), took)
	} else {
		t.Logf("%d bytes took %s", len(page), took)
	}
}
