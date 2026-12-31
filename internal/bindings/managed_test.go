package bindings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// A managed use gets its clone and nothing else, unless a pin gives it a folder; and no other use gets into a clone by
// naming its folder.
func TestAManagedUseResolvesOnlyToItsClone(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	clone, _ := filepath.EvalSymlinks(t.TempDir())
	why := ""
	allowed := Allowed{Roots: []string{root}, Own: []string{clone}, Managed: func(machine.Binding) (string, string) {
		if why != "" {
			return "", why
		}
		return clone, ""
	}}
	use := machine.Binding{RunnerID: 1, FolderSource: machine.FolderManaged, Purpose: "code"}
	resolve := func(b machine.Binding, s *config.Settings, a Allowed) Binding {
		return Resolve([]machine.Binding{b}, s, a)[0]
	}

	got := resolve(use, nil, allowed)
	if got.Folder != clone || !got.Usable() || !got.Managed {
		t.Errorf("managed = %+v", got)
	}
	if _, err := WithinPinned(got.Folder, PinRoots(allowed).For(got)); err != nil {
		t.Errorf("at the offer: %v", err)
	}
	why = "no clone yet"
	if got = resolve(use, nil, allowed); got.Folder != "" || got.Refused != why {
		t.Errorf("without a clone = %+v", got)
	}
	if got = resolve(use, nil, Allowed{Roots: []string{root}}); got.Usable() {
		t.Errorf("a poimo-agent that keeps no clones = %+v", got)
	}
	pinned := &config.Settings{Bindings: []config.PinnedBinding{{RunnerID: 1, Folder: root}}}
	if got = resolve(use, pinned, allowed); got.Folder != root || got.Managed || !got.Usable() {
		t.Errorf("pinned = %+v", got)
	}
	// poimo cannot reach a clone, nor a worktree in it, by its path.
	named := machine.Binding{RunnerID: 2, Folder: clone}
	if got = resolve(named, nil, allowed); got.Usable() {
		t.Errorf("a use with the clone's folder = %+v", got)
	}
	if _, err := WithinPinned(clone, PinRoots(allowed).For(Binding{})); err == nil {
		t.Error("a use that is not managed is let into the clone at the offer")
	}
	if _, err := WithinPinned(root, PinRoots(allowed).For(Binding{Managed: true})); err == nil {
		t.Error("a managed use is let into a root folder")
	}
}

// A root folder that contains the clones lets nobody else into them: not by the folder's name, by another way to write
// it, by a link or below it, nor while the clone is not finished.
func TestARootOverTheClonesDoesNotOpenThem(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	store := filepath.Join(root, "Data", "repos")
	clone, tree := filepath.Join(store, "acme", "api"), filepath.Join(store, "acme", "api", ".claude", "worktrees", "s1")
	unfinished, beside := filepath.Join(store, "acme", "new"), filepath.Join(root, "Data", "repos-of-mine")
	for _, dir := range []string{tree, unfinished, beside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(clone, link); err != nil {
		t.Fatal(err)
	}
	folders := map[string]bool{clone: false, tree: false, unfinished: false, link: false, beside: true, root: true}
	if other := filepath.Join(root, "data", "REPOS", "acme", "api"); exists(other) { // a disk that ignores case
		folders[other] = false
	}
	for _, exact := range [][]string{nil, {clone}} {
		allowed := Allowed{Roots: []string{root}, Exact: exact, Own: []string{clone}, Store: store}
		for folder, want := range folders {
			got := Resolve([]machine.Binding{{RunnerID: 1, Folder: folder}}, nil, allowed)[0]
			if got.Usable() != want || (!want && !strings.Contains(got.Refused, "own clones")) {
				t.Errorf("%s at the sync: %q, want usable %v", folder, got.Refused, want)
			}
			if _, err := WithinPinned(folder, PinRoots(allowed).For(Binding{})); (err == nil) != want {
				t.Errorf("%s at the offer: %v, want usable %v", folder, err, want)
			}
			pin := &config.Settings{Bindings: []config.PinnedBinding{{RunnerID: 1, Folder: folder}}}
			if got := Resolve([]machine.Binding{{RunnerID: 1, FolderSource: machine.FolderManaged}}, pin, allowed)[0]; got.Usable() != want {
				t.Errorf("%s pinned: %q, want usable %v", folder, got.Refused, want)
			}
		}
		if _, err := WithinPinned(clone, PinRoots(allowed).For(Binding{Managed: true})); err != nil {
			t.Errorf("the managed use: %v", err)
		}
	}
}

// Neither does one over the clones of another profile, which this one knows nothing about.
func TestARootOverAnotherProfilesClonesDoesNotOpenThem(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	theirs := filepath.Join(root, "repos-work", "acme", "api")
	tree, below, mine := filepath.Join(theirs, ".claude", "worktrees", "s1"), filepath.Join(theirs, "src"), filepath.Join(root, "api")
	for _, dir := range []string{filepath.Join(theirs, ".git"), tree, below, filepath.Join(mine, ".git"), filepath.Join(root, "repos")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(theirs, ".git", "poimo-agent-clone.json"), []byte(`{"repo":"acme/api"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(theirs, link); err != nil {
		t.Fatal(err)
	}
	for _, store := range []string{"", filepath.Join(root, "repos")} {
		allowed := Allowed{Roots: []string{root}, Exact: []string{theirs}, Store: store}
		for folder, want := range map[string]bool{theirs: false, tree: false, below: false, link: false, mine: true} {
			got := Resolve([]machine.Binding{{RunnerID: 1, Folder: folder}}, nil, allowed)[0]
			if got.Usable() != want || (!want && !strings.Contains(got.Refused, "own clones")) {
				t.Errorf("%s at the sync: %q, want usable %v", folder, got.Refused, want)
			}
			if _, err := WithinPinned(folder, PinRoots(allowed).For(Binding{})); (err == nil) != want {
				t.Errorf("%s at the offer: %v, want usable %v", folder, err, want)
			}
		}
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
