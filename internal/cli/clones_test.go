package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/config"
)

func TestClonesOnOffList(t *testing.T) {
	h := newHarness(t, "linux")
	path := filepath.Join(h.base, "poimo-agent", "config.json")
	if code := h.run("clones"); code != 0 || !strings.Contains(h.out.String(), "Repository access: off") {
		t.Errorf("list = %d %q", code, h.out)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("listing wrote config.json")
	}
	for _, tc := range []struct{ args, saved, says string }{
		{"on", `"clone_repos": true`, "on for every owner"},
		{"on Acme other", `"acme"`, "on for acme, other"},
		{"off", `"clone_repos": false`, "off"},
	} {
		if code := h.run(append([]string{"clones"}, strings.Fields(tc.args)...)...); code != 0 || !strings.Contains(h.out.String(), tc.says) {
			t.Errorf("clones %s = %d %q %q", tc.args, code, h.out, h.err)
		}
		if b, _ := os.ReadFile(path); !strings.Contains(string(b), tc.saved) {
			t.Errorf("clones %s saved %s", tc.args, b)
		}
		if h.run("clones", "list"); !strings.Contains(h.out.String(), "Repository access: "+tc.says) {
			t.Errorf("list after %s = %q", tc.args, h.out)
		}
	}
	before, _ := os.ReadFile(path)
	for _, args := range [][]string{{"clones", "on", "acme/api"}, {"clones", "on", "--all"}, {"clones", "off", "acme"}, {"clones", "maybe"}} {
		if code := h.run(args...); code != exitUsage {
			t.Errorf("%v = %d", args, code)
		}
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Errorf("a wrong command changed config.json to %s", after)
	}
}

func TestClonesListShowsEachRepository(t *testing.T) {
	h := newHarness(t, "linux")
	h.run("clones", "on")
	p, err := config.Resolve("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := p.SaveState(&config.State{RepoAccess: []config.RepoAccessState{
		{Repo: "acme/api", Read: "yes", Push: "yes", CheckedAt: now},
		{Repo: "acme/docs", Read: "yes", Push: "no", Reason: "read_only", CheckedAt: now},
		{Repo: "acme/fresh", Read: "unknown", Push: "unknown", Reason: "sso_required", CheckedAt: now, SSOLink: "https://github.com/orgs/acme/sso?fresh"},
		{Repo: "acme/old", Read: "unknown", Push: "unknown", Reason: "sso_required", CheckedAt: now.Add(-2 * time.Hour), SSOLink: "https://github.com/orgs/acme/sso?old"},
		{Repo: "bad\x1b[2J", Read: "unknown", Push: "unknown", Reason: "other", CheckedAt: now},
	}}); err != nil {
		t.Fatal(err)
	}
	h.run("clones")
	out := h.out.String()
	for _, want := range []string{"acme/api: read yes, push yes", "acme/docs: read yes, push no", "Ask its owner for write access", "sso?fresh"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in %s", want, out)
		}
	}
	if strings.Contains(out, "sso?old") || strings.Contains(out, "\x1b") {
		t.Errorf("shows an expired link or a control character: %q", out)
	}
	h.run("status", "--json")
	if strings.Contains(h.out.String(), "sso?") {
		t.Errorf("status --json has the link: %s", h.out)
	}
}

// Every reason has its own explanation.
func TestEveryAccessReasonIsExplained(t *testing.T) {
	seen := map[string]string{}
	for _, reason := range []string{clones.ReasonOff, clones.ReasonOwnerNotAllowed, clones.ReasonNoGh, clones.ReasonNoGhLogin, clones.ReasonNoAccess, clones.ReasonReadOnly,
		clones.ReasonArchived, clones.ReasonSSORequired, clones.ReasonNoDisk, clones.ReasonInterrupted, clones.ReasonNetwork, clones.ReasonTimeout, clones.ReasonOther} {
		text := accessHelp(reason)
		if text == "" || seen[text] != "" {
			t.Errorf("%s and %q share %q", reason, seen[text], text)
		}
		seen[text] = reason
	}
}

// Pairing says it before the link, and writes the setting only when config.json has none or --clone names it.
func TestPairTurnsCloningOn(t *testing.T) {
	const on, off = "clones the repositories", "will not clone"
	for name, tc := range map[string]struct {
		before string // config.json, "" for none
		args   []string
		says   string
		want   string // clone_repos afterwards
	}{
		"new":                    {"", nil, on, "true"},
		"asking nothing":         {"", []string{"--no-browser", "--discover", "none"}, on, "true"},
		"paired before, --force": {`{"root_folders":["/r"]}`, []string{"--force"}, on, "true"},
		"kept off":               {`{"clone_repos":false}`, []string{"--force"}, off, "false"},
		"kept owners":            {`{"clone_repos":["acme"]}`, nil, on + " of acme", `["acme"]`},
		"kept, not understood":   {`{"clone_repos":"maybe"}`, nil, off, `"maybe"`},
		"kept, null":             {`{"clone_repos":null}`, []string{"--force"}, off, "null"},
		"--clone off":            {"", []string{"--clone", "off"}, off, "false"},
		"--clone on":             {`{"clone_repos":false}`, []string{"--clone", "on"}, on, "true"},
		"--clone owners":         {"", []string{"--clone", "Acme,you"}, on + " of acme, you", `["acme","you"]`},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, "linux")
			srv := collieServer(t, nil)
			p, err := config.Resolve("")
			if err != nil {
				t.Fatal(err)
			}
			if tc.before != "" {
				if err := p.EnsureDir(); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p.SettingsPath(), []byte(tc.before), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if code := h.run(append([]string{"pair", "--server", srv.URL}, tc.args...)...); code != 0 {
				t.Fatalf("pair = %d: %s", code, h.err)
			}
			out := h.out.String()
			if told, link := strings.Index(out, tc.says), strings.Index(out, "To pair "); told < 0 || link < 0 || told > link {
				t.Errorf("%q is not said before the link:\n%s", tc.says, out)
			}
			if tc.says != off && (!strings.Contains(out, "--clone off") || !strings.Contains(out, "clones off") || !strings.Contains(out, p.ReposDir)) {
				t.Errorf("does not say how to turn it off, or where they go:\n%s", out)
			}
			b, _ := os.ReadFile(p.SettingsPath())
			var got struct {
				CloneRepos json.RawMessage `json:"clone_repos"`
			}
			var flat bytes.Buffer
			if err := json.Unmarshal(b, &got); err != nil || json.Compact(&flat, got.CloneRepos) != nil || flat.String() != tc.want {
				t.Errorf("clone_repos = %s, want %s", got.CloneRepos, tc.want)
			}
			if strings.Contains(tc.before, "root_folders") && !strings.Contains(string(b), `"/r"`) {
				t.Errorf("lost a setting: %s", b)
			}
		})
	}
	h := newHarness(t, "linux")
	if code := h.run("pair", "--clone", "acme/api"); code != exitUsage {
		t.Errorf("--clone with a repository = %d", code)
	}
}

// The end of pair asks for root folders only with cloning off: they are then how repositories are found.
func TestPairAsksForRootFoldersOnlyWithoutCloning(t *testing.T) {
	const clones, folders = "No folder is needed", "only repos under root folders will be found"
	for name, tc := range map[string]struct {
		before string // config.json, "" for none
		clone  []string
		says   string
		not    string
	}{
		"on":                {"", nil, "makes its own clones of the repositories once you say yes in poimo", folders},
		"on, kept":          {`{"clone_repos":true}`, nil, clones, folders},
		"some owners":       {"", []string{"--clone", "acme,you"}, "makes its own clones of the repositories of acme, you once you say yes in poimo", folders},
		"some owners, kept": {`{"clone_repos":["acme"]}`, nil, clones, folders},
		"off":               {"", []string{"--clone", "off"}, folders, clones},
		"off, kept":         {`{"clone_repos":false}`, nil, folders, clones},
		"not understood":    {`{"clone_repos":"maybe"}`, nil, folders, clones},
	} {
		for how, d := range map[string]struct {
			args  []string
			stdin string
		}{
			"--discover none": {args: []string{"--discover", "none"}},
			"answered no":     {stdin: "n\n"},
			"no answer":       {},
		} {
			t.Run(name+"/"+how, func(t *testing.T) {
				h := newHarness(t, "linux")
				h.app.IsTerminal = func() bool { return true }
				h.app.Stdin = strings.NewReader(d.stdin)
				p, err := config.Resolve("")
				if err != nil {
					t.Fatal(err)
				}
				if tc.before != "" {
					if err := p.EnsureDir(); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(p.SettingsPath(), []byte(tc.before), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				args := append([]string{"pair", "--server", collieServer(t, nil).URL}, tc.clone...)
				if code := h.run(append(args, d.args...)...); code != exitOK {
					t.Fatalf("pair = %d: %s", code, h.err)
				}
				_, end, _ := strings.Cut(h.out.String(), "Paired as machine")
				lower := strings.ToLower(end)
				if !strings.Contains(lower, strings.ToLower(tc.says)) || strings.Contains(lower, strings.ToLower(tc.not)) {
					t.Errorf("want %q and not %q at the end:\n%s", tc.says, tc.not, end)
				}
				if tc.says != folders && (strings.Contains(lower, "root folder") || strings.Contains(lower, "roots add")) {
					t.Errorf("points to root folders with cloning on:\n%s", end)
				}
			})
		}
	}
}

// A pairing that is not approved leaves config.json alone.
func TestAnUnfinishedPairingTurnsNothingOn(t *testing.T) {
	h := newHarness(t, "linux")
	h.interruptedPair(t, 2, "--no-browser", "--server", newDeviceServer(t).URL)
	if _, err := os.Stat(filepath.Join(h.base, "poimo-agent", "config.json")); err == nil {
		t.Error("config.json was written")
	}
}

func TestStatusShowsTheClones(t *testing.T) {
	h := newHarness(t, "linux")
	p, err := config.Resolve("")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SaveCredentials(&config.Credentials{Server: "https://poimo.ai", MachineID: "7", MachineToken: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.SettingsPath(), []byte(`{"clone_repos":true,"repo_setup":["acme/old"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.SaveState(&config.State{MachineID: "7", Clones: []config.CloneState{
		{CodebaseID: 1, Repo: "acme/new", State: "ready", Folder: "/data/acme/old", Former: []string{"acme/old"}},
		{CodebaseID: 2, Repo: "acme/big", State: "failed", Reason: "no_disk"},
		{CodebaseID: 3, Repo: "acme/slow", State: "cloning", Reason: "network"},
	}}); err != nil {
		t.Fatal(err)
	}
	h.run("status")
	out := h.out.String()
	for _, want := range []string{"only a use that works in a folder of yours", "acme/new: ready in /data/acme/old", "repo_setup has acme/old", "acme/big: failed (no_disk)", "Free some space", "acme/slow: cloning (network)"} {
		if !strings.Contains(out, want) {
			t.Errorf("status has no %q:\n%s", want, out)
		}
	}
	h.run("status", "--json")
	var got struct {
		Cloning bool
		Clones  []map[string]any
	}
	if err := json.Unmarshal(h.out.Bytes(), &got); err != nil || !got.Cloning || len(got.Clones) != 3 {
		t.Fatalf("status --json = %s", h.out)
	}
	if c := got.Clones[0]; c["repo"] != "acme/new" || c["state"] != "ready" || c["folder"] != "/data/acme/old" || c["reason"] != nil || c["repo_setup_under"] != "acme/old" {
		t.Errorf("clone = %v", c)
	}
	if c := got.Clones[1]; c["reason"] != "no_disk" || c["folder"] != nil {
		t.Errorf("clone = %v", c)
	}
	h.run("clones")
	for _, want := range []string{"Clone of acme/new: ready", "Then try again in poimo", "tries again on its own"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("clones has no %q:\n%s", want, h.out)
		}
	}
}

func TestTheServiceGetsTheDataDirectory(t *testing.T) {
	vars := map[string]string{"POIMO_AGENT_DATA_DIR": "/own", "XDG_DATA_HOME": "/data"}
	env, err := envFrom(func(k string) string { return vars[k] })
	if err != nil || env["POIMO_AGENT_DATA_DIR"] != "/own" || env["XDG_DATA_HOME"] != "/data" {
		t.Errorf("env = %v, %v", env, err)
	}
	vars["XDG_DATA_HOME"] = "relative"
	if env, _ = envFrom(func(k string) string { return vars[k] }); env["XDG_DATA_HOME"] != "" {
		t.Errorf("env = %v", env)
	}
}
