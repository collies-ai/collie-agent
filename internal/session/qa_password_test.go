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
		{"[A-Za-z0-9]{16}", []string{"^Abcdefgh12345678$"}, "none of 1000 passwords"},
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
	// must_match counts too: two letters of 26 leave 1 in 676 of 2^47 passwords.
	refused := 0
	for range 20 {
		if _, err := newPassword("[a-z]{10}", []string{"^ab"}); err != nil {
			refused++
		}
	}
	if refused < 18 {
		t.Errorf("a must_match that leaves few passwords was refused %d times of 20", refused)
	}
}
