package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/clones"
	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/discovery"
	"github.com/collies-ai/collie-agent/internal/machine"
)

const accessToken = "ghs_SECRETsecretSECRET"

type githubStub func(*http.Request) *http.Response

func (f githubStub) RoundTrip(r *http.Request) (*http.Response, error) {
	res := f(r)
	res.Request, res.Body = r, io.NopCloser(strings.NewReader(""))
	return res, nil
}

// syncBuffer is a log the runner writes while the test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The whole way: config.json turned on while the agent runs, the check with a stand-in gh, and the heartbeat. Neither the
// heartbeat nor a file nor the log has the token, and the SSO link and the owners stay on the machine.
func TestRepoAccessReachesTheHeartbeat(t *testing.T) {
	bin := t.TempDir()
	gh := "#!/bin/sh\ncase \"$1\" in\nauth) echo username=x; echo password=" + accessToken + ";;\napi) echo '{\"archived\": false}';;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	f := newFakeCollie(t)
	f.codebases = []machine.Codebase{
		{CodebaseID: 1, RepoFullName: "acme/api"},
		{CodebaseID: 2, RepoFullName: "acme/docs"},
		{CodebaseID: 3, RepoFullName: "acme/sso"},
		{CodebaseID: 4, RepoFullName: "stranger/tool"},
	}
	var requests []string
	var reqMu sync.Mutex
	github := githubStub(func(r *http.Request) *http.Response {
		reqMu.Lock()
		requests = append(requests, r.URL.Path)
		reqMu.Unlock()
		push := r.URL.Query().Get("service") == "git-receive-pack"
		switch {
		case strings.Contains(r.URL.Path, "/sso.git"):
			return &http.Response{StatusCode: 403, Header: http.Header{"X-Github-Sso": {"required; url=https://github.com/orgs/acme/sso?authorization_request=LINK"}}}
		case strings.Contains(r.URL.Path, "/docs.git") && push:
			return &http.Response{StatusCode: 403, Header: http.Header{}}
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}}
	})
	requested := func() int { reqMu.Lock(); defer reqMu.Unlock(); return len(requests) }

	p := config.Profile{Name: "default", Dir: t.TempDir()}
	if err := os.WriteFile(p.SettingsPath(), []byte(`{"clone_repos": "maybe"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := p.LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	client := machine.NewClient(f.srv.URL, "tok", "test")
	var logs syncBuffer
	r := &Runner{Profile: p, MachineID: "1", API: client, Remote: client, Settings: settings, ReloadSettings: p.LoadSettings,
		Log: log.New(&logs, "", 0), Access: clones.Checker{Transport: github},
		FindAgents: func(context.Context) []machine.Agent { return nil },
		Discover:   func(_, _ []string) ([]discovery.Repo, []discovery.Skipped) { return nil, nil },
		CheckGit:   func(context.Context) discovery.GitCheck { return discovery.GitCheck{} },
		CheckGh:    func(context.Context) discovery.GhCheck { return discovery.GhCheck{} },
		Sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
			case <-time.After(min(d, 50*time.Millisecond)):
			}
			return ctx.Err()
		}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Loop(ctx) }()
	defer func() { cancel(); <-done }()

	// last waits for a heartbeat whose repo_access is want ("read push reason" by codebase) and returns its body.
	last := func(enabled bool, want map[int64]string) string {
		t.Helper()
		var body string
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			f.mu.Lock()
			var hb machine.Heartbeat
			if n := len(f.heartbeats); n > 0 {
				hb = f.heartbeats[n-1]
				b, _ := json.Marshal(f.rawHBs[n-1])
				body = string(b)
			}
			f.mu.Unlock()
			ok := hb.ManagedClones.Enabled == enabled && len(hb.RepoAccess) == len(want)
			for _, a := range hb.RepoAccess {
				ok = ok && want[a.CodebaseID] == strings.TrimSpace(a.Read+" "+a.Push+" "+a.Reason) && !a.CheckedAt.IsZero()
			}
			if ok {
				return body
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("no heartbeat with %v; the last was %s", want, body)
		return ""
	}

	off := map[int64]string{1: "unknown unknown off", 2: "unknown unknown off", 3: "unknown unknown off", 4: "unknown unknown off"}
	last(false, off)
	if n := requested(); n != 0 {
		t.Fatalf("%d requests while it is off", n)
	}

	if err := os.WriteFile(p.SettingsPath(), []byte(`{"clone_repos": ["acme"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	body := last(true, map[int64]string{1: "yes yes", 2: "yes no read_only", 3: "unknown unknown sso_required", 4: "unknown unknown owner_not_allowed"})
	for _, secret := range []string{accessToken, "LINK", "https://", p.Dir, `"acme"`, "owners"} {
		if strings.Contains(body, secret) {
			t.Errorf("the heartbeat has %q: %s", secret, body)
		}
	}
	if strings.Contains(body, `"managed_clones":true`) {
		t.Errorf("the capability belongs to the build that clones: %s", body)
	}
	reqMu.Lock()
	for _, path := range requests {
		if strings.Contains(path, "stranger") {
			t.Errorf("requested %s", path)
		}
	}
	reqMu.Unlock()
	// The state is written when the whole round ends, which a heartbeat in the middle of it can come before.
	var st *config.State
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if st, _ = p.LoadState(); len(st.RepoAccess) == 4 && strings.HasSuffix(st.RepoAccess[2].SSOLink, "LINK") {
			break
		}
	}
	if len(st.RepoAccess) != 4 || !strings.HasSuffix(st.RepoAccess[2].SSOLink, "LINK") {
		t.Errorf("state = %+v", st.RepoAccess)
	}
	_ = filepath.WalkDir(p.Dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, _ := os.ReadFile(path); strings.Contains(string(b), accessToken) {
				t.Errorf("%s has the token", path)
			}
		}
		return nil
	})
	if strings.Contains(logs.String(), accessToken) || strings.Contains(logs.String(), "LINK") {
		t.Errorf("the log has the token or the link: %s", logs.String())
	}

	if err := os.WriteFile(p.SettingsPath(), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	last(false, off)
}

// The field is left out until poimo's codebases are known, so poimo does not take "not known yet" for "none".
func TestRepoAccessIsLeftOutUntilTheCodebasesAreKnown(t *testing.T) {
	r := &Runner{}
	send := func() string {
		var hb machine.Heartbeat
		hb.ManagedClones, hb.RepoAccess = r.heartbeatAccess()
		b, _ := json.Marshal(hb)
		return string(b)
	}
	if got := send(); strings.Contains(got, "repo_access") || !strings.Contains(got, `"managed_clones":{"enabled":false}`) {
		t.Errorf("before: %s", got)
	}
	r.setCodebases(nil)
	if got := send(); !strings.Contains(got, `"repo_access":[]`) {
		t.Errorf("with no codebases: %s", got)
	}
	r.setCloneRepos(&config.CloneRepos{All: true})
	r.setCodebases([]machine.Codebase{{CodebaseID: 1, RepoFullName: "acme/api"}})
	if got := send(); !strings.Contains(got, `"repo_access":[]`) {
		t.Errorf("not checked yet: %s", got)
	}
}
