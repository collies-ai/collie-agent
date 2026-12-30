package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// CloneRepos is config.json's clone_repos: whether poimo-agent may use this machine's GitHub login to reach the
// repositories poimo shares with it, and of which owners. It is true, false or a list of GitHub owners. A nil
// *CloneRepos is a config.json without the setting: off, as is a value this version does not understand. Unlike the
// other settings, such a value is not an error: the rest of config.json still applies.
type CloneRepos struct {
	All    bool
	Owners []string // lowercase
	// Invalid is a value this version does not understand, kept as written so saving config.json does not lose it.
	Invalid json.RawMessage
}

// githubOwner is a GitHub user or organization name: no leading dash, so it is never read as an option.
var githubOwner = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,38}$`)

// ValidGitHubOwner tells whether name can be a GitHub user or organization.
func ValidGitHubOwner(name string) bool { return githubOwner.MatchString(name) }

// UnmarshalJSON reads a boolean or an array of owners; anything else is kept in Invalid and means off.
func (c *CloneRepos) UnmarshalJSON(data []byte) error {
	invalid := CloneRepos{Invalid: bytes.Clone(data)}
	var all bool
	if err := json.Unmarshal(data, &all); err == nil {
		*c = CloneRepos{All: all}
		return nil
	}
	// Pointers, so a null in the list is told apart from a name.
	var owners []*string
	if err := json.Unmarshal(data, &owners); err != nil {
		*c = invalid
		return nil
	}
	names := make([]string, 0, len(owners))
	for _, o := range owners {
		if o == nil {
			*c = invalid
			return nil
		}
		names = append(names, *o)
	}
	parsed, err := CloneOwners(names)
	if err != nil {
		*c = invalid
		return nil
	}
	*c = parsed
	return nil
}

// CloneOwners is the setting limited to owners: an error when one cannot be a GitHub owner. No owners is off.
func CloneOwners(owners []string) (CloneRepos, error) {
	var out CloneRepos
	for _, o := range owners {
		name := strings.ToLower(strings.TrimSpace(o))
		if !ValidGitHubOwner(name) {
			return CloneRepos{}, fmt.Errorf("%q is not a GitHub user or organization", o)
		}
		if !slices.Contains(out.Owners, name) {
			out.Owners = append(out.Owners, name)
		}
	}
	return out, nil
}

// ParseCloneRepos reads a --clone value: on, off, or a comma-separated list of GitHub owners.
func ParseCloneRepos(v string) (CloneRepos, error) {
	switch v = strings.TrimSpace(v); v {
	case "on":
		return CloneRepos{All: true}, nil
	case "off":
		return CloneRepos{}, nil
	}
	return CloneOwners(strings.Split(v, ","))
}

// MarshalJSON writes what UnmarshalJSON reads.
func (c CloneRepos) MarshalJSON() ([]byte, error) {
	switch {
	case c.Invalid != nil:
		return c.Invalid, nil
	case c.All || len(c.Owners) == 0:
		return json.Marshal(c.All)
	}
	return json.Marshal(c.Owners)
}

// Enabled tells whether it is on, for every owner or for some.
func (c *CloneRepos) Enabled() bool {
	return c != nil && c.Invalid == nil && (c.All || len(c.Owners) > 0)
}

// Allows tells whether it is on for the repositories of owner.
func (c *CloneRepos) Allows(owner string) bool {
	return c.Enabled() && (c.All || slices.Contains(c.Owners, strings.ToLower(owner)))
}

// String is the setting in words.
func (c *CloneRepos) String() string {
	switch {
	case c != nil && c.Invalid != nil:
		return "off (its value is not true, false or a list of GitHub owners)"
	case !c.Enabled():
		return "off"
	case c.All:
		return "on for every owner"
	}
	return "on for " + strings.Join(c.Owners, ", ")
}
