package session

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"

	"github.com/collies-ai/collie-agent/internal/secrets"
)

// New passwords. The agent says what an app takes and never knows enough to guess the result.

const (
	defaultPattern         = "[A-Za-z0-9]{20}"
	minPassword            = 8
	maxPassword            = 128
	maxDraws               = 1000
	maxPattern, maxMatches = 500, 10
)

// minPasswords is how many a pattern must allow, 2^40, also after must_match.
var minPasswords = new(big.Int).Lsh(big.NewInt(1), 40)

// newPassword draws one of pattern that matches every one of must.
func newPassword(pattern string, must []string) (secrets.Secret, error) {
	none := secrets.Secret{}
	if pattern == "" {
		pattern = defaultPattern
	}
	places, err := placesOf(pattern)
	if err != nil {
		return none, err
	}
	if len(places) < minPassword || len(places) > maxPassword {
		return none, fmt.Errorf("the pattern must give %d to %d characters, and this one gives %d (a repeat such as {12,20} gives its longest)", minPassword, maxPassword, len(places))
	}
	if len(must) > maxMatches {
		return none, fmt.Errorf("must_match takes at most %d expressions", maxMatches)
	}
	var matches []*regexp.Regexp
	for _, m := range must {
		re, err := regexp.Compile(m)
		if err != nil || len(m) > maxPattern {
			return none, errors.New("must_match has an expression that is not valid: use Go's syntax, which has no lookahead, one expression for each rule")
		}
		matches = append(matches, re)
	}
	all := big.NewInt(1)
	for _, place := range places {
		all.Mul(all, big.NewInt(int64(len(place))))
	}
	const guessable = "it would be too easy to guess: the pattern, with must_match, must allow at least 2^40 passwords. Make it longer or let it have more characters"
	if all.Cmp(minPasswords) < 0 {
		return none, errors.New(guessable)
	}
	draws := maxDraws
	if len(matches) == 0 {
		draws = 1
	}
	// The first that fits is the password. The others only tell how many of all fit, more or less.
	password, fit := "", int64(0)
	for range draws {
		drawn := make([]byte, len(places))
		for i, place := range places {
			n, err := rand.Int(rand.Reader, big.NewInt(int64(len(place))))
			if err != nil {
				return none, errors.New("this machine gave no random numbers")
			}
			drawn[i] = place[n.Int64()]
		}
		if slices.ContainsFunc(matches, func(re *regexp.Regexp) bool { return !re.Match(drawn) }) {
			continue
		}
		if fit++; fit == 1 {
			password = string(drawn)
		}
	}
	if fit == 0 {
		return none, fmt.Errorf("none of %d passwords of the pattern matched must_match. Put what is always there in the pattern itself, or make must_match less strict", draws)
	}
	if all.Mul(all, big.NewInt(fit)).Cmp(new(big.Int).Mul(minPasswords, big.NewInt(int64(draws)))) < 0 {
		return none, errors.New(guessable)
	}
	return secrets.NewSecret(password), nil
}

// placesOf is what each character of a password can be. A repeat takes its longest form, so every pattern has one length:
// each choice gives another password, and their number is exact.
func placesOf(pattern string) ([]string, error) {
	bad := errors.New("the pattern takes only characters, classes such as [A-Za-z0-9/], and repeats with an end such as {16}")
	if len(pattern) > maxPattern {
		return nil, bad
	}
	tree, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil, bad
	}
	var places []string
	var add func(*syntax.Regexp) error
	add = func(re *syntax.Regexp) error {
		if len(places) > maxPassword {
			return nil // too long already
		}
		times := 1
		switch re.Op {
		case syntax.OpEmptyMatch, syntax.OpBeginText, syntax.OpEndText:
			return nil
		case syntax.OpLiteral:
			if re.Flags&syntax.FoldCase != 0 {
				return bad
			}
			for _, c := range re.Rune {
				if c <= ' ' || c > '~' {
					return errors.New("the pattern can have only visible ASCII characters")
				}
				places = append(places, string(c))
			}
			return nil
		case syntax.OpCharClass:
			var chars strings.Builder
			for i := 0; i < len(re.Rune); i += 2 {
				for c := max(re.Rune[i], '!'); c <= min(re.Rune[i+1], '~'); c++ {
					chars.WriteRune(c)
				}
			}
			if chars.Len() == 0 {
				return errors.New("the pattern can have only visible ASCII characters")
			}
			places = append(places, chars.String())
			return nil
		case syntax.OpRepeat:
			if times = re.Max; times < 0 {
				return bad
			}
		case syntax.OpConcat, syntax.OpCapture, syntax.OpQuest:
		default:
			return bad
		}
		for range times {
			for _, sub := range re.Sub {
				if err := add(sub); err != nil {
					return err
				}
			}
			if len(places) > maxPassword {
				break
			}
		}
		return nil
	}
	err = add(tree)
	return places, err
}
