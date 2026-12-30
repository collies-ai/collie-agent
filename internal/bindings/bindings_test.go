package bindings

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

func realDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestFolderOutsideRootsIsRefusedEvenIfCollieSendsIt(t *testing.T) {
	root := realDir(t)
	outside := realDir(t)
	inside := filepath.Join(root, "collie")
	_ = os.MkdirAll(inside, 0o755)
	// A symlink inside the root that points outside it must not let the agent out.
	escape := filepath.Join(root, "escape")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	server := []machine.Binding{
		{RunnerID: 1, Project: "collies", Codebase: "collie", Folder: inside, MaxConcurrency: 2},
		{RunnerID: 2, Project: "collies", Codebase: "other", Folder: outside},
		{RunnerID: 3, Project: "collies", Codebase: "etc", Folder: "/etc"},
		{RunnerID: 4, Project: "collies", Codebase: "esc", Folder: escape},
		{RunnerID: 5, Project: "collies", Codebase: "dots", Folder: filepath.Join(root, "collie", "..", "..")},
		{RunnerID: 6, Project: "collies", Codebase: "rel", Folder: "collie"},
		{RunnerID: 7, Project: "collies", Codebase: "missing", Folder: filepath.Join(root, "missing")},
		{RunnerID: 8, Project: "collies", Codebase: "empty", Folder: ""},
	}
	got := Resolve(server, &config.Settings{RootFolders: []string{root}}, roots(root))
	if !got[0].Usable() || got[0].Folder != inside || got[0].MaxConcurrency != 2 {
		t.Errorf("binding inside the root: %+v", got[0])
	}
	for _, b := range got[1:] {
		if b.Usable() {
			t.Errorf("binding %d (%s) was accepted", b.RunnerID, b.Folder)
		}
	}
}

func TestNoRootsRefusesEverything(t *testing.T) {
	dir := realDir(t)
	got := Resolve([]machine.Binding{{RunnerID: 1, Folder: dir}}, &config.Settings{}, Allowed{})
	if got[0].Usable() || got[0].Refused != ErrNoRoots.Error() {
		t.Errorf("got %+v", got[0])
	}
}

func TestRootItselfAndSiblingPrefix(t *testing.T) {
	parent := realDir(t)
	root := filepath.Join(parent, "code")
	sibling := filepath.Join(parent, "code-other") // shares the "code" prefix but is outside
	_ = os.MkdirAll(root, 0o755)
	_ = os.MkdirAll(sibling, 0o755)
	if _, err := Within(root, roots(root)); err != nil {
		t.Errorf("the root itself: %v", err)
	}
	if _, err := Within(sibling, roots(root)); err == nil {
		t.Error("a sibling with the root as name prefix was accepted")
	}
}

func TestPinnedBindingsOverrideCollie(t *testing.T) {
	root := realDir(t)
	collieDir := filepath.Join(root, "collie")
	localDir := filepath.Join(root, "collie-local")
	agentDir := filepath.Join(root, "agent")
	for _, d := range []string{collieDir, localDir, agentDir} {
		_ = os.MkdirAll(d, 0o755)
	}
	server := []machine.Binding{
		{RunnerID: 1, Project: "collies", Codebase: "collie", Purpose: "code", Folder: collieDir,
			Agents: map[string]string{"code": "claude"}, PermissionMode: "default", MaxConcurrency: 1},
		{RunnerID: 2, Project: "collies", Codebase: "poimo-agent", Purpose: "code", Folder: agentDir,
			Agents: map[string]string{"code": "claude"}, MaxConcurrency: 1},
		{RunnerID: 3, Project: "collies", Codebase: "starter", Purpose: "code", Folder: "/somewhere/else"},
	}
	s := &config.Settings{
		RootFolders: []string{root},
		Bindings: []config.PinnedBinding{
			// by project + codebase: another folder, codex for code, more concurrency, a stricter mode
			{Project: "collies", Codebase: "collie", Folder: localDir, Agents: map[string]config.AgentPin{"code": {"codex"}}, PermissionMode: "plan", MaxConcurrency: 3},
			// by runner id: turned off on this machine
			{RunnerID: 2, Disabled: true},
			// a pin can also fix a folder collie got wrong
			{RunnerID: 3, Folder: agentDir},
			// a pin for a binding collie does not send is ignored
			{Project: "collies", Codebase: "ghost", Folder: agentDir},
		},
	}
	got := Resolve(server, s, roots(root))
	if len(got) != 3 {
		t.Fatalf("got %d bindings", len(got))
	}
	b := got[0]
	if !b.Pinned || !b.Usable() || b.Folder != localDir || b.Agents["code"] != "codex" || b.PermissionMode != "plan" || b.MaxConcurrency != 3 {
		t.Errorf("pinned by project+codebase: %+v", b)
	}
	if server[0].Agents["code"] != "claude" {
		t.Error("Resolve changed collie's binding in place")
	}
	if fmt.Sprint(b.AgentPins) != "map[code:[codex]]" {
		t.Errorf("agent pins = %v", b.AgentPins)
	}
	if got[1].Usable() || got[1].Refused != "disabled in the local config" {
		t.Errorf("disabled pin: %+v", got[1])
	}
	if !got[2].Usable() || got[2].Folder != agentDir {
		t.Errorf("folder pin: %+v", got[2])
	}
}

func TestPinnedFolderMustStillBeInsideRoots(t *testing.T) {
	root := realDir(t)
	outside := realDir(t)
	got := Resolve(
		[]machine.Binding{{RunnerID: 1, Project: "p", Codebase: "c", Folder: root}},
		&config.Settings{RootFolders: []string{root}, Bindings: []config.PinnedBinding{{RunnerID: 1, Folder: outside}}},
		roots(root),
	)
	if got[0].Usable() {
		t.Error("a pin moved the binding outside the root folders")
	}
}

func TestARootRedirectedDuringTheCheckDoesNotMoveTheBoundary(t *testing.T) {
	root := realDir(t)
	outside := realDir(t)
	escaped := filepath.Join(outside, "collie")
	_ = os.MkdirAll(escaped, 0o755)
	pinned := PinRoots(roots(root))

	// The binding folder already resolves outside (e.g. swapped earlier); the root itself is redirected right after
	// its redirect check, so a second resolution of the root would land in the outside tree.
	orig := evalSymlinks
	defer func() { evalSymlinks = orig }()
	rootCalls := 0
	evalSymlinks = func(p string) (string, error) {
		if p == root {
			rootCalls++
			if rootCalls > 1 {
				return outside, nil
			}
		}
		return orig(p)
	}
	if got, err := WithinPinned(escaped, pinned); err == nil {
		t.Fatalf("WithinPinned accepted %s after the root was redirected mid-check", got)
	}
	if rootCalls != 1 {
		t.Errorf("the root was resolved %d times during one check, want 1", rootCalls)
	}
}

func TestTheMachinesPermissionModeOverridesCollieAndAPinOverridesIt(t *testing.T) {
	root := realDir(t)
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	_ = os.MkdirAll(a, 0o755)
	_ = os.MkdirAll(b, 0o755)
	server := []machine.Binding{
		{RunnerID: 1, Project: "p", Codebase: "a", Folder: a, PermissionMode: "auto"},
		{RunnerID: 2, Project: "p", Codebase: "b", Folder: b, PermissionMode: "full"},
	}

	got := Resolve(server, &config.Settings{RootFolders: []string{root}}, roots(root))
	if got[0].PermissionMode != "auto" || got[0].PermissionFrom != "collie" || got[1].PermissionMode != "auto" {
		t.Errorf("without local settings: %+v", got)
	}

	s := &config.Settings{RootFolders: []string{root}, PermissionMode: "plan",
		Bindings: []config.PinnedBinding{{RunnerID: 2, PermissionMode: "auto"}}}
	got = Resolve(server, s, roots(root))
	if got[0].PermissionMode != "plan" || got[0].PermissionFrom != "machine" {
		t.Errorf("the machine's mode did not override collie's: %+v", got[0])
	}
	if got[1].PermissionMode != "auto" || got[1].PermissionFrom != "pin" {
		t.Errorf("the pin did not override the machine's mode: %+v", got[1])
	}
}

// Nothing collie sends gives full, with or without a pin that sets no mode; plan stays plan.
func TestCollieCannotAskForFull(t *testing.T) {
	root := realDir(t)
	pins := map[string][]config.PinnedBinding{
		"no pin":              nil,
		"a pin with no mode":  {{RunnerID: 1, MaxConcurrency: 3}},
		"a pin on another":    {{RunnerID: 2, PermissionMode: "full"}},
		"a pin on its folder": {{RunnerID: 1, Folder: root}},
	}
	for sent, want := range map[string]string{"auto": "auto", "plan": "plan", "full": "auto", "Full": "auto", " full": "auto", "FULL": "auto",
		"": "auto", "bypassPermissions": "auto", "danger-full-access": "auto", "Plan": "auto"} {
		for name, pin := range pins {
			b := Resolve([]machine.Binding{{RunnerID: 1, Project: "p", Codebase: "a", Folder: root, PermissionMode: sent}},
				&config.Settings{RootFolders: []string{root}, Bindings: pin}, roots(root))[0]
			if b.PermissionMode != want || b.PermissionFrom != FromCollie || !b.Usable() || b.FullLowered != (sent == "full") {
				t.Errorf("%q with %s = %+v, want %s from collie, usable", sent, name, b, want)
			}
		}
	}
}

func TestOnlyTheLocalConfigGivesFull(t *testing.T) {
	root := realDir(t)
	var server []machine.Binding
	for id, sent := range []string{"auto", "full", "plan"} {
		server = append(server, machine.Binding{RunnerID: int64(id + 1), Project: "p", Codebase: "a", Folder: root, PermissionMode: sent})
	}
	for _, b := range Resolve(server, &config.Settings{RootFolders: []string{root}, PermissionMode: "full"}, roots(root)) {
		if b.PermissionMode != "full" || b.PermissionFrom != FromMachine || b.FullLowered {
			t.Errorf("machine-wide full: %+v", b)
		}
	}
	got := Resolve(server, &config.Settings{RootFolders: []string{root}, Bindings: []config.PinnedBinding{{RunnerID: 2, PermissionMode: "full"}}}, roots(root))
	if modes := fmt.Sprint(PermissionModes(got)); modes != "[{1 auto collie} {2 full pin} {3 plan collie}]" || got[1].FullLowered {
		t.Errorf("full in a pin: %s, %+v", modes, got[1])
	}
}

func TestPermissionModesLeavesOutWhatHasNoMode(t *testing.T) {
	root := realDir(t)
	server := []machine.Binding{
		{RunnerID: 1, Purpose: "code", Folder: root},
		{RunnerID: 2, Purpose: CoordinatorPurpose},
		{RunnerID: 3, Purpose: LoopPurpose},
		{RunnerID: 4, Purpose: "code", Folder: "/not/allowed"},
	}
	s := &config.Settings{RootFolders: []string{root}, PermissionMode: "full"}
	if got := fmt.Sprint(PermissionModes(Resolve(server, s, roots(root)))); got != "[{1 full machine}]" {
		t.Errorf("PermissionModes = %s", got)
	}
	if got := PermissionModes(nil); got == nil || len(got) != 0 {
		t.Errorf("no bindings: %#v, want []", got)
	}
}

func TestSavedMode(t *testing.T) {
	for _, c := range []struct{ mode, from, want string }{
		{"full", FromMachine, "full"}, {"full", FromPin, "full"}, {"full", FromCollie, "auto"}, {"full", "", "auto"}, {"full", "x", "auto"},
		{"plan", "", "plan"}, {"plan", FromPin, "plan"}, {"auto", "", "auto"}, {"", "", "auto"}, {"Full", FromPin, "auto"},
	} {
		if got := SavedMode(c.mode, c.from); got != c.want {
			t.Errorf("SavedMode(%q, %q) = %q, want %q", c.mode, c.from, got, c.want)
		}
	}
}

func roots(r ...string) Allowed { return Allowed{Roots: r} }

func TestExactFolderIsAllowedButNotItsChildren(t *testing.T) {
	repo := realDir(t)
	child := filepath.Join(repo, "sub")
	_ = os.MkdirAll(child, 0o755)
	link := filepath.Join(realDir(t), "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	allowed := Allowed{Exact: []string{repo}}
	for _, ok := range []string{repo, link} {
		if got, err := Within(ok, allowed); err != nil || got != repo {
			t.Errorf("Within(%s) = %q, %v; want %s", ok, got, err, repo)
		}
	}
	if _, err := Within(child, allowed); err == nil {
		t.Error("a child of an exact folder was allowed")
	}
	if _, err := Within(filepath.Dir(repo), allowed); err == nil {
		t.Error("the parent of an exact folder was allowed")
	}
	got := Resolve([]machine.Binding{{RunnerID: 1, Folder: repo}, {RunnerID: 2, Folder: child}}, &config.Settings{}, allowed)
	if !got[0].Usable() || got[1].Usable() {
		t.Errorf("Resolve = %+v", got)
	}
	pinned := PinRoots(allowed)
	if _, err := WithinPinned(repo, pinned); err != nil {
		t.Errorf("WithinPinned(exact) = %v", err)
	}
	if _, err := WithinPinned(child, pinned); err == nil {
		t.Error("WithinPinned allowed a child of an exact folder")
	}
}

func TestWithoutExactFoldersOnlyRootsAreAllowed(t *testing.T) {
	root, repo := realDir(t), realDir(t)
	if _, err := Within(repo, roots(root)); err == nil {
		t.Error("a folder outside the roots was allowed with no exact folders")
	}
	if _, err := Within(repo, Allowed{Roots: []string{root}, Exact: []string{repo}}); err != nil {
		t.Errorf("exact folder next to roots: %v", err)
	}
}

func TestASwappedExactFolderIsRefused(t *testing.T) {
	parent := realDir(t)
	repo := filepath.Join(parent, "repo") // canonical, as discovery hands it over
	evil := filepath.Join(parent, "evil")
	_ = os.MkdirAll(repo, 0o755)
	_ = os.MkdirAll(evil, 0o755)
	swap := func() {
		t.Helper()
		_ = os.RemoveAll(repo)
		if err := os.Symlink(evil, repo); err != nil {
			t.Fatal(err)
		}
	}
	allowed := Allowed{Exact: []string{repo}}

	// Swapped after the sync: the pinned folder no longer resolves where it did.
	pinned := PinRoots(allowed)
	swap()
	for _, f := range []string{repo, evil} {
		if got, err := WithinPinned(f, pinned); err == nil {
			t.Errorf("WithinPinned accepted %s after the swap: %s", f, got)
		}
	}
	// Swapped before a later sync: the exact folder is not followed to its new target.
	for _, f := range []string{repo, evil} {
		if got, err := Within(f, allowed); err == nil {
			t.Errorf("Within accepted %s: %s", f, got)
		}
	}
	if p := PinRoots(allowed); len(p.Exact) != 0 {
		t.Errorf("a swapped exact folder was pinned: %+v", p.Exact)
	}
}

// A coordinator binding is project-level: collie sends it with no codebase and no folder, and it is served even with
// no root folders. A folder (from collie or a pin) is dropped: its sessions never run in a repo.
func TestACoordinatorBindingNeedsNoFolder(t *testing.T) {
	server := []machine.Binding{
		{RunnerID: 1, Project: "collies", Purpose: "coordinator", Agents: map[string]string{"coordinator": "claude"}},
		{RunnerID: 2, Project: "collies", Purpose: "coordinator", Folder: "/etc"},
		{RunnerID: 3, Project: "collies", Codebase: "collie", Purpose: "code"},
	}
	s := &config.Settings{Bindings: []config.PinnedBinding{{RunnerID: 1, Folder: "/etc"}}}
	got := Resolve(server, s, Allowed{})
	for _, b := range got[:2] {
		if !b.Usable() || b.Folder != "" || b.MaxConcurrency != 1 {
			t.Errorf("coordinator binding %d: %+v", b.RunnerID, b)
		}
	}
	if got[2].Usable() {
		t.Errorf("a code binding with no folder was accepted: %+v", got[2])
	}
}

func TestACoordinatorPinCanStillDisableIt(t *testing.T) {
	server := []machine.Binding{{RunnerID: 1, Project: "collies", Purpose: "coordinator"}}
	s := &config.Settings{Bindings: []config.PinnedBinding{{RunnerID: 1, Disabled: true}}}
	if got := Resolve(server, s, Allowed{}); got[0].Usable() {
		t.Errorf("a disabled coordinator binding is usable: %+v", got[0])
	}
}

// A loop binding (collie's goal #182) is project-level like the coordinator's: no codebase, no folder, served with no
// root folders, and a folder from collie or a pin is dropped.
func TestALoopBindingNeedsNoFolder(t *testing.T) {
	server := []machine.Binding{
		{RunnerID: 1, Project: "collies", Purpose: "loop", Agents: map[string]string{"loop": "claude"}},
		{RunnerID: 2, Project: "collies", Purpose: "loop", Folder: "/etc"},
	}
	s := &config.Settings{Bindings: []config.PinnedBinding{{RunnerID: 1, Folder: "/etc"}}}
	for _, b := range Resolve(server, s, Allowed{}) {
		if !b.Usable() || b.Folder != "" || b.MaxConcurrency != 1 {
			t.Errorf("loop binding %d: %+v", b.RunnerID, b)
		}
	}
}

// A QA binding, of one codebase or of the whole project, has no folder, and neither the server nor a pin gives it one or
// a permission mode.
func TestAQABindingIgnoresAFolderAndAMode(t *testing.T) {
	server := []machine.Binding{
		{RunnerID: 1, Project: "shop", Codebase: "web", Purpose: "qa-browser", Folder: "/etc", PermissionMode: "full", Agents: map[string]string{"qa-browser": "claude"}},
		{RunnerID: 2, Project: "shop", Purpose: "qa-browser", MaxConcurrency: 3},
	}
	s := &config.Settings{PermissionMode: "full", Bindings: []config.PinnedBinding{
		{RunnerID: 2, Folder: "/etc", PermissionMode: "full"},
		{Project: "shop", Codebase: "web", Folder: "/etc", PermissionMode: "full"}}}
	got := Resolve(server, s, Allowed{})
	for _, b := range got {
		if !b.Usable() || b.Folder != "" || b.PermissionMode != "auto" || b.PermissionFrom != FromCollie || b.FullLowered {
			t.Errorf("QA binding %d: %+v", b.RunnerID, b)
		}
	}
	if got[0].MaxConcurrency != 1 || got[1].MaxConcurrency != 3 {
		t.Errorf("max_concurrency = %d and %d", got[0].MaxConcurrency, got[1].MaxConcurrency)
	}
	if modes := PermissionModes(got); len(modes) != 0 {
		t.Errorf("the heartbeat reports modes %+v", modes)
	}
}

func TestRepolessPurposes(t *testing.T) {
	for purpose, want := range map[string]bool{"coordinator": true, "loop": true, "code": false, "": false, "research": false, "reviewer": false, "ops": false, "qa-browser": true} {
		if got := RepolessPurpose(purpose); got != want {
			t.Errorf("RepolessPurpose(%q) = %v, want %v", purpose, got, want)
		}
	}
}

func TestRepolessDispatch(t *testing.T) {
	cases := []struct {
		purpose, workspace string
		repoless, loop     bool
		poimoOnly          bool
	}{
		{"coordinator", "", true, false, true},
		{"loop", "", true, false, true},
		{"loop", "repoless", true, false, true},
		{"loop", "unknown", true, false, true},
		{"loop", "codebase", false, true, false},
		{"code", "", false, false, false},
		{"code", "codebase", false, false, false},
		{"reviewer", "", false, false, false},
		{"qa-browser", "", true, false, false},
	}
	for _, c := range cases {
		if got := RepolessDispatch(c.purpose, c.workspace); got != c.repoless {
			t.Errorf("RepolessDispatch(%q, %q) = %v", c.purpose, c.workspace, got)
		}
		if got := PoimoToolsOnly(c.purpose, c.workspace); got != c.poimoOnly {
			t.Errorf("PoimoToolsOnly(%q, %q) = %v", c.purpose, c.workspace, got)
		}
		if got := CodebaseLoop(c.purpose, c.workspace); got != c.loop {
			t.Errorf("CodebaseLoop(%q, %q) = %v", c.purpose, c.workspace, got)
		}
	}
}

// An ops binding is one per codebase × environment: a pin naming an environment matches only that binding, and a pin
// without one matches any.
func TestAPinWithAnEnvironmentMatchesOnlyThatOpsBinding(t *testing.T) {
	root := realDir(t)
	prod, staging := filepath.Join(root, "prod"), filepath.Join(root, "staging")
	for _, d := range []string{prod, staging} {
		_ = os.MkdirAll(d, 0o755)
	}
	server := []machine.Binding{
		{RunnerID: 1, Project: "collies", Codebase: "collie", Purpose: "ops", Environment: "production", Folder: root,
			Agents: map[string]string{"ops": "claude"}},
		{RunnerID: 2, Project: "collies", Codebase: "collie", Purpose: "ops", Environment: "staging", Folder: root,
			Agents: map[string]string{"ops": "claude"}},
		{RunnerID: 3, Project: "collies", Codebase: "collie", Purpose: "code", Folder: root,
			Agents: map[string]string{"code": "claude"}},
	}
	s := &config.Settings{RootFolders: []string{root}, Bindings: []config.PinnedBinding{
		{Project: "collies", Codebase: "collie", Purpose: "ops", Environment: "production", Folder: prod},
		{Project: "collies", Codebase: "collie", Purpose: "ops", Folder: staging},
	}}
	got := Resolve(server, s, roots(root))
	if got[0].Folder != prod || got[0].Environment != "production" {
		t.Errorf("production binding: %+v", got[0])
	}
	if got[1].Folder != staging || got[1].Environment != "staging" {
		t.Errorf("staging binding (pin without an environment): %+v", got[1])
	}
	if got[2].Pinned || got[2].Folder != root {
		t.Errorf("code binding: %+v", got[2])
	}
}

// A pin with a list of agents keeps the list as the allowed set and makes its first one the purpose's agent; an empty
// pin clears the purpose's agent; collie's agent_order is kept as collie sent it.
func TestAgentsPinWithAList(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "collie")
	_ = os.MkdirAll(dir, 0o755)
	server := []machine.Binding{{RunnerID: 1, Project: "collies", Codebase: "collie", Purpose: "code", Folder: dir,
		Agents: map[string]string{"code": "claude"}, AgentOrder: map[string][]string{"code": {"claude", "codex"}}, MaxConcurrency: 1}}
	s := &config.Settings{RootFolders: []string{root}, Bindings: []config.PinnedBinding{
		{RunnerID: 1, Agents: map[string]config.AgentPin{"code": {"codex", "claude"}, "reviewer": {}}}}}
	b := Resolve(server, s, roots(root))[0]
	if b.Agents["code"] != "codex" || fmt.Sprint(b.AgentPins) != "map[code:[codex claude] reviewer:[]]" || fmt.Sprint(b.AgentOrder) != "map[code:[claude codex]]" {
		t.Errorf("binding = %+v", b)
	}
	if a, ok := b.Agents["reviewer"]; !ok || a != "" {
		t.Errorf("an empty pin left reviewer's agent %q (set %v)", a, ok)
	}
	server[0].AgentOrder["code"][0] = "x"
	if b.AgentOrder["code"][0] != "claude" {
		t.Error("Resolve shares collie's agent_order")
	}
}

// The heartbeat's allowed_agents lists each binding × purpose whose pin leaves out an agent collie configured; research
// and loops on a code binding follow the code pin. No pin, or a pin that narrows nothing, lists nothing.
func TestAllowedAgentsReportsNarrowingPins(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "collie")
	_ = os.MkdirAll(dir, 0o755)
	server := []machine.Binding{
		{RunnerID: 1, Project: "collies", Codebase: "collie", Purpose: "code", Folder: dir,
			Agents: map[string]string{"code": "claude", "reviewer": "codex"}, AgentOrder: map[string][]string{"code": {"claude", "codex"}}},
		// an older collie (no agent_order) that already runs the pinned agent: nothing to narrow
		{RunnerID: 2, Project: "collies", Codebase: "agent", Purpose: "code", Folder: dir, Agents: map[string]string{"code": "claude"}},
		{RunnerID: 3, Project: "collies", Codebase: "plugin", Purpose: "code", Folder: dir, Agents: map[string]string{"code": "codex"}},
	}
	if got := AllowedAgents(Resolve(server, &config.Settings{RootFolders: []string{root}}, roots(root))); got == nil || len(got) != 0 {
		t.Errorf("no pins: allowed_agents = %#v, want []", got)
	}
	pin := map[string]config.AgentPin{"code": {"claude"}}
	s := &config.Settings{RootFolders: []string{root}, Bindings: []config.PinnedBinding{
		{RunnerID: 1, Agents: pin}, {RunnerID: 2, Agents: pin}, {RunnerID: 3, Agents: pin}}}
	got := AllowedAgents(Resolve(server, s, roots(root)))
	want := "[{1 code [claude]} {1 loop [claude]} {1 research [claude]} {3 code [claude]} {3 loop [claude]} {3 research [claude]}]"
	if fmt.Sprint(got) != want {
		t.Errorf("allowed_agents = %v\nwant %v", got, want)
	}
}
