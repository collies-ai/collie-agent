package session

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Every known refusal is resumed, whole sessions included: one that ends in … with whatever follows it too.
func TestEveryKnownGrokRefusalIsResumed(t *testing.T) {
	m, api, repo, out, _ := refusedEnv(t, "grok")
	t.Setenv("FAKE_GROK", "refused")
	for i, known := range grokRefusals {
		text, varies := strings.CutSuffix(known, "…")
		if varies {
			text += " made-up reason"
		} else if grokRefused(text + " made-up reason") {
			t.Errorf("%q is matched by its start only", known)
		}
		_ = os.Remove(filepath.Join(out, "ids"))
		t.Setenv("FAKE_REFUSAL", text)
		run(t, m, session(int64(100+i), "grok", repo, "auto"))
		if ids := runsOf(t, out); len(ids) != 2 || api.finished[i] != 0 {
			t.Errorf("%q: runs %v, finished %d, reason %q", text, ids, api.finished[i], api.reasons[i])
		}
	}
}

// Any other text may be a command that could not start: it ends the session, and poimo and the log hear of it.
func TestAnUnknownGrokSpawnErrorIsNotResumed(t *testing.T) {
	m, api, repo, out, log := refusedEnv(t, "grok")
	m.Secrets = []string{"REDACTME-made-up-value"}
	t.Setenv("FAKE_GROK", "refusedalways")
	t.Setenv("FAKE_REFUSAL", "could not spawn bin/setup --api_key=REDACTME-made-up-value: No such file or directory")
	run(t, m, session(7, "grok", repo, "auto"))
	if ids := runsOf(t, out); len(ids) != 1 || api.finished[0] == 0 {
		t.Errorf("runs %v, finished %v", ids, api.finished)
	}
	reason := api.reasons[0]
	if !strings.Contains(reason, "a command that did not run: bin/setup (its arguments are left out)") || strings.Contains(reason, "refuse") ||
		strings.Contains(reason, "api_key") || strings.Contains(reason, "could not spawn") {
		t.Errorf("reason %q", reason)
	}
	if l := log.text(); !strings.Contains(l, "did not run") || !strings.Contains(l, "No such file or directory") || strings.Contains(l, "REDACTME") {
		t.Errorf("log:\n%s", l)
	}
}

func TestCommandPrograms(t *testing.T) {
	// A path longer than any name told to poimo: only the name counts.
	dir := filepath.Join(t.TempDir(), strings.Repeat("long", 40))
	bin, worktree := filepath.Join(dir, "path"), filepath.Join(dir, "worktree")
	for path, mode := range map[string]os.FileMode{
		"path/git": 0o755, "path/npm": 0o755, "path/make": 0o755, "path/curl": 0o755, "path/data": 0o644,
		"worktree/bin/setup": 0o755, "worktree/notes": 0o644, "outside": 0o755,
	} {
		full := filepath.Join(dir, path)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, nil, mode); err != nil {
			t.Fatal(err)
		}
	}
	for command, want := range map[string][]string{
		"git push origin main":                              {"git"},
		"bin/setup --api_key=x":                             {"bin/setup"},
		"./bin/setup x":                                     {"bin/setup"},
		filepath.Join(worktree, "bin/setup") + " x":         {"bin/setup"},
		filepath.Join(bin, "git") + " push":                 {"git"},
		`TOKEN="a b" X=git npm ci`:                          {"npm"},
		"cd web && npm ci || make x; git status":            {"cd", "npm", "make"}, // three at most
		"git log|curl -d @- x":                              {"git", "curl"},
		"git add . && git commit":                           {"git"},
		`git commit -m "fix; curl it && npm run | x"`:       {"git"},
		`git commit -m 'a' "; make"`:                        {"git"},
		`echo hunter2 \; make`:                              {"echo"},
		"hunter2 && git push":                               {"git"},
		"echo $(hunter2; hunter3)":                          {"echo"},
		"git push 2>&1 make":                                {"git"},
		"notes; data; ../outside; bin; " + dir + "/outside": nil, // not executable, a folder, or neither in PATH nor in the worktree
		`git "make`:                                         {"git"},
		"":                                                  nil,
	} {
		if got := commandPrograms(command, worktree, bin); !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", command, got, want)
		}
	}
	if got := (notRun{command: "hunter2"}).name(); !strings.HasPrefix(got, "a shell command") || strings.Contains(got, "hunter2") {
		t.Errorf("a command with no known program is %q", got)
	}
}

// What ends an agy run on a refusal: denied_actions, no answer, and no step started after the refused one.
func TestAgyEndedRefused(t *testing.T) {
	const (
		refusal = `{"event":"step_update","step_update":{"step_index":3,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"git push"},"error":{"type":"TOOL_ERROR","message":"permission check failed for command \"git push\": user denied permission"}}}}`
		failed  = `{"event":"step_update","step_update":{"step_index":3,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"git push"},"error":{"type":"TOOL_ERROR","message":"exit code 1"}}}}`
		next    = `{"event":"step_update","step_update":{"step_index":4,"state":"ACTIVE","step_type":"tool","tool_name":"view_file"}}`
	)
	result := func(response, denied string) string {
		return `{"event":"result","result":{"status":"SUCCESS","response":"` + response + `","denied_actions":[` + denied + `]}}`
	}
	const denied = `{"action":"command","display_name":"Bash"}`
	for name, c := range map[string]struct {
		lines []string
		exit  int
		want  bool
	}{
		"refused":                        {[]string{refusal, result("", denied)}, 0, true},
		"refused, exit 1":                {[]string{refusal, result("", denied)}, 1, false},
		"refused, nothing denied":        {[]string{refusal, result("", "")}, 0, false},
		"refused, then a step":           {[]string{refusal, next, result("", denied)}, 0, false},
		"refused, then text":             {[]string{refusal, result("done", denied)}, 0, false},
		"a step, then refused":           {[]string{next, refusal, next, result("", denied)}, 0, true},
		"no refused step":                {[]string{failed, result("", denied)}, 0, true},
		"no refused step, but an answer": {[]string{failed, result("done", denied)}, 0, false},
		"a command that failed":          {[]string{failed, result("", "")}, 0, false},
	} {
		var o Observed
		for _, l := range c.lines {
			Agy{}.Observe(l, &o)
		}
		if got := (Agy{}).EndedRefused(o, c.exit); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
		o.MCPReached = true
		if why := (Agy{}).EndProblem(o, 0); c.exit == 0 && (why != "") != c.want {
			t.Errorf("%s: problem %q", name, why)
		}
	}
}
