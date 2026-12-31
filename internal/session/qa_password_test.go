package session

import (
	"regexp"
	"strings"
	"testing"
)

func TestANewPasswordFollowsTheAppsRules(t *testing.T) {
	for _, c := range []struct {
		pattern string
		must    []string
		want    string
	}{
		{"[A-Za-z0-9/]{16}", []string{"^[^/]*/[^/]*$"}, `^(?:[A-Za-z0-9]*/[A-Za-z0-9]*)$`}, // exactly one slash (C2)
		{"", nil, `^[A-Za-z0-9]{20}$`},
		{`^[A-Z][a-z]{6}-\d{4}[!#$]?$`, nil, `^[A-Z][a-z]{6}-[0-9]{4}[!#$]$`},
		{"[a-zA-Z0-9]{8,12}", []string{"[a-z]", "[A-Z]", "[0-9]"}, `^[a-zA-Z0-9]{12}$`},
		{`(?:[a-z]{3}\.){5}`, nil, `^(?:[a-z]{3}\.){5}$`},
		{`[^a-z]{12}`, nil, `^[!-` + "`" + `{-~]{12}$`},
		{`\w{12}`, nil, `^\w{12}$`},
	} {
		seen, places := map[string]bool{}, map[int]bool{}
		for range 200 {
			made, err := newPassword(c.pattern, c.must)
			if err != nil {
				t.Fatalf("%s: %v", c.pattern, err)
			}
			p := made.Reveal()
			if !regexp.MustCompile(c.want).MatchString(p) {
				t.Fatalf("%s gave one that is not %s", c.pattern, c.want)
			}
			if len(c.pattern) == 16 && (len(p) != 16 || strings.Count(p, "/") != 1) {
				t.Fatalf("not 16 characters with one slash")
			}
			seen[p], places[strings.Index(p, "/")] = true, true
		}
		if len(seen) != 200 {
			t.Errorf("%s: %d different ones of 200", c.pattern, len(seen))
		}
		if len(c.must) == 1 && len(places) < 10 {
			t.Errorf("the slash was in only %d places", len(places))
		}
	}
}

func TestAPasswordTheAgentCouldGuessIsRefused(t *testing.T) {
	for _, c := range []struct {
		pattern string
		must    []string
		why     string
	}{
		{"[a-z]{8}", nil, "easy to guess"}, // 2^37.6
		{"[01]{39}", nil, "easy to guess"},
		{"Secret-Password-1", nil, "easy to guess"},
		{"a{0,60}a{0,60}", nil, "easy to guess"}, // many ways to the same text
		{"[A-Za-z0-9]{16}", []string{"^Abcdefgh12345678$"}, "easy to guess"},
		{"[a-z]{10}", []string{"^ab"}, "easy to guess"}, // 26^8, 2^37.6
		{"[a-z]{16}", []string{"[0-9]"}, "contradict"},
		{"[a-z]{128}", []string{"[a-m].{60}[n-z].{20}q$"}, "too complex"},
		{"[A-Za-z0-9]{16}", []string{"^Abcdefgh"}, "none of 1000 passwords"},
		{"[A-Za-z]{7}", nil, "8 to 128"},
		{"[A-Za-z0-9]{129}", nil, "8 to 128"},
		{"(?:(?:[a-z]{100}){10}){1}", nil, "8 to 128"},
		{"[a-z]+", nil, "with an end"},
		{"[a-z]{12,}", nil, "with an end"},
		{"[a-z]*", nil, "with an end"},
		{".{16}", nil, "takes only"},
		{"(?:abcdefgh|[a-z]{20})", nil, "takes only"},
		{"(?i)abcdefghijklmnopq[a-z]{16}", nil, "takes only"},
		{"[a-z", nil, "takes only"},
		{"[é-ü]{16}", nil, "visible ASCII"},
		{"[a-z ]{12} x", nil, "visible ASCII"},
		{"[A-Za-z0-9]{16}", []string{"(?=.*[0-9])"}, "no lookahead"},
	} {
		if p, err := newPassword(c.pattern, c.must); err == nil || !strings.Contains(err.Error(), c.why) || p.Reveal() != "" {
			t.Errorf("%q with %q: %v, want %q", c.pattern, c.must, err, c.why)
		}
	}
	// 127 * 2^33 passwords: near enough to 2^40 that an estimate would take it now and then.
	for range 100 {
		if _, err := newPassword("[01]{41}", []string{"^0[01]{0,6}1"}); err == nil || !strings.Contains(err.Error(), "easy to guess") {
			t.Fatalf("fewer than 2^40 passwords: %v", err)
		}
	}
	if _, err := newPassword("[01]{41}", []string{"^1"}); err != nil { // 2^40 of them
		t.Errorf("exactly 2^40 passwords: %v", err)
	}
}

func TestPasswordsAreCountedOneByOne(t *testing.T) {
	places := []string{"a", "aB1", "-a1", "ab/", "B-1", "ab"}
	texts := []string{""}
	for _, place := range places {
		var longer []string
		for _, text := range texts {
			for _, c := range place {
				longer = append(longer, text+string(c))
			}
		}
		texts = longer
	}
	for _, must := range [][]string{
		nil, {""}, {"1"}, {"[0-9]", "[A-Z]"}, {"^[^/]*/[^/]*$"}, {"^a.*b$"}, {`\b1`}, {`\B-`, `a\b`}, {`(?i)b.b`}, {`(?m)^a$`}, {`(?:a|1){2,3}`},
		{`^(?:.[aB]|..1)+$`}, {`\Aaa`, `b\z`}, {`1.*1|B{2}`}, {`[^a-z]{3}`, `^.{6}$`}, {`x`}, {`^.{5}$`}, {`$`}, {`a?$`}, {`\w{4}`, `\W`},
	} {
		want := int64(0)
		for _, text := range texts {
			fits := true
			for _, m := range must {
				fits = fits && regexp.MustCompile(m).MatchString(text)
			}
			if fits {
				want++
			}
		}
		if got, err := countMatching(places, must); err != nil || got.Int64() != want {
			t.Errorf("%q: counted %v, %v, there are %d", must, got, err, want)
		}
	}
}
