package bindings

import (
	"path/filepath"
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
