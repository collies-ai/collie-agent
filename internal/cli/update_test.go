package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/collies-ai/collie-agent/internal/selfupdate"
)

// releaseServer serves collie-agent release v0.16.0 for linux/amd64 at /releases, whose "binary" is the text its
// `version` prints, and collie's heartbeat asking for that release.
func releaseServer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	binary := "collie-agent v0.16.0 (linux/amd64)\n"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "collie-agent", Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte(binary))
	tw.Close()
	gz.Close()
	data := buf.Bytes()
	sum := sha256.Sum256(data)
	var mu sync.Mutex
	reports := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/device_authorization":
			fmt.Fprint(w, `{"device_code":"dev","user_code":"BCDF-GHJK","verification_uri":"https://collie.test/device","expires_in":600,"interval":5}`)
		case "/oauth/token":
			fmt.Fprint(w, `{"machine_id": 42, "machine_token": "machine-secret", "token_type": "Bearer"}`)
		case "/machine/v1/heartbeat":
			fmt.Fprint(w, `{"bindings_version": 1, "update": {"id": 1, "version": "v0.16.0"}}`)
		case "/machine/v1/updates/1":
			var b bytes.Buffer
			_, _ = b.ReadFrom(r.Body)
			mu.Lock()
			*reports = append(*reports, b.String())
			mu.Unlock()
			fmt.Fprint(w, `{"ok":true}`)
		case "/releases/download/v0.16.0/collie-agent_linux_amd64.tar.gz":
			_, _ = w.Write(data)
		case "/releases/download/v0.16.0/checksums.txt":
			fmt.Fprintf(w, "%s  collie-agent_linux_amd64.tar.gz\n", hex.EncodeToString(sum[:]))
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/v0.16.0", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, reports
}

func useUpdater(t *testing.T, h *harness, srv *httptest.Server) string {
	exe := filepath.Join(t.TempDir(), "collie-agent")
	_ = os.WriteFile(exe, []byte("collie-agent v0.15.0 (linux/amd64)\n"), 0o755)
	h.app.Executable = func() (string, error) { return exe, nil }
	h.app.NewUpdater = func(exe string) *selfupdate.Updater {
		return &selfupdate.Updater{Exe: exe, Current: "v0.15.0", GOOS: "linux", GOARCH: "amd64", ReleasesURL: srv.URL + "/releases",
			BinaryVersion: func(_ context.Context, path string) (string, error) {
				b, err := os.ReadFile(path)
				return string(b), err
			}}
	}
	return exe
}

func TestRunUpdatesAndStartsTheNewBinaryInPlace(t *testing.T) {
	h := newHarness(t, "linux")
	srv, reports := releaseServer(t)
	h.run("pair", "--server", srv.URL)
	exe := useUpdater(t, h, srv)
	exe, _ = filepath.EvalSymlinks(exe)
	var execd []string
	h.app.Argv = []string{"collie-agent", "run", "--service", "--profile", "default"}
	h.app.Exec = func(argv0 string, argv, _ []string) error {
		execd = append([]string{argv0}, argv...)
		return errors.New("exec is a test")
	}
	if code := h.run("run", "--service"); code != exitError {
		t.Fatalf("run = %d: %s", code, h.err)
	}
	want := []string{exe, exe, "run", "--service", "--profile", "default"}
	if strings.Join(execd, " ") != strings.Join(want, " ") {
		t.Errorf("exec = %q, want %q", execd, want)
	}
	if b, _ := os.ReadFile(exe); !strings.Contains(string(b), "v0.16.0") {
		t.Errorf("binary = %q", b)
	}
	if b, _ := os.ReadFile(exe + ".prev"); !strings.Contains(string(b), "v0.15.0") {
		t.Errorf("prev = %q", b)
	}
	got := strings.Join(*reports, "\n")
	if !strings.Contains(got, `"status":"downloading"`) || !strings.Contains(got, `"status":"installed"`) || !strings.Contains(got, `"to_version":"v0.16.0"`) {
		t.Errorf("reports:\n%s", got)
	}
}

func TestUpdateCommand(t *testing.T) {
	h := newHarness(t, "linux")
	srv, _ := releaseServer(t)
	exe := useUpdater(t, h, srv)
	if code := h.run("update", "--profile", "work"); code != 0 {
		t.Fatalf("update = %d: %s", code, h.err)
	}
	if b, _ := os.ReadFile(exe); !strings.Contains(string(b), "v0.16.0") {
		t.Errorf("binary = %q", b)
	}
	if out := h.out.String(); !strings.Contains(out, "Installed collie-agent v0.16.0") || !strings.Contains(out, "collie-agent restart --profile work") {
		t.Errorf("output:\n%s", out)
	}
	// Again: the binary on disk already is that release.
	if code := h.run("update", "--version", "v0.16.0"); code != 0 || !strings.Contains(h.out.String(), "already is collie-agent v0.16.0") {
		t.Errorf("second update = %d: %s%s", code, h.out, h.err)
	}
	if code := h.run("update", "--version", "v9.9.9"); code != exitError || !strings.Contains(h.err.String(), "download: ") {
		t.Errorf("missing release = %d: %s", code, h.err)
	}
}
