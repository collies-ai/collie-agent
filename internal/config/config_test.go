package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveDefaultAndNamedProfiles(t *testing.T) {
	base := t.TempDir()
	t.Setenv("COLLIE_AGENT_CONFIG_DIR", base)

	def, err := Resolve("")
	if err != nil {
		t.Fatal(err)
	}
	work, err := Resolve("work")
	if err != nil {
		t.Fatal(err)
	}
	if def.Name != DefaultProfile || def.Dir != filepath.Join(base, "poimo-agent") {
		t.Errorf("default profile = %+v", def)
	}
	if work.Dir != filepath.Join(base, "poimo-agent-work") {
		t.Errorf("work profile dir = %s", work.Dir)
	}
	if def.CredentialsPath() == work.CredentialsPath() || def.LockPath() == work.LockPath() || def.StatePath() == work.StatePath() {
		t.Error("profiles share files")
	}
}

func TestResolveUsesXDGThenHome(t *testing.T) {
	t.Setenv("COLLIE_AGENT_CONFIG_DIR", "")
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	p, _ := Resolve("")
	if p.Dir != filepath.Join(xdg, "poimo-agent") {
		t.Errorf("dir = %s", p.Dir)
	}
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)
	p, _ = Resolve("")
	if p.Dir != filepath.Join(home, ".config", "poimo-agent") {
		t.Errorf("dir = %s", p.Dir)
	}
}

func TestValidateProfile(t *testing.T) {
	for _, ok := range []string{"default", "work", "a", "team-2"} {
		if err := ValidateProfile(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Work", "../x", "a/b", "-x", "a b", "x.y", "0123456789012345678901234567890123"} {
		if ValidateProfile(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCredentialsAreWrittenWith0600(t *testing.T) {
	t.Setenv("COLLIE_AGENT_CONFIG_DIR", t.TempDir())
	p, _ := Resolve("")
	if _, err := p.LoadCredentials(); err != ErrNotPaired {
		t.Fatalf("before pairing: %v, want ErrNotPaired", err)
	}
	c := &Credentials{Server: "https://collies.sh", MachineID: "42", MachineToken: "secret", Name: "laptop", PairedAt: time.Now().UTC()}
	if err := p.SaveCredentials(c); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p.CredentialsPath())
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("credentials mode = %o, want 600", perm)
	}
	dir, _ := os.Stat(p.Dir)
	if perm := dir.Mode().Perm(); perm != 0o700 {
		t.Errorf("config dir mode = %o, want 700", perm)
	}
	got, err := p.LoadCredentials()
	if err != nil || got.MachineToken != "secret" || got.MachineID != "42" {
		t.Fatalf("loaded %+v, %v", got, err)
	}

	// Overwriting keeps 0600 even if someone loosened the file.
	_ = os.Chmod(p.CredentialsPath(), 0o644)
	if err := p.SaveCredentials(c); err != nil {
		t.Fatal(err)
	}
	info, _ = os.Stat(p.CredentialsPath())
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("after overwrite mode = %o, want 600", perm)
	}
	entries, _ := os.ReadDir(p.Dir)
	if len(entries) != 1 {
		t.Errorf("leftover temp files: %v", entries)
	}

	if err := p.DeleteCredentials(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.LoadCredentials(); err != ErrNotPaired {
		t.Errorf("after delete: %v", err)
	}
}

func TestNormalizeServer(t *testing.T) {
	good := map[string]string{
		"https://collies.sh":         "https://collies.sh",
		"https://collies.sh/":        "https://collies.sh",
		" https://collie.example/x/": "https://collie.example/x",
		"http://localhost:3000":      "http://localhost:3000",
		"http://127.0.0.1:3000/":     "http://127.0.0.1:3000",
	}
	for in, want := range good {
		got, err := NormalizeServer(in)
		if err != nil || got != want {
			t.Errorf("NormalizeServer(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "collies.sh", "http://collies.sh", "ftp://collies.sh", "https://collies.sh?x=1"} {
		if _, err := NormalizeServer(bad); err == nil {
			t.Errorf("NormalizeServer(%q) accepted", bad)
		}
	}
}

func TestPermissionModesInTheConfigAreChecked(t *testing.T) {
	t.Setenv("COLLIE_AGENT_CONFIG_DIR", t.TempDir())
	p, _ := Resolve("")
	write := func(body string) {
		t.Helper()
		if err := os.MkdirAll(p.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p.SettingsPath(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"permission_mode": "full", "bindings": [{"runner_id": 1, "permission_mode": "plan"}]}`)
	s, err := p.LoadSettings()
	if err != nil || s.PermissionMode != "full" || s.Bindings[0].PermissionMode != "plan" {
		t.Fatalf("LoadSettings = %+v, %v", s, err)
	}
	for _, body := range []string{`{"permission_mode": "pln"}`, `{"bindings": [{"runner_id": 1, "permission_mode": "bypassPermissions"}]}`} {
		write(body)
		if _, err := p.LoadSettings(); err == nil {
			t.Errorf("%s: no error for an unknown permission mode", body)
		}
	}
}

// An agents pin is one agent (a string, as before lists) or a list of them; a single agent is written back as a string.
func TestAgentsPinIsAStringOrAList(t *testing.T) {
	t.Setenv("COLLIE_AGENT_CONFIG_DIR", t.TempDir())
	p, _ := Resolve("")
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"bindings": [{"runner_id": 1, "agents": {"code": "codex", "reviewer": ["claude", "codex", "claude"], "research": ["agy", "grok"]}}]}`
	if err := os.WriteFile(p.SettingsPath(), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := p.LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	agents := s.Bindings[0].Agents
	if fmt.Sprint(agents["code"]) != "[codex]" || fmt.Sprint(agents["reviewer"]) != "[claude codex]" || agents["reviewer"].Primary() != "claude" ||
		fmt.Sprint(agents["research"]) != "[agy grok]" {
		t.Errorf("agents = %v", agents)
	}
	out, err := json.Marshal(agents)
	if err != nil || string(out) != `{"code":"codex","research":["agy","grok"],"reviewer":["claude","codex"]}` {
		t.Errorf("marshal = %s, %v", out, err)
	}
	// An empty agent (a config from before lists) is an explicit override that allows none, kept apart from no pin.
	var empty map[string]AgentPin
	if err := json.Unmarshal([]byte(`{"code": "", "reviewer": []}`), &empty); err != nil {
		t.Fatal(err)
	}
	if empty["code"] == nil || len(empty["code"]) != 0 || empty["reviewer"] == nil || len(empty["reviewer"]) != 0 {
		t.Errorf("empty pins = %#v, want empty non-nil", empty)
	}
	if out, _ := json.Marshal(empty); string(out) != `{"code":"","reviewer":""}` {
		t.Errorf("empty pins marshal = %s", out)
	}
	var bad AgentPin
	if err := json.Unmarshal([]byte(`{"code": 1}`), &bad); err == nil {
		t.Error("an object was accepted as an agents pin")
	}
}

// repo_setup is true for every repo or a list of GitHub repos, off without it; a value it cannot read is an error, and
// saving the file keeps it.
func TestRepoSetupIsABooleanOrAListOfRepos(t *testing.T) {
	t.Setenv("COLLIE_AGENT_CONFIG_DIR", t.TempDir())
	p, _ := Resolve("")
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]struct{ collie, other, noOrigin bool }{
		`{}`:                                    {},
		`{"repo_setup": null}`:                  {},
		`{"repo_setup": false}`:                 {},
		`{"repo_setup": []}`:                    {},
		`{"repo_setup": true}`:                  {true, true, true},
		`{"repo_setup": ["Collies-AI/collie"]}`: {collie: true},
	} {
		if err := os.WriteFile(p.SettingsPath(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, when := range []string{"read", "saved and read"} {
			s, err := p.LoadSettings()
			if err != nil {
				t.Fatalf("%s: %v", body, err)
			}
			r := s.RepoSetup
			if r.For("collies-ai/collie") != want.collie || r.For("someone/else") != want.other || r.For("") != want.noOrigin {
				t.Errorf("%s, %s: %+v", body, when, r)
			}
			if err := p.SaveSettings(s); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, bad := range []string{`"collies-ai/collie"`, `["collie"]`, `["https://github.com/collies-ai/collie"]`, `[""]`, `[1]`, `{"all": true}`, `1`} {
		if err := os.WriteFile(p.SettingsPath(), []byte(`{"repo_setup": `+bad+`}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := p.LoadSettings(); err == nil || !strings.Contains(err.Error(), "repo_setup") {
			t.Errorf("repo_setup %s: err = %v, want one that names it", bad, err)
		}
	}
}

// Each profile and each config directory has its own clones; the variables move them.
func TestReposDirIsOnePerProfileAndConfigDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{"POIMO_AGENT_CONFIG_DIR", "COLLIE_AGENT_CONFIG_DIR", "XDG_CONFIG_HOME", "POIMO_AGENT_DATA_DIR", "COLLIE_AGENT_DATA_DIR", "XDG_DATA_HOME"} {
		t.Setenv(key, "")
	}
	dir := func(profile string) string {
		p, err := Resolve(profile)
		if err != nil {
			t.Fatal(err)
		}
		return p.ReposDir
	}
	share := filepath.Join(home, ".local", "share")
	if got := dir(""); got != filepath.Join(share, "poimo-agent", "repos") {
		t.Errorf("default = %s", got)
	}
	if got := dir("work"); got != filepath.Join(share, "poimo-agent-work", "repos") {
		t.Errorf("work = %s", got)
	}
	seen := map[string]bool{dir(""): true}
	for _, base := range []string{"/a", "/b"} {
		t.Setenv("POIMO_AGENT_CONFIG_DIR", base)
		if got := dir(""); seen[got] || filepath.Dir(filepath.Dir(got)) != share {
			t.Errorf("config dir %s = %s", base, got)
		} else {
			seen[got] = true
		}
	}
	t.Setenv("POIMO_AGENT_CONFIG_DIR", "")
	t.Setenv("XDG_DATA_HOME", "relative")
	if got := dir(""); got != filepath.Join(share, "poimo-agent", "repos") {
		t.Errorf("relative XDG_DATA_HOME = %s", got)
	}
	t.Setenv("XDG_DATA_HOME", "/data")
	if got := dir(""); got != "/data/poimo-agent/repos" {
		t.Errorf("XDG_DATA_HOME = %s", got)
	}
	t.Setenv("POIMO_AGENT_DATA_DIR", "/own")
	if got := dir("work"); got != "/own/poimo-agent-work/repos" {
		t.Errorf("POIMO_AGENT_DATA_DIR = %s", got)
	}
}
