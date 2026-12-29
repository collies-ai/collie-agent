package discovery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// servedCodebases is what the machine client reads from this GET /machine/v1/codebases answer.
func servedCodebases(t *testing.T, body string) []machine.Codebase {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	cs, err := machine.NewClient(srv.URL, "tok", "test").Codebases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// G523: poimo took a repository's new name; a clone whose origin still has a former one is still its clone.
func TestACloneWithAFormerNameIsReported(t *testing.T) {
	setSSHConfig(t, "")
	cs := servedCodebases(t, `[{"codebase_id":1,"codebase":"app","project":"p","repo_full_name":"new/name","former_repo_full_names":["Old/Name"]}]`)
	repos := []Repo{{Path: "/src/app", Remotes: []Remote{{"origin", "https://github.com/old/name.git"}}}}
	want := []machine.InventoryRepo{{CodebaseID: 1, Path: "/src/app", Remote: "origin"}}
	if got := Inventory(Match(repos, cs)); !reflect.DeepEqual(got, want) {
		t.Errorf("inventory = %+v, want %+v", got, want)
	}
}

// Two clones of the renamed repository are both reported, the one with the current name first.
func TestClonesWithTheCurrentAndAFormerNameAreBothReported(t *testing.T) {
	setSSHConfig(t, "")
	cs := servedCodebases(t, `[{"codebase_id":1,"codebase":"app","project":"p","repo_full_name":"new/name","former_repo_full_names":["old/name"]}]`)
	repos := []Repo{
		{Path: "/src/a-old", Remotes: []Remote{{"origin", "git@github.com:old/name.git"}}},
		{Path: "/src/b-new", Remotes: []Remote{{"origin", "git@github.com:new/name.git"}}},
	}
	want := []machine.InventoryRepo{{CodebaseID: 1, Path: "/src/b-new", Remote: "origin",
		Alternatives: []machine.InventoryClone{{Path: "/src/a-old", Remote: "origin"}}}}
	if got := Inventory(Match(repos, cs)); !reflect.DeepEqual(got, want) {
		t.Errorf("inventory = %+v, want %+v", got, want)
	}
}

// Guard (passes before the fix too): another repository took the old name; its clone is only its own.
func TestACurrentNameWinsOverAFormerOne(t *testing.T) {
	setSSHConfig(t, "")
	cs := servedCodebases(t, `[{"codebase_id":1,"codebase":"app","project":"p","repo_full_name":"new/name","former_repo_full_names":["old/name"]},
		{"codebase_id":2,"codebase":"newcomer","project":"p","repo_full_name":"old/name"}]`)
	repos := []Repo{{Path: "/src/x", Remotes: []Remote{{"origin", "https://github.com/old/name"}}}}
	want := []machine.InventoryRepo{{CodebaseID: 2, Path: "/src/x", Remote: "origin"}}
	if got := Inventory(Match(repos, cs)); !reflect.DeepEqual(got, want) {
		t.Errorf("inventory = %+v, want %+v", got, want)
	}
}

// A clone with both names (the old one as origin, the new one added by hand) is one clone, matched by the current name.
func TestACloneWithBothNamesIsReportedOnce(t *testing.T) {
	setSSHConfig(t, "")
	cs := servedCodebases(t, `[{"codebase_id":1,"codebase":"app","project":"p","repo_full_name":"new/name","former_repo_full_names":["old/name"]}]`)
	repos := []Repo{{Path: "/src/app", Remotes: []Remote{{"origin", "https://github.com/old/name"}, {"renamed", "https://github.com/new/name"}}}}
	want := []machine.InventoryRepo{{CodebaseID: 1, Path: "/src/app", Remote: "renamed"}}
	if got := Inventory(Match(repos, cs)); !reflect.DeepEqual(got, want) {
		t.Errorf("inventory = %+v, want %+v", got, want)
	}
}
