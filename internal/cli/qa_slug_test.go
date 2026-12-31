package cli

import (
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/config"
)

// pairedWith pairs the harness's machine and saves the bindings its agent last served.
func pairedWith(t *testing.T, bindings ...config.BindingState) config.Profile {
	t.Helper()
	p, err := config.Resolve("")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SaveCredentials(&config.Credentials{Server: "https://poimo.test", MachineID: "42", MachineToken: "machine-secret", Name: "ana-mbp"}); err != nil {
		t.Fatal(err)
	}
	if err := p.SaveState(&config.State{MachineID: "42", Bindings: bindings}); err != nil {
		t.Fatal(err)
	}
	return p
}

// qaSet stores an account with the password on stdin, which it must do whatever it warns about, and returns what it said
// on stderr. Nothing it prints may have the account.
func (h *harness) qaSet(t *testing.T, p config.Profile, project, codebase string) string {
	t.Helper()
	h.app.Stdin = strings.NewReader(qaPass + "\n")
	args := []string{"qa", "set", "--project", project, "--url", "https://shop.example.com", "--user", qaUser}
	if codebase != "" {
		args = append(args, "--codebase", codebase)
	}
	if code := h.run(args...); code != exitOK {
		t.Fatalf("qa set %s/%s = %d: %s", project, codebase, code, h.err)
	}
	h.wantNoAccount(t, "qa set", h.out.String()+h.err.String())
	all, err := p.LoadQAAccounts()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range all {
		if q.Project == project && q.Codebase == codebase && q.Password == qaPass {
			return h.err.String()
		}
	}
	t.Fatalf("the account of %s/%s was not saved", project, codebase)
	return ""
}

func TestQASetWarnsWhenNoQAUseMatches(t *testing.T) {
	uses := []config.BindingState{
		{RunnerID: 1, Project: "harvest-market", Purpose: "qa-browser"},
		{RunnerID: 2, Project: "bakery", Codebase: "web", Purpose: "qa-browser"},
		{RunnerID: 3, Project: "only-code", Codebase: "api", Purpose: "code"},
	}
	for _, c := range []struct {
		name, project, codebase string
		warns                   bool
	}{
		{"the display name", "Harvest Market", "", true},
		{"the slug in another case", "Harvest-Market", "", true},
		{"a project this machine only codes for", "only-code", "", true},
		{"another codebase than the use's", "bakery", "api", true},
		{"the slug", "harvest-market", "", false},
		{"a codebase of a whole-project use", "harvest-market", "web", false},
		{"the use's codebase", "bakery", "web", false},
		{"the whole project of a codebase's use", "bakery", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, "linux")
			said := h.qaSet(t, pairedWith(t, uses...), c.project, c.codebase)
			if !c.warns {
				if said != "" {
					t.Errorf("it warned:\n%s", said)
				}
				return
			}
			for _, want := range []string{"warning", c.project, c.codebase, "harvest-market (whole project)", "bakery/web", "slug"} {
				if !strings.Contains(said, want) {
					t.Errorf("the warning lacks %q:\n%s", want, said)
				}
			}
			if c.project != "only-code" && strings.Contains(said, "only-code") {
				t.Errorf("the warning names a use that is not for QA:\n%s", said)
			}
		})
	}
}

func TestQASetSaysWhenItCannotCompare(t *testing.T) {
	const cannot = "could not be compared"
	t.Run("not paired", func(t *testing.T) {
		h := newHarness(t, "linux")
		p, _ := config.Resolve("")
		if said := h.qaSet(t, p, "shop", ""); !strings.Contains(said, cannot) {
			t.Errorf("said:\n%s", said)
		}
	})
	t.Run("no QA use", func(t *testing.T) {
		h := newHarness(t, "linux")
		p := pairedWith(t, config.BindingState{RunnerID: 1, Project: "shop", Codebase: "web", Purpose: "code"})
		if said := h.qaSet(t, p, "shop", ""); !strings.Contains(said, cannot) {
			t.Errorf("said:\n%s", said)
		}
	})
	t.Run("the uses of an older pairing", func(t *testing.T) {
		h := newHarness(t, "linux")
		p := pairedWith(t)
		if err := p.SaveState(&config.State{MachineID: "41", Bindings: []config.BindingState{{RunnerID: 1, Project: "old", Purpose: "qa-browser"}}}); err != nil {
			t.Fatal(err)
		}
		if said := h.qaSet(t, p, "shop", ""); !strings.Contains(said, cannot) || strings.Contains(said, "old") {
			t.Errorf("said:\n%s", said)
		}
	})
}

func TestQAHelpAsksForTheSlug(t *testing.T) {
	h := newHarness(t, "linux")
	for _, args := range [][]string{{"help"}, {"qa", "set", "--help"}, {"qa", "remove", "--help"}, {"qa", "set"}, {"qa", "list"}} {
		h.run(args...)
		said := h.out.String() + h.err.String()
		if !strings.Contains(strings.ToLower(said), "slug") || strings.Contains(said, "--project NAME") || strings.Contains(said, "project's name") {
			t.Errorf("%v does not ask for the slug:\n%s", args, said)
		}
	}
}
