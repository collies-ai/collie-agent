package selfupdate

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
	"sync/atomic"
	"testing"
)

// The fake binaries are text files holding what `<binary> version` prints: BinaryVersion reads them.
func readVersion(_ context.Context, path string) (string, error) {
	b, err := os.ReadFile(path)
	return string(b), err
}

func archive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

type release struct {
	srv       *httptest.Server
	downloads atomic.Int32
}

// newRelease serves tag's archive for linux/amd64 and its checksums.txt (sum overrides the archive's checksum).
func newRelease(t *testing.T, tag string, binary string, sum string) *release {
	t.Helper()
	data := archive(t, map[string]string{"README.md": "readme", "poimo-agent": binary, "LICENSE": "x"})
	if sum == "" {
		h := sha256.Sum256(data)
		sum = hex.EncodeToString(h[:])
	}
	r := &release{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/releases/download/" + tag + "/poimo-agent_linux_amd64.tar.gz":
			r.downloads.Add(1)
			w.Write(data)
		case "/releases/download/" + tag + "/checksums.txt":
			fmt.Fprintf(w, "0000  poimo-agent_darwin_arm64.tar.gz\n%s  poimo-agent_linux_amd64.tar.gz\n", sum)
		case "/releases/latest":
			http.Redirect(w, req, "/releases/tag/"+tag, http.StatusFound)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func installed(t *testing.T, current string) (dir, exe string) {
	t.Helper()
	dir = t.TempDir()
	exe = filepath.Join(dir, "poimo-agent")
	if err := os.WriteFile(exe, []byte("poimo-agent "+current+" (linux/amd64)\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, exe
}

func updater(exe string, r *release) *Updater {
	return &Updater{Exe: exe, Current: "v0.15.0", GOOS: "linux", GOARCH: "amd64", ReleasesURL: r.srv.URL + "/releases", BinaryVersion: readVersion}
}

func content(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// leftovers lists the files of dir besides the binary, its .prev and the update lock.
func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		switch e.Name() {
		case "poimo-agent", "poimo-agent.prev", ".poimo-agent.update.lock":
		default:
			out = append(out, e.Name())
		}
	}
	return out
}

func TestInstallReplacesTheBinaryAndKeepsThePreviousOne(t *testing.T) {
	r := newRelease(t, "v0.16.0", "poimo-agent v0.16.0 (linux/amd64)\n", "")
	dir, exe := installed(t, "v0.15.0")
	res, err := updater(exe, r).Install(context.Background(), "v0.16.0")
	if err != nil {
		t.Fatalf("Install = %v", err)
	}
	if res.AlreadyInstalled {
		t.Error("AlreadyInstalled after a download")
	}
	if got := content(t, exe); !strings.Contains(got, "v0.16.0") {
		t.Errorf("binary = %q", got)
	}
	if got := content(t, exe+".prev"); !strings.Contains(got, "v0.15.0") {
		t.Errorf("prev = %q", got)
	}
	if fi, _ := os.Stat(exe); fi.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v", fi.Mode())
	}
	if l := leftovers(t, dir); len(l) != 0 {
		t.Errorf("left in the install dir: %v", l)
	}
}

func TestInstallFailuresLeaveTheBinaryUntouched(t *testing.T) {
	cases := []struct {
		name   string
		tag    string // the tag served
		binary string
		sum    string
		reason string
	}{
		{"404 while the release uploads", "v0.17.0", "poimo-agent v0.16.0", "", ReasonDownload},
		{"checksum mismatch", "v0.16.0", "poimo-agent v0.16.0", strings.Repeat("ab", 32), ReasonChecksum},
		{"binary of another version", "v0.16.0", "poimo-agent v0.14.0", "", ReasonVersionCheck},
		{"binary that does not run", "v0.16.0", "garbage", "", ReasonVersionCheck},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRelease(t, c.tag, c.binary, c.sum)
			dir, exe := installed(t, "v0.15.0")
			_, err := updater(exe, r).Install(context.Background(), "v0.16.0")
			var e *Error
			if !errors.As(err, &e) || e.Reason != c.reason {
				t.Fatalf("Install = %v, want reason %s", err, c.reason)
			}
			if !strings.HasPrefix(err.Error(), c.reason+": ") {
				t.Errorf("error %q does not start with its reason", err)
			}
			if got := content(t, exe); !strings.Contains(got, "v0.15.0") {
				t.Errorf("binary changed: %q", got)
			}
			if _, err := os.Stat(exe + ".prev"); err == nil {
				t.Error("a .prev was written for a failed update")
			}
			if l := leftovers(t, dir); len(l) != 0 {
				t.Errorf("left in the install dir: %v", l)
			}
		})
	}
}

func TestInstallSkipsTheDownloadWhenTheVersionIsAlreadyOnDisk(t *testing.T) {
	r := newRelease(t, "v0.16.0", "poimo-agent v0.16.0", "")
	_, exe := installed(t, "v0.16.0") // another profile updated the shared binary
	res, err := updater(exe, r).Install(context.Background(), "v0.16.0")
	if err != nil || !res.AlreadyInstalled {
		t.Fatalf("Install = %+v, %v", res, err)
	}
	if n := r.downloads.Load(); n != 0 {
		t.Errorf("downloaded %d times", n)
	}
}

func TestInstallRefusesWhatIsNotATag(t *testing.T) {
	r := newRelease(t, "v0.16.0", "poimo-agent v0.16.0", "")
	_, exe := installed(t, "v0.15.0")
	for _, tag := range []string{"latest", "v1/../../x", ""} {
		if _, err := updater(exe, r).Install(context.Background(), tag); ReasonOf(err) != ReasonDownload {
			t.Errorf("Install(%q) = %v", tag, err)
		}
	}
}

func TestInstallIntoAFolderItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	r := newRelease(t, "v0.16.0", "poimo-agent v0.16.0", "")
	dir, exe := installed(t, "v0.15.0")
	os.Chmod(dir, 0o555)
	defer os.Chmod(dir, 0o755)
	_, err := updater(exe, r).Install(context.Background(), "v0.16.0")
	if ReasonOf(err) != ReasonNotWritable {
		t.Fatalf("Install = %v", err)
	}
}

func TestSupport(t *testing.T) {
	_, exe := installed(t, "v0.15.0")
	if ok, reason := Support("v0.15.0", "linux", exe); !ok {
		t.Errorf("release in a writable folder: unsupported (%s)", reason)
	}
	for _, c := range []struct{ name, version, goos, exe string }{
		{"dev build", "dev", "linux", exe},
		{"windows", "v0.15.0", "windows", exe},
		{"nix", "v0.15.0", "linux", "/nix/store/abc-poimo-agent/bin/poimo-agent"},
		{"homebrew cellar", "v0.15.0", "darwin", "/usr/local/Cellar/poimo-agent/0.15.0/bin/poimo-agent"},
		{"homebrew", "v0.15.0", "darwin", "/opt/homebrew/bin/poimo-agent"},
		{"unknown path", "v0.15.0", "linux", ""},
	} {
		if ok, reason := Support(c.version, c.goos, c.exe); ok || reason == "" {
			t.Errorf("%s: Support = %v, %q", c.name, ok, reason)
		}
	}
	if os.Geteuid() != 0 {
		dir := filepath.Dir(exe)
		os.Chmod(dir, 0o555)
		defer os.Chmod(dir, 0o755)
		if ok, reason := Support("v0.15.0", "linux", exe); ok || !strings.Contains(reason, "cannot write") {
			t.Errorf("unwritable folder: Support = %v, %q", ok, reason)
		}
	}
}

func TestLatest(t *testing.T) {
	r := newRelease(t, "v0.16.0", "", "")
	got, err := (&Updater{ReleasesURL: r.srv.URL + "/releases"}).Latest(context.Background())
	if err != nil || got != "v0.16.0" {
		t.Fatalf("Latest = %q, %v", got, err)
	}
}

func TestVersionOf(t *testing.T) {
	for in, want := range map[string]string{"poimo-agent v0.16.0 (linux/amd64)\n": "v0.16.0", "poimo-agent dev (darwin/arm64)": "dev", "other v1": "", "": ""} {
		if got := VersionOf(in); got != want {
			t.Errorf("VersionOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// Goal 255: a binary that answers as collie-agent (run under its old name) is still a poimo-agent release, and an
// archive from before the rename still has a binary in it.
func TestVersionOfAcceptsBothNames(t *testing.T) {
	for out, want := range map[string]string{
		"poimo-agent v0.30.0 (linux/amd64)\n":  "v0.30.0",
		"collie-agent v0.30.0 (linux/amd64)\n": "v0.30.0",
		"something v0.30.0\n":                  "",
	} {
		if got := VersionOf(out); got != want {
			t.Errorf("VersionOf(%q) = %q, want %q", out, got, want)
		}
	}
}
