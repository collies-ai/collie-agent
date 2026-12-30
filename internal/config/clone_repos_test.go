package config

import (
	"os"
	"strings"
	"testing"
)

func TestCloneReposReadsItsValues(t *testing.T) {
	for _, tc := range []struct {
		json             string
		on, acme, others bool
	}{
		{`{}`, false, false, false},
		{`{"clone_repos": null}`, false, false, false},
		{`{"clone_repos": false}`, false, false, false},
		{`{"clone_repos": []}`, false, false, false},
		{`{"clone_repos": true}`, true, true, true},
		{`{"clone_repos": ["Acme"]}`, true, true, false},
		{`{"clone_repos": "true"}`, false, false, false},
		{`{"clone_repos": "acme"}`, false, false, false},
		{`{"clone_repos": 1}`, false, false, false},
		{`{"clone_repos": {"acme": true}}`, false, false, false},
		{`{"clone_repos": ["acme", 1]}`, false, false, false},
		{`{"clone_repos": ["acme", null]}`, false, false, false},
		{`{"clone_repos": ["acme/api"]}`, false, false, false},
		{`{"clone_repos": ["acme", "*"]}`, false, false, false},
		{`{"clone_repos": ["-acme"]}`, false, false, false},
	} {
		p := Profile{Name: "default", Dir: t.TempDir()}
		if err := os.WriteFile(p.SettingsPath(), []byte(strings.Replace(tc.json, "{", `{"max_concurrency": 3, `, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		if tc.json == `{}` {
			_ = os.WriteFile(p.SettingsPath(), []byte(`{"max_concurrency": 3}`), 0o600)
		}
		s, err := p.LoadSettings()
		if err != nil {
			t.Errorf("%s: %v", tc.json, err)
			continue
		}
		if s.MaxConcurrency != 3 {
			t.Errorf("%s: the rest of the config was lost", tc.json)
		}
		if s.CloneRepos.Enabled() != tc.on || s.CloneRepos.Allows("ACME") != tc.acme || s.CloneRepos.Allows("other") != tc.others {
			t.Errorf("%s: enabled %v, acme %v, other %v", tc.json, s.CloneRepos.Enabled(), s.CloneRepos.Allows("acme"), s.CloneRepos.Allows("other"))
		}
	}
}

// Saving another setting neither adds clone_repos nor changes what is there, also when this version cannot read it.
func TestSavingSettingsKeepsCloneRepos(t *testing.T) {
	for in, want := range map[string]string{
		`{}`:                                 "",
		`{"clone_repos": false}`:             `"clone_repos": false`,
		`{"clone_repos": true}`:              `"clone_repos": true`,
		`{"clone_repos": "only-on-sundays"}`: `"clone_repos": "only-on-sundays"`,
	} {
		p := Profile{Name: "default", Dir: t.TempDir()}
		if err := os.WriteFile(p.SettingsPath(), []byte(in), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := p.LoadSettings()
		if err != nil {
			t.Fatal(err)
		}
		s.MaxConcurrency = 4
		if err := p.SaveSettings(s); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(p.SettingsPath())
		if want == "" && strings.Contains(string(b), "clone_repos") || !strings.Contains(string(b), want) {
			t.Errorf("%s saved as %s", in, b)
		}
	}
}
