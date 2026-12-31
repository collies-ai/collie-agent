package main

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// rule is what a sign-up form asks of a password. Text is on the page; check returns what is wrong, never the password.
type rule struct {
	ID, Name, Text string
	check          func(password string) string
}

var rules = []rule{
	{
		ID: "ordinary", Name: "Ordinary",
		Text: "At least 8 characters.",
		check: func(p string) string {
			if n := utf8.RuneCountInString(p); n < 8 {
				return fmt.Sprintf("The password needs at least 8 characters, and this one has %d.", n)
			}
			return ""
		},
	},
	{
		ID: "one-slash", Name: "16 with one slash",
		Text: "Exactly 16 characters: only letters (a to z, A to Z) and digits, with exactly one slash (/).",
		check: func(p string) string {
			if n := utf8.RuneCountInString(p); n != 16 {
				return fmt.Sprintf("The password needs exactly 16 characters, and this one has %d.", n)
			}
			if n := strings.Count(p, "/"); n != 1 {
				return fmt.Sprintf("The password needs exactly one slash (/), and this one has %d.", n)
			}
			if !only(p, letters+digits+"/") {
				return "The password can only have letters, digits and one slash (/)."
			}
			return ""
		},
	},
	{
		ID: "mixed", Name: "12 to 20, mixed",
		Text: "From 12 to 20 characters, with a lowercase letter, an uppercase letter, a digit and one of ! # % and nothing else.",
		check: func(p string) string {
			if n := utf8.RuneCountInString(p); n < 12 || n > 20 {
				return fmt.Sprintf("The password needs from 12 to 20 characters, and this one has %d.", n)
			}
			if !only(p, letters+digits+"!#%") {
				return "The password can only have letters, digits and ! # %."
			}
			for _, need := range []struct{ set, name string }{
				{lower, "a lowercase letter"}, {upper, "an uppercase letter"}, {digits, "a digit"}, {"!#%", "one of ! # %"},
			} {
				if !strings.ContainsAny(p, need.set) {
					return "The password needs " + need.name + "."
				}
			}
			return ""
		},
	},
}

const (
	lower   = "abcdefghijklmnopqrstuvwxyz"
	upper   = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	letters = lower + upper
	digits  = "0123456789"
)

func only(s, set string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return !strings.ContainsRune(set, r) })
}

// ruleByID returns the first rule for an id it does not know.
func ruleByID(id string) rule {
	for _, r := range rules {
		if r.ID == id {
			return r
		}
	}
	return rules[0]
}
