package site

import (
	"embed"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// The public suffix list (https://publicsuffix.org/list/) says which names many owners share: com, co.uk, vercel.app.
// list/public_suffix_list.dat is the good copy the repo keeps. A release puts the newest one next to it, as
// list/refreshed.dat (scripts/refresh-suffix-list.sh); git ignores that one, since GoReleaser refuses a changed tree.
//
//go:embed list/*.dat
var files embed.FS

const (
	keptList      = "list/public_suffix_list.dat"
	refreshedList = "list/refreshed.dat"
)

// rules are the list's: "com", "*.ck", "!www.ck", with every name in its xn-- form, as browsers have it.
type rules map[string]bool

var current = sync.OnceValue(func() rules {
	for _, name := range []string{refreshedList, keptList} {
		if b, err := files.ReadFile(name); err == nil {
			if r, err := parse(string(b)); err == nil {
				return r
			}
		}
	}
	// A test keeps the repo's copy good. With no list every name is its own site, which types less, never more.
	return rules{}
})

// What a whole list has at least; the real one had about 6,900 and 3,700 rules in December 2026.
const minICANN, minPrivate = 5000, 2500

// Check says why data is not a whole public suffix list.
func Check(data []byte) error {
	_, err := parse(string(data))
	return err
}

func parse(data string) (rules, error) {
	r := rules{}
	section, ended := "", map[string]bool{}
	count := map[string]int{}
	for i, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if mark, ok := strings.CutPrefix(line, "// ==="); ok {
			switch mark {
			case "BEGIN ICANN DOMAINS===", "BEGIN PRIVATE DOMAINS===":
				section = strings.Fields(mark)[1]
			case "END ICANN DOMAINS===", "END PRIVATE DOMAINS===":
				ended[section] = strings.Fields(mark)[1] == section
				section = ""
			}
			continue
		}
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		rule, ok := asciiRule(strings.Fields(line)[0])
		if section == "" || !ok {
			return nil, fmt.Errorf("line %d is not a rule of the list", i+1)
		}
		r[rule] = true
		count[section]++
	}
	if !ended["ICANN"] || !ended["PRIVATE"] {
		return nil, errors.New("a section is missing or cut")
	}
	if count["ICANN"] < minICANN || count["PRIVATE"] < minPrivate {
		return nil, fmt.Errorf("it has only %d and %d rules", count["ICANN"], count["PRIVATE"])
	}
	for _, known := range []string{"com", "co.uk", "*.ck", "!www.ck", "github.io", "vercel.app"} {
		if !r[known] {
			return nil, fmt.Errorf("it has no rule %s", known)
		}
	}
	return r, nil
}

// asciiRule is a rule with its name in xn-- form. A * is only taken as the whole first label, as the list has it.
func asciiRule(rule string) (string, bool) {
	prefix, name := "", rule
	for _, p := range []string{"!", "*."} {
		if rest, ok := strings.CutPrefix(rule, p); ok {
			prefix, name = p, rest
			break
		}
	}
	labels := strings.Split(strings.ToLower(name), ".")
	for i, l := range labels {
		if labels[i] = toASCII(l); labels[i] == "" || strings.ContainsAny(l, "*!/") {
			return "", false
		}
	}
	return prefix + strings.Join(labels, "."), true
}

// suffix is the ending of host that its owner shares with others, or "" when no rule has it.
func (r rules) suffix(host string) string {
	for name := host; ; {
		_, parent, more := strings.Cut(name, ".")
		switch {
		case r["!"+name]:
			return parent
		case r[name], more && r["*."+parent]:
			return name
		case !more:
			return ""
		}
		name = parent
	}
}

// toASCII is a label as DNS and browsers have it: unchanged, or in its xn-- form (RFC 3492); "" when it is too long. It
// does not normalize Unicode: a name written in an unusual way matches nothing.
func toASCII(label string) string {
	const base, tMin, tMax, skew, damp = 36, 1, 26, 38, 700
	runes := []rune(label)
	var out []byte
	for _, c := range runes {
		if c < 0x80 {
			out = append(out, byte(c))
		}
	}
	basic := len(out)
	if basic == len(runes) {
		if len(label) > 63 {
			return ""
		}
		return label
	}
	if len(runes) > 63 {
		return ""
	}
	if basic > 0 {
		out = append(out, '-')
	}
	n, delta, bias := rune(0x80), 0, 72
	for done := basic; done < len(runes); {
		next := rune(0x7fffffff)
		for _, c := range runes {
			if c >= n && c < next {
				next = c
			}
		}
		delta += int(next-n) * (done + 1)
		n = next
		for _, c := range runes {
			if c < n {
				delta++
			}
			if c != n {
				continue
			}
			q := delta
			for k := base; ; k += base {
				t := min(max(k-bias, tMin), tMax)
				if q < t {
					break
				}
				out = append(out, punyDigit(t+(q-t)%(base-t)))
				q = (q - t) / (base - t)
			}
			out = append(out, punyDigit(q))
			// Adapt the bias.
			if done == basic {
				delta /= damp
			} else {
				delta /= 2
			}
			delta += delta / (done + 1)
			k := 0
			for ; delta > (base-tMin)*tMax/2; k += base {
				delta /= base - tMin
			}
			bias = k + (base-tMin+1)*delta/(delta+skew)
			delta = 0
			done++
		}
		delta++
		n++
	}
	if len(out) > 59 {
		return ""
	}
	return "xn--" + string(out)
}

func punyDigit(d int) byte {
	if d < 26 {
		return byte('a' + d)
	}
	return byte('0' + d - 26)
}
