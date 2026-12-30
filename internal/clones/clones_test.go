package clones

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

const token = "ghs_SECRETsecretSECRET"

// roundTrip is a stand-in for GitHub.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// github answers git's two requests with a status each, by whether the request has a login, and records them.
type github struct {
	read, push, anonymous int
	header                http.Header
	err                   error

	mu       sync.Mutex
	requests []*http.Request
}

func (g *github) RoundTrip(r *http.Request) (*http.Response, error) {
	g.mu.Lock()
	g.requests = append(g.requests, r)
	g.mu.Unlock()
	if g.err != nil {
		return nil, g.err
	}
	status := g.read
	if r.URL.Query().Get("service") == "git-receive-pack" {
		status = g.push
	}
	if _, password, ok := r.BasicAuth(); !ok {
		status = g.anonymous
	} else if password != token {
		status = http.StatusUnauthorized
	}
	h := g.header
	if h == nil {
		h = http.Header{}
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
}

// tools puts a stand-in git and gh first in PATH. Both write their arguments and the environment that matters to the
// returned file. git passes `credential` on to the real git, so gh is reached through the real credential helper
// protocol, and answers ls-remote (SSH) with sshExit. gh runs ghBody; "" leaves gh out.
func tools(t *testing.T, sshExit int, ghBody string) (calls string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	record := fmt.Sprintf(`echo "%%s $* | purpose=$COLLIE_PURPOSE repo=$GH_REPO prompt=$GIT_TERMINAL_PROMPT" >> '%s'`+"\n", calls)
	script := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+fmt.Sprintf(record, name)+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script("git", fmt.Sprintf("case \"$*\" in *ls-remote*) exit %d;; esac\nexec '%s' \"$@\"\n", sshExit, realGit))
	if ghBody != "" {
		script("gh", ghBody)
	}
	// Only what the scripts need, so a gh of the machine is never found.
	for _, tool := range []string{"sh", "sleep", "cat"} {
		if path, err := exec.LookPath(tool); err == nil {
			_ = os.Symlink(path, filepath.Join(dir, tool))
		}
	}
	t.Setenv("PATH", dir)
	// The person's own git config must not decide: another helper and another account's username.
	global := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(global, []byte("[credential]\n\thelper = \"!f() { echo username=wrong; echo password=wrong; }; f\"\n[credential \"https://github.com\"]\n\tusername = someone-else\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	return calls
}

// ghWith is a signed-in gh whose `gh api` prints api.
func ghWith(api string) string {
	return "case \"$1\" in\nauth) echo username=x-access-token; echo password=" + token + ";;\napi) echo '" + api + "';;\nesac\n"
}

const (
	ghActive     = `{"archived": false, "permissions": {"admin": false, "push": false, "pull": false}}`
	ghArchived   = `{"archived": true, "permissions": {"admin": true, "push": true, "pull": true}}`
	ghLoggedOut  = "echo 'gh: not logged in' >&2\nexit 1\n"
	ghAPIFailing = "case \"$1\" in\nauth) echo username=x-access-token; echo password=" + token + ";;\napi) exit 1;;\nesac\n"
)

func gateFor(setting *config.CloneRepos, names ...string) *Gate {
	g := &Gate{}
	g.SetSetting(setting)
	var list []machine.Codebase
	for i, n := range names {
		list = append(list, machine.Codebase{CodebaseID: int64(i + 1), RepoFullName: n})
	}
	g.SetCodebases(list)
	return g
}

func allowed(t *testing.T, g *Gate) Repo {
	t.Helper()
	repo, reason := g.Allow(1)
	if reason != "" {
		t.Fatalf("not allowed: %s", reason)
	}
	return repo
}

func lines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// Every row of the plan's "Access check" table (G543).
func TestCheckReportsGitHubsAnswer(t *testing.T) {
	sso := http.Header{"X-Github-Sso": {"required; url=https://github.com/orgs/acme/sso?authorization_request=abc"}}
	for _, tc := range []struct {
		name    string
		github  *github
		gh      string
		sshExit int
		want    Access
	}{
		{"both 200, though gh's permissions say false", &github{read: 200, push: 200}, ghWith(ghActive), 128, Access{Read: Yes, Push: Yes}},
		{"both 200, archived unknown", &github{read: 200, push: 200}, ghAPIFailing, 128, Access{Read: Yes, Push: Yes}},
		{"both 200, archived", &github{read: 200, push: 200}, ghWith(ghArchived), 128, Access{Read: Yes, Push: No, Reason: "archived"}},
		{"push 403", &github{read: 200, push: 403}, ghWith(ghActive), 128, Access{Read: Yes, Push: No, Reason: "read_only"}},
		{"SSO on read", &github{read: 403, push: 403, header: sso}, ghWith(ghActive), 128, Access{Read: Unknown, Push: Unknown, Reason: "sso_required", SSOLink: "https://github.com/orgs/acme/sso?authorization_request=abc"}},
		{"SSO on push", &github{read: 200, push: 403, header: sso}, ghWith(ghActive), 128, Access{Read: Unknown, Push: Unknown, Reason: "sso_required", SSOLink: "https://github.com/orgs/acme/sso?authorization_request=abc"}},
		{"404", &github{read: 404, push: 404}, ghWith(ghActive), 0, Access{Read: No, Push: No, Reason: "no_access"}},
		{"404 on push only", &github{read: 200, push: 404}, ghWith(ghActive), 0, Access{Read: No, Push: No, Reason: "no_access"}},
		{"no gh, public", &github{anonymous: 200}, "", 128, Access{Read: Yes, Push: Unknown, Reason: "no_gh"}},
		{"no gh, readable over SSH", &github{anonymous: 401}, "", 0, Access{Read: Yes, Push: Unknown, Reason: "no_gh"}},
		{"no gh, not readable", &github{anonymous: 401}, "", 128, Access{Read: No, Push: Unknown, Reason: "no_gh"}},
		{"no login, public", &github{anonymous: 200}, ghLoggedOut, 128, Access{Read: Yes, Push: Unknown, Reason: "no_gh_login"}},
		{"no login, readable over SSH", &github{anonymous: 401}, ghLoggedOut, 0, Access{Read: Yes, Push: Unknown, Reason: "no_gh_login"}},
		{"no login, not readable", &github{anonymous: 401}, ghLoggedOut, 128, Access{Read: No, Push: Unknown, Reason: "no_gh_login"}},
		{"401, public", &github{read: 401, push: 401, anonymous: 200}, ghWith(ghActive), 128, Access{Read: Yes, Push: Unknown, Reason: "no_gh_login"}},
		{"401, not readable", &github{read: 401, push: 401, anonymous: 401}, ghWith(ghActive), 128, Access{Read: No, Push: Unknown, Reason: "no_gh_login"}},
		{"401 on push only", &github{read: 200, push: 401, anonymous: 200}, ghWith(ghActive), 128, Access{Read: Yes, Push: Unknown, Reason: "no_gh_login"}},
		{"no connection", &github{err: errors.New("dial tcp: connection refused")}, ghWith(ghActive), 0, Access{Read: Unknown, Push: Unknown, Reason: "network"}},
		{"no connection and no gh", &github{err: errors.New("no such host")}, "", 0, Access{Read: Unknown, Push: Unknown, Reason: "network"}},
		{"both 403", &github{read: 403, push: 403}, ghWith(ghActive), 128, Access{Read: Unknown, Push: Unknown, Reason: "other"}},
		{"429", &github{read: 429, push: 429}, ghWith(ghActive), 128, Access{Read: Unknown, Push: Unknown, Reason: "other"}},
		{"server error", &github{read: 200, push: 502}, ghWith(ghActive), 128, Access{Read: Unknown, Push: Unknown, Reason: "other"}},
		{"server error without gh", &github{anonymous: 503}, "", 0, Access{Read: Unknown, Push: Unknown, Reason: "other"}},
		{"redirect", &github{read: 301, push: 301, header: http.Header{"Location": {"https://github.com/other/api.git/info/refs"}}}, ghWith(ghActive), 128, Access{Read: Unknown, Push: Unknown, Reason: "other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools(t, tc.sshExit, tc.gh)
			repo := allowed(t, gateFor(&config.CloneRepos{All: true}, "acme/api"))
			got, err := Checker{Transport: tc.github}.Check(context.Background(), repo)
			if err != nil || got != tc.want {
				t.Errorf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

// A GitHub or a gh that never answers ends in a timeout, and what gh started is killed with it.
func TestCheckTimesOut(t *testing.T) {
	hang := roundTrip(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	want := Access{Read: Unknown, Push: Unknown, Reason: "timeout"}
	repo := allowed(t, gateFor(&config.CloneRepos{All: true}, "acme/api"))
	t.Run("GitHub", func(t *testing.T) {
		tools(t, 0, ghWith(ghActive))
		if got, err := (Checker{Transport: hang, StepTimeout: 2 * time.Second}).Check(context.Background(), repo); err != nil || got != want {
			t.Errorf("got %+v, %v", got, err)
		}
	})
	t.Run("gh", func(t *testing.T) {
		tools(t, 0, "sleep 60 &\nwait\n")
		start := time.Now()
		if got, err := (Checker{Transport: &github{read: 200, push: 200}, Timeout: time.Second}).Check(context.Background(), repo); err != nil || got != want {
			t.Errorf("got %+v, %v", got, err)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("took %v", took)
		}
	})
}

// With the setting missing, false, not understood or limited to other owners, or for a name that is no GitHub repository,
// there is no Repo to run anything with, and an empty one runs nothing.
func TestNothingRunsForARepositoryThatIsNotAllowed(t *testing.T) {
	calls := tools(t, 0, ghWith(ghActive))
	gh := &github{read: 200, push: 200, anonymous: 200}
	invalid := &config.CloneRepos{}
	if err := invalid.UnmarshalJSON([]byte(`"yes please"`)); err != nil {
		t.Fatal(err)
	}
	all := &config.CloneRepos{All: true}
	for _, tc := range []struct {
		setting *config.CloneRepos
		repo    string
		reason  string
	}{
		{nil, "acme/api", "off"},
		{&config.CloneRepos{}, "acme/api", "off"},
		{invalid, "acme/api", "off"},
		{&config.CloneRepos{Owners: []string{"other"}}, "acme/api", "owner_not_allowed"},
		{&config.CloneRepos{Owners: []string{"other"}}, "other/../acme/api", "other"},
		{all, "", "other"},
		{all, "acme", "other"},
		{all, "acme/", "other"},
		{all, "acme/..", "other"},
		{all, "acme/.", "other"},
		{all, "acme/a..b", "other"},
		{all, "../api", "other"},
		{all, "acme/api/x", "other"},
		{all, "-acme/api", "other"},
		{all, "acme/-api", "other"},
		{all, "acme/api.git", "other"},
		{all, "acme/api?x=1", "other"},
		{all, "acme/api\n", "other"},
		{all, "evil.com:x@acme/api", "other"},
		{all, "https://evil.com/api", "other"},
	} {
		repo, reason := gateFor(tc.setting, tc.repo).Allow(1)
		if repo != (Repo{}) || reason != tc.reason {
			t.Errorf("%s with %v: %+v, %q, want reason %q", tc.repo, tc.setting, repo, reason, tc.reason)
		}
		if _, err := (Checker{Transport: gh}).Check(context.Background(), repo); !errors.Is(err, errNotAllowed) {
			t.Errorf("%s with %v: checked, %v", tc.repo, tc.setting, err)
		}
	}
	if _, reason := gateFor(all, "acme/api").Allow(99); reason != "other" {
		t.Errorf("a codebase poimo does not share: %q", reason)
	}
	if got := lines(t, calls); got != nil {
		t.Errorf("commands ran: %q", got)
	}
	if len(gh.requests) != 0 {
		t.Errorf("%d requests were made", len(gh.requests))
	}
}

// A repository allowed earlier stops working as soon as the owner turns the setting off or poimo stops sharing it, also
// in the middle of a check.
func TestAnAllowedRepositoryIsCheckedAgainBeforeEachStep(t *testing.T) {
	for name, revoke := range map[string]func(*Gate){
		"turned off":       func(g *Gate) { g.SetSetting(&config.CloneRepos{}) },
		"owner removed":    func(g *Gate) { g.SetSetting(&config.CloneRepos{Owners: []string{"other"}}) },
		"no longer shared": func(g *Gate) { g.SetCodebases(nil) },
		"renamed":          func(g *Gate) { g.SetCodebases([]machine.Codebase{{CodebaseID: 1, RepoFullName: "acme/web"}}) },
	} {
		t.Run(name, func(t *testing.T) {
			calls := tools(t, 0, ghWith(ghActive))
			g := gateFor(&config.CloneRepos{All: true}, "acme/api")
			repo := allowed(t, g)
			gh := &github{read: 200, push: 200}
			requests := 0
			transport := roundTrip(func(r *http.Request) (*http.Response, error) {
				requests++
				revoke(g) // while GitHub answers the first request
				return gh.RoundTrip(r)
			})
			if _, err := (Checker{Transport: transport}).Check(context.Background(), repo); !errors.Is(err, errNotAllowed) {
				t.Errorf("err = %v", err)
			}
			if requests != 1 {
				t.Errorf("%d requests, want only the first", requests)
			}
			if got := strings.Join(lines(t, calls), "\n"); strings.Contains(got, "gh api") {
				t.Errorf("gh api ran after it: %s", got)
			}
		})
	}
}

// git and gh get the identity of a session whatever the service's own environment has, and the token is in no argument.
func TestCommandsRunAsASession(t *testing.T) {
	for name, env := range map[string][2]string{"without them": {"", ""}, "with others": {"reviewer", "someone/else"}} {
		t.Run(name, func(t *testing.T) {
			for i, key := range []string{"COLLIE_PURPOSE", "GH_REPO"} {
				t.Setenv(key, env[i]) // restored at the end
				if env[i] == "" {
					os.Unsetenv(key)
				}
			}
			calls := tools(t, 0, ghWith(ghActive))
			gh := &github{read: 200, push: 200}
			repo := allowed(t, gateFor(&config.CloneRepos{Owners: []string{"acme"}}, "Acme/api"))
			if _, err := (Checker{Transport: gh}).Check(context.Background(), repo); err != nil {
				t.Fatal(err)
			}
			got := lines(t, calls)
			if len(got) != 3 {
				t.Fatalf("calls = %q, want git credential, gh auth and gh api", got)
			}
			for _, c := range got {
				if !strings.HasSuffix(c, "| purpose=code repo=Acme/api prompt=0") {
					t.Errorf("ran without a session's identity: %s", c)
				}
				if strings.Contains(c, token) {
					t.Errorf("the token is in the arguments: %s", c)
				}
			}
			for _, r := range gh.requests {
				if r.URL.Scheme != "https" || r.URL.Host != "github.com" || strings.Contains(r.URL.String(), token) {
					t.Errorf("request to %s", r.URL)
				}
			}
			if len(gh.requests) != 2 {
				t.Errorf("%d requests, want 2: a redirect or a retry", len(gh.requests))
			}
		})
	}
}

func TestEnvDropsWhatCouldLeakOrAsk(t *testing.T) {
	repo := allowed(t, gateFor(&config.CloneRepos{All: true}, "acme/api"))
	got := Env([]string{"HOME=/h", "GIT_TRACE_CURL=/tmp/x", "GH_DEBUG=api", "GH_HOST=ghe.acme.com", "GIT_ASKPASS=/usr/bin/ask", "GH_REPO=x/y"}, repo)
	want := []string{"HOME=/h", "COLLIE_PURPOSE=code", "GH_REPO=acme/api", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "GH_PROMPT_DISABLED=1"}
	if !slices.Equal(got, want) {
		t.Errorf("env = %q, want %q", got, want)
	}
}

func TestACredentialNeverPrints(t *testing.T) {
	c := credential{"x-access-token", token}
	if got := fmt.Sprintf("%v %+v %#v %s %q %v", c, c, c, c, c, &c); strings.Contains(got, token) {
		t.Errorf("printed %s", got)
	}
}

func TestSSOLinkIsOnlyAGitHubPage(t *testing.T) {
	for header, want := range map[string]string{
		"required; url=https://github.com/orgs/acme/sso?authorization_request=a%3D": "https://github.com/orgs/acme/sso?authorization_request=a%3D",
		"required; url=https://evil.com/orgs/acme/sso":                              "",
		"required; url=http://github.com/orgs/acme/sso":                             "",
		"required; url=https://github.com@evil.com/":                                "",
		"partial-results; organizations=1":                                          "",
	} {
		if got := ssoLink(header); got != want {
			t.Errorf("ssoLink(%q) = %q, want %q", header, got, want)
		}
	}
}
