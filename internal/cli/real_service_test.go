package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/service"
)

// TestRealService runs the built poimo-agent against the machine's own systemd or launchd. It installs and removes the
// real poimo-agent service, and another HOME or config folder would not keep it from a machine's own one: it runs only
// on a throwaway GitHub-hosted runner, and only when POIMO_TEST_REAL_SERVICE=1 asks for it. Asked for anywhere else,
// it fails before it touches anything.
func TestRealService(t *testing.T) {
	if os.Getenv("POIMO_TEST_REAL_SERVICE") != "1" {
		t.Skip("POIMO_TEST_REAL_SERVICE is not 1")
	}
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" {
		t.Fatal("this test changes the machine's real poimo-agent service: it runs on GitHub-hosted runners only")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range folderVars {
		t.Setenv(k, "")
	}
	r := &realService{t: t, bin: filepath.Join(t.TempDir(), "poimo-agent")}
	for _, legacy := range []bool{false, true} {
		p, _ := config.Resolve("")
		m, err := service.New(service.Options{GOOS: runtime.GOOS, Home: home, UID: os.Getuid(), Profile: p, Legacy: legacy})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(m.Path()); !os.IsNotExist(err) {
			t.Fatalf("%s exists: this machine has a service", m.Path())
		}
		if out := r.manager(m.Name()); !strings.Contains(out, "LoadState=not-found") && !strings.Contains(out, "Could not find service") {
			t.Fatalf("%s is loaded, or the service manager does not answer:\n%s", m.Name(), out)
		}
		if !legacy {
			r.name, r.path = m.Name(), m.Path()
		}
	}
	if out, err := exec.Command("go", "build", "-o", r.bin, "../../cmd/poimo-agent").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, out)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/machine/v1/heartbeat" {
			_, _ = w.Write([]byte(`{"bindings_version": 1}`))
			return
		}
		http.NotFound(w, req)
	}))
	defer srv.Close()
	// A's name has what both the files and the service managers quote.
	a, b := filepath.Join(t.TempDir(), "Ana's 100% añil folder"), t.TempDir()
	for _, dir := range []string{a, b} {
		t.Setenv("POIMO_AGENT_CONFIG_DIR", dir)
		p, err := config.Resolve("")
		if err != nil {
			t.Fatal(err)
		}
		if err := p.SaveCredentials(&config.Credentials{Server: srv.URL, MachineID: "42", MachineToken: "stand-in"}); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("POIMO_AGENT_CONFIG_DIR", "")
	inA, inB := []string{"POIMO_AGENT_CONFIG_DIR=" + a}, []string{"POIMO_AGENT_CONFIG_DIR=" + b}

	defer func() {
		if t.Failed() {
			t.Logf("the service manager says:\n%s", r.manager(r.name))
		}
		out, err := r.command(inA, "service", "uninstall")
		if _, statErr := os.Stat(r.path); err != nil || !os.IsNotExist(statErr) {
			t.Errorf("uninstall from A: %v: %s", err, out)
		}
	}()
	if out, err := r.command(inA, "service", "install", "--no-linger"); err != nil {
		t.Fatalf("install: %v: %s", err, out)
	}
	// The service manager may have variables of its own for its services (GitHub's systemd sets XDG_CONFIG_HOME): then
	// the service writes them in its file when it first starts, and restarts.
	pid, installed := r.settled()
	same := func(what string) {
		t.Helper()
		if got := r.file(); got != installed {
			t.Errorf("%s changed the service's file:\n%s\nwant:\n%s", what, got, installed)
		}
		if got := r.pid(); got != pid {
			t.Errorf("%s: the service's process was %s and is %s", what, pid, got)
		}
	}

	// A second run --service, from another folder, runs next to it and leaves it alone.
	var log syncBuffer
	second := r.cmd(inB, "run", "--service")
	second.Stdout, second.Stderr = &log, &log
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- second.Wait() }()
	r.until("the second run --service to start", func() bool { return strings.Contains(log.String(), "running as machine") })
	time.Sleep(5 * time.Second) // a restart it asked for would show by now
	if !strings.Contains(log.String(), "left the installed "+r.name+" service alone: its process is "+pid) {
		t.Errorf("the second run --service says:\n%s", log.String())
	}
	same("run --service from another folder")
	select {
	case err := <-ended:
		t.Errorf("the second run --service ended: %v\n%s", err, log.String())
	default:
		_ = second.Process.Signal(os.Interrupt)
		<-ended
	}

	// Typed commands from another folder, and from another HOME, where the file is not.
	for name, env := range map[string][]string{"another folder": inB, "another HOME": {"HOME=" + b}} {
		for _, verb := range []string{"install", "uninstall", "stop", "restart", "start"} {
			out, err := r.command(env, "service", verb)
			if err == nil || !strings.Contains(out, "uses the config folder "+a+",") {
				t.Errorf("service %s from %s = %v:\n%s", verb, name, err, out)
			}
			same("service " + verb + " from " + name)
		}
	}
	// The command a refusal prints works as it is.
	out, _ := r.command(inB, "service", "restart")
	_, line, _ := strings.Cut(out, "To run this on that service:\n  ")
	pasted := exec.Command("/bin/sh", "-c", line)
	pasted.Env = append(r.cmd(inB).Env, "PATH="+filepath.Dir(r.bin)+":"+os.Getenv("PATH"))
	if b, err := pasted.CombinedOutput(); err != nil {
		t.Errorf("%s: %v: %s", line, err, b)
	}
	pid = r.waitRunning(pid)
	same("restart from its own folder")

	// A file edited to another folder after it was loaded: neither folder's command may act on the service.
	writeService(t, r.path, strings.Replace(installed, "POIMO_AGENT_CONFIG_DIR", "POIMO_AGENT_NO_DIR", 1))
	for name, env := range map[string][]string{"the loaded folder": inA, "the file's folder": {"POIMO_AGENT_CONFIG_DIR="}} {
		for _, verb := range []string{"uninstall", "stop"} {
			if out, err := r.command(env, "service", verb); err == nil || !strings.Contains(out, "before its file last changed") {
				t.Errorf("service %s from %s, with the file edited = %v:\n%s", verb, name, err, out)
			}
		}
	}
	writeService(t, r.path, installed)
	if runtime.GOOS == "linux" {
		r.reload()
	}
	same("a stale definition")

	// A drop-in moves the service to another folder without a trace in its file.
	if runtime.GOOS == "linux" {
		dropIn := filepath.Join(r.path+".d", "folder.conf")
		writeService(t, dropIn, "[Service]\nEnvironment=X=1 POIMO_AGENT_CONFIG_DIR="+b+"\n")
		r.reload()
		if out, err := r.command(inA, "service", "stop"); err == nil || !strings.Contains(out, "uses the config folder "+b+",") {
			t.Errorf("stop with a drop-in of another folder = %v:\n%s", err, out)
		}
		same("stop with a drop-in")
		if err := os.RemoveAll(filepath.Dir(dropIn)); err != nil {
			t.Fatal(err)
		}
		r.reload()
	}

	// What an update does: the file is one an earlier version wrote, and the service starts on the new binary.
	writeService(t, r.path, outdated(t, installed))
	if runtime.GOOS == "linux" {
		r.reload()
	}
	if out, err := r.command(inA, "service", "restart"); err != nil {
		t.Fatalf("restart: %v: %s", err, out)
	}
	r.until("the service to refresh its own file", func() bool { return r.file() == installed })
	pid, _ = r.settled()
	same("the refresh, once done,")
}

// realService is the machine's poimo-agent service and the binary under test.
type realService struct {
	t               *testing.T
	bin, name, path string
}

func (r *realService) cmd(env []string, args ...string) *exec.Cmd {
	c := exec.Command(r.bin, args...)
	c.Env = append(os.Environ(), env...)
	return c
}

func (r *realService) command(env []string, args ...string) (string, error) {
	out, err := r.cmd(env, args...).CombinedOutput()
	return string(out), err
}

// manager is what the service manager says about a service, asked apart from the code under test.
func (r *realService) manager(name string) string {
	c := exec.Command("launchctl", "print", "gui/"+r.uid()+"/"+name)
	if runtime.GOOS == "linux" {
		c = exec.Command("systemctl", "--user", "show", name)
	}
	out, _ := c.CombinedOutput()
	return string(out)
}

func (r *realService) uid() string {
	out, err := exec.Command("id", "-u").Output()
	if err != nil {
		r.t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func (r *realService) reload() {
	r.t.Helper()
	if out, err := exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput(); err != nil {
		r.t.Fatalf("daemon-reload: %v: %s", err, out)
	}
}

// pid is the service's main process, "" when it does not run.
func (r *realService) pid() string {
	for _, line := range strings.Split(r.manager(r.name), "\n") {
		for _, prefix := range []string{"MainPID=", "\tpid = "} {
			if v, ok := strings.CutPrefix(line, prefix); ok && v != "0" {
				return v
			}
		}
	}
	return ""
}

func (r *realService) file() string {
	b, err := os.ReadFile(r.path)
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

// waitRunning waits for the service to run as another process than old, and returns its id.
func (r *realService) waitRunning(old string) string {
	r.t.Helper()
	var pid string
	r.until("the service to run", func() bool { pid = r.pid(); return pid != "" && pid != old })
	return pid
}

// settled waits until the service has run for five seconds as one process and with one file, and returns both.
func (r *realService) settled() (pid, file string) {
	r.t.Helper()
	since := time.Now()
	r.until("the service to settle", func() bool {
		if p, f := r.pid(), r.file(); p == "" || p != pid || f != file {
			pid, file, since = p, f, time.Now()
		}
		return time.Since(since) > 5*time.Second
	})
	return pid, file
}

func (r *realService) until(what string, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if ok() {
			return
		}
	}
	r.t.Fatalf("waited a minute for %s", what)
}

// syncBuffer is a buffer a process writes while the test reads it.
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
