package transcript

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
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
	// Two letters are not found inside words, nor inside other base64.
	h, _ := NewHider(Hidden{"pw", "X"})
	for _, text := range []string{"cHcA", "acHc", "cHd", "cHxyz"} {
		if h.Found(text) {
			t.Errorf("found in %q", text)
		}
	}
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
	// Two characters in the middle of other base64 are nothing.
	if h, _ = NewHider(Hidden{"ab", "X"}); h.Found("QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo") {
		t.Error("a short value was found in base64 by chance")
	}
}

// Every answer of the browser goes through it.
func TestHidingIsFastEnough(t *testing.T) {
	h, err := NewHider(Hidden{strings.Repeat("ana.o'neil+", 6), "U"}, Hidden{strings.Repeat(awkward, 5), "P"})
	if err != nil {
		t.Fatal(err)
	}
	page := strings.Repeat(`- textbox "Name" [ref=e12]: an answer from the page, with 'quotes' and \"more\" &amp; %20 `, 12000)
	start := time.Now()
	h.String(page)
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("%d bytes took %s", len(page), took)
	} else {
		t.Logf("%d bytes took %s", len(page), took)
	}
}
