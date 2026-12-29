package selfupdate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// G523: GitHub answers a renamed repository's old address with a 301 to the new one, before the 302 to the tag.
func TestLatestFollowsARenamedRepository(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("/old/name/releases/latest", http.RedirectHandler("/new/name/releases/latest", http.StatusMovedPermanently))
	mux.Handle("/new/name/releases/latest", http.RedirectHandler("/new/name/releases/tag/v0.46.0", http.StatusFound))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	got, err := (&Updater{ReleasesURL: srv.URL + "/old/name/releases"}).Latest(context.Background())
	if err != nil || got != "v0.46.0" {
		t.Fatalf("Latest = %q, %v", got, err)
	}
}

// Redirects that never reach a release end in an error, after a few requests.
func TestLatestStopsFollowingRedirects(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/moved/"+strconv.Itoa(int(requests.Add(1)))+"/releases/latest", http.StatusMovedPermanently)
	}))
	defer srv.Close()
	got, err := (&Updater{ReleasesURL: srv.URL + "/releases"}).Latest(context.Background())
	if err == nil || got != "" {
		t.Errorf("Latest = %q, %v, want an error", got, err)
	}
	if n := requests.Load(); n > 10 {
		t.Errorf("%d requests", n)
	}
}

// The organization was called collies-ai. The Go module path keeps that name (go.mod, imports, the linker's -X), and it
// is not an address: anything else that names it sends a person, a machine or CI through GitHub's redirect.
var (
	oldOrg     = regexp.MustCompile(`(?i)collies-ai`)
	modulePath = regexp.MustCompile(`(^|["\s])github\.com/collies-ai/collie-agent(/(internal|cmd)/|"|$)`)
)

// oldOrgLines are the lines of text that name the old organization other than in the Go module path, as "line: text".
func oldOrgLines(text string) []string {
	var out []string
	for i, line := range strings.Split(text, "\n") {
		if oldOrg.MatchString(modulePath.ReplaceAllString(line, "")) {
			out = append(out, strconv.Itoa(i+1)+": "+strings.TrimSpace(line))
		}
	}
	return out
}

func TestNoFileInUseNamesTheOldOrganization(t *testing.T) {
	root := filepath.Join("..", "..")
	out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		t.Skipf("not a git checkout: %v", err)
	}
	read := 0
	for _, f := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if strings.HasSuffix(f, "_test.go") || strings.Contains(f, "/testdata/") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			continue // deleted and not committed yet, or a link to a folder
		}
		read++
		for _, l := range oldOrgLines(string(b)) {
			t.Errorf("%s:%s", f, l)
		}
	}
	if read == 0 {
		t.Error("read no file")
	}
}

func TestOldOrgLines(t *testing.T) {
	for line, found := range map[string]bool{
		`REPO="collies-ai/collie-agent"`:                                                    true,
		`curl https://github.com/collies-ai/collie-agent/releases/latest`:                   true,
		`see https://github.com/collies-ai/collie-agent`:                                    true,
		`https://github.com/collies-ai/collie-agent/internal/session`:                       true,
		`git@github.com:Collies-AI/collie.git`:                                              true,
		`ghcr.io/collies-ai/collie-preview`:                                                 true,
		`	"github.com/collies-ai/collie-agent/internal/x" // from collies-ai/collie`:        true,
		`module github.com/collies-ai/collie-agent`:                                         false,
		`	"github.com/collies-ai/collie-agent/internal/machine"`:                            false,
		`- -s -w -X github.com/collies-ai/collie-agent/internal/version.Version={{ .Tag }}`: false,
		`https://github.com/poimo-ai/poimo-agent/releases`:                                  false,
	} {
		if got := len(oldOrgLines(line)) > 0; got != found {
			t.Errorf("%q: found = %v, want %v", line, got, found)
		}
	}
}
