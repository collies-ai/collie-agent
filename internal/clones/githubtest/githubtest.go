// Package githubtest is a stand-in github.com for tests with real git: a proxy that answers https://github.com from bare
// repositories on this machine, asking for a login, and a gh that has one. The addresses, the credential helper and git's
// settings are the real ones, so what a test sees is what git does.
package githubtest

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Token is the login the stand-in gh gives and the server wants.
const Token = "ghs_SECRETsecretSECRET"

// Server is the stand-in github.com.
type Server struct {
	t       *testing.T
	root    string // the bare repositories
	bin     string // git and gh, first in PATH
	realGit string
	proxy   *httptest.Server

	mu    sync.Mutex
	down  bool
	hang  bool
	stuck chan struct{} // gets one for each request that hangs
}

// New starts it and points this test's environment at it: PATH, the proxy and a hostile global git config, which has
// another account's username, another helper and rules that send github.com elsewhere.
func New(t *testing.T) *Server {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	s := &Server{t: t, root: t.TempDir(), bin: t.TempDir(), realGit: realGit, stuck: make(chan struct{}, 100)}
	web := httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	web.StartTLS()
	t.Cleanup(func() { web.CloseClientConnections(); web.Close() })
	s.proxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		down := s.down
		s.mu.Unlock()
		if r.Method != http.MethodConnect || r.Host != "github.com:443" || down {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		there, err := net.Dial("tcp", web.Listener.Addr().String())
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		here, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			there.Close()
			return
		}
		_, _ = io.WriteString(here, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(there, buf); there.Close() }()
		go func() { _, _ = io.Copy(here, there); here.Close() }()
	}))
	t.Cleanup(s.proxy.Close)

	// Both write who they run as, and where, to the calls file.
	record := fmt.Sprintf(`echo "%%s pid=$$ purpose=$COLLIE_PURPOSE repo=$GH_REPO dir=$PWD | $*" >> '%s'`+"\n", s.callsFile())
	s.script("git", fmt.Sprintf(record, "git")+fmt.Sprintf("case \" $* \" in *' clone '*) [ -x '%s' ] && exec '%s' \"$@\";; esac\nexec '%s' \"$@\"\n", s.inClone(), s.inClone(), realGit))
	s.script("gh", fmt.Sprintf(record, "gh")+"case \"$1\" in\nauth) echo username=x-access-token; echo password="+Token+";;\napi) echo '{\"archived\": false}';;\nesac\n")
	t.Setenv("PATH", s.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, key := range []string{"HTTPS_PROXY", "https_proxy"} {
		t.Setenv(key, s.proxy.URL)
	}
	for _, key := range []string{"NO_PROXY", "no_proxy", "COLLIE_PURPOSE", "GH_REPO"} {
		t.Setenv(key, "")
	}
	t.Setenv("GIT_SSL_NO_VERIFY", "1")
	global := filepath.Join(s.bin, "gitconfig")
	s.write(global, `[user]
	name = Ana
	email = ana@example.com
[credential]
	helper = "!f() { echo username=wrong; echo password=wrong; }; f"
[credential "https://github.com"]
	username = someone-else
[url "https://elsewhere.invalid/"]
	insteadOf = https://github.com/
	pushInsteadOf = https://github.com/
[clone]
	defaultRemoteName = upstream
`, 0o600)
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	return s
}

func (s *Server) callsFile() string { return filepath.Join(s.bin, "calls") }
func (s *Server) inClone() string   { return filepath.Join(s.bin, "in-clone") }

func (s *Server) script(name, body string) {
	s.write(filepath.Join(s.bin, name), "#!/bin/sh\n"+body, 0o755)
}

func (s *Server) write(path, text string, mode os.FileMode) {
	s.t.Helper()
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		s.t.Fatal(err)
	}
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	hang := s.hang && strings.HasSuffix(r.URL.Path, "/git-upload-pack")
	s.mu.Unlock()
	if hang {
		// Only the start of an answer: git gives up at once on a wrong one, instead of waiting for the rest.
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		w.(http.Flusher).Flush()
		s.stuck <- struct{}{}
		<-r.Context().Done()
		return
	}
	if _, password, _ := r.BasicAuth(); password != Token {
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	(&cgi.Handler{Path: s.realGit, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + s.root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=x"},
		Stderr: io.Discard}).ServeHTTP(w, r)
}

// Down cuts or restores the connection to github.com.
func (s *Server) Down(down bool) {
	s.mu.Lock()
	s.down = down
	s.mu.Unlock()
}

// Hang makes the downloads that start from now on stop halfway, or not. WaitHung waits for one that did.
func (s *Server) Hang(hang bool) {
	s.mu.Lock()
	s.hang = hang
	s.mu.Unlock()
}

// WaitHung waits until a download hangs.
func (s *Server) WaitHung() {
	s.t.Helper()
	select {
	case <-s.stuck:
	case <-time.After(30 * time.Second):
		s.t.Fatal("no download started")
	}
}

// InClone runs a shell script in place of `git clone`, "" for the real one.
func (s *Server) InClone(body string) {
	s.t.Helper()
	if body == "" {
		_ = os.Remove(s.inClone())
		return
	}
	s.script("in-clone", body)
}

// NoLogin leaves gh with no login.
func (s *Server) NoLogin() {
	s.t.Helper()
	s.script("gh", "exit 1\n")
}

// RealGit is the git that is not recorded.
func (s *Server) RealGit() string { return s.realGit }

// GlobalConfig adds text to the person's git config.
func (s *Server) GlobalConfig(text string) {
	s.t.Helper()
	path := filepath.Join(s.bin, "gitconfig")
	b, err := os.ReadFile(path)
	if err != nil {
		s.t.Fatal(err)
	}
	s.write(path, string(b)+text, 0o600)
}

// Transport carries an HTTP client's requests to it.
func (s *Server) Transport() http.RoundTripper {
	proxy, _ := url.Parse(s.proxy.URL)
	return &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true} //nolint:gosec // a test's own server
}

// Git runs the real git in dir, without being recorded.
func (s *Server) Git(dir string, args ...string) string {
	s.t.Helper()
	out, err := exec.Command(s.realGit, append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		s.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Commit adds a commit with a file to a repository's branch, making both when they are missing, and returns it.
func (s *Server) Commit(fullName, branch, file, text string) string {
	s.t.Helper()
	bare := s.Bare(fullName)
	if _, err := os.Stat(bare); err != nil {
		if err := os.MkdirAll(bare, 0o755); err != nil {
			s.t.Fatal(err)
		}
		s.Git(bare, "init", "--quiet", "--bare", "--initial-branch="+branch)
	}
	work := s.t.TempDir()
	s.Git(work, "init", "--quiet", "--initial-branch=work")
	if exec.Command(s.realGit, "-C", bare, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).Run() == nil {
		s.Git(work, "fetch", "--quiet", bare, branch)
		s.Git(work, "reset", "--quiet", "--hard", "FETCH_HEAD")
	}
	s.write(filepath.Join(work, file), text, 0o644)
	s.Git(work, "add", "-A")
	s.Git(work, "commit", "--quiet", "-m", file)
	s.Git(work, "push", "--quiet", bare, "HEAD:refs/heads/"+branch)
	return s.Git(work, "rev-parse", "HEAD")
}

// Bare is where a repository is.
func (s *Server) Bare(fullName string) string {
	return filepath.Join(s.root, filepath.FromSlash(fullName)+".git")
}

// Rename renames a repository, and like GitHub the old name stops being one.
func (s *Server) Rename(from, to string) {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(s.Bare(to)), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.Rename(s.Bare(from), s.Bare(to)); err != nil {
		s.t.Fatal(err)
	}
}

// Call is one git or gh command that ran.
type Call struct{ Tool, PID, Purpose, Repo, Dir, Args string }

// Calls are the git and gh commands that ran since the last ForgetCalls.
func (s *Server) Calls() []Call {
	s.t.Helper()
	f, err := os.Open(s.callsFile())
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Call
	for lines := bufio.NewScanner(f); lines.Scan(); {
		var c Call
		head, args, _ := strings.Cut(lines.Text(), " | ")
		c.Args = args
		for i, part := range strings.Fields(head) {
			key, value, _ := strings.Cut(part, "=")
			switch {
			case i == 0:
				c.Tool = part
			case key == "pid":
				c.PID = value
			case key == "purpose":
				c.Purpose = value
			case key == "repo":
				c.Repo = value
			case key == "dir":
				c.Dir = value
			}
		}
		out = append(out, c)
	}
	return out
}

// ForgetCalls empties Calls.
func (s *Server) ForgetCalls() { _ = os.Remove(s.callsFile()) }
