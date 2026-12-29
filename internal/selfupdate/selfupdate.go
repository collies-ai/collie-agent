// Package selfupdate replaces the poimo-agent binary with a release from GitHub: what install.sh does, in Go. It
// downloads poimo-agent_<os>_<arch>.tar.gz and checksums.txt of one pinned tag, verifies the SHA-256, stages the binary
// next to the running one, checks that the staged binary prints the expected version, keeps the old one as
// poimo-agent.prev and renames the new one over it. Any failure before the rename leaves the old binary in place.
package selfupdate

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// DefaultReleasesURL is where poimo-agent's releases are published.
// POIMO_AGENT_RELEASES_URL (or COLLIE_AGENT_RELEASES_URL) overrides it (a local
// test server serving <base>/download/<tag>/<file> and <base>/latest).
const DefaultReleasesURL = "https://github.com/poimo-ai/poimo-agent/releases"

// BinaryName is the name of the binary inside the release archive.
const BinaryName = "poimo-agent"

// LegacyBinaryName is the binary's name before the rename (goal 255). Releases also publish
// collie-agent_<os>_<arch>.tar.gz with a collie-agent binary inside, which is what updaters from before the rename
// download; a binary run under this name prints it in `version`, which is what they check.
const LegacyBinaryName = "collie-agent"

// Reasons an update fails, as collie's contract names them (POST /machine/v1/updates/:id error).
const (
	ReasonDownload        = "download"
	ReasonChecksum        = "checksum"
	ReasonNotWritable     = "not_writable"
	ReasonReplace         = "replace"
	ReasonVersionCheck    = "version_check"
	ReasonSessionsRunning = "sessions_running"
)

// Error is a failed update: Reason is one of the Reason* constants, Err what happened.
type Error struct {
	Reason string
	Err    error
}

func (e *Error) Error() string { return e.Reason + ": " + e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

func fail(reason string, format string, args ...any) *Error {
	return &Error{Reason: reason, Err: fmt.Errorf(format, args...)}
}

// ReasonOf is the reason of a failed update (replace for an error that is not an *Error).
func ReasonOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ReasonReplace
}

// Support says whether a binary of this version at exe can replace itself, and why not. It is false for a `dev` build,
// an OS other than macOS and Linux, a package-manager install (Nix, Homebrew) and a folder it cannot write to.
func Support(currentVersion, goos, exe string) (bool, string) {
	switch {
	case currentVersion == "" || currentVersion == "dev":
		return false, "dev build: install a release to update it from collie"
	case goos != "darwin" && goos != "linux":
		return false, "poimo-agent updates itself only on macOS and Linux"
	case exe == "":
		return false, "the path of the running binary is unknown"
	}
	if pm := packageManager(exe); pm != "" {
		return false, "installed by " + pm + ": update it with " + pm
	}
	f, err := os.CreateTemp(filepath.Dir(exe), ".poimo-agent-probe-*")
	if err != nil {
		return false, "cannot write to " + filepath.Dir(exe)
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return true, ""
}

func packageManager(exe string) string {
	switch {
	case strings.HasPrefix(exe, "/nix/store/"):
		return "Nix"
	case strings.Contains(exe, "/Cellar/"), strings.HasPrefix(exe, "/opt/homebrew/"), strings.Contains(exe, "/.linuxbrew/"), strings.HasPrefix(exe, "/home/linuxbrew/"):
		return "Homebrew"
	}
	return ""
}

// Updater installs a release over Exe.
type Updater struct {
	// Exe is the binary to replace, resolved (no symlinks) once at startup.
	Exe string
	// Current is the running version (version.Version).
	Current      string
	GOOS, GOARCH string
	// ReleasesURL is DefaultReleasesURL unless a test or COLLIE_AGENT_RELEASES_URL says otherwise.
	ReleasesURL string
	HTTP        *http.Client
	// BinaryVersion runs `<path> version` and returns its output; tests replace it.
	BinaryVersion func(ctx context.Context, path string) (string, error)
	// LockWait is how long Install waits for another profile's update to finish (default 5 minutes).
	LockWait time.Duration
}

// Support says whether Exe can replace itself (see the Support function).
func (u *Updater) Support() (bool, string) { return Support(u.Current, u.GOOS, u.Exe) }

// Result is what Install did.
type Result struct {
	// AlreadyInstalled says the binary on disk already was that version (another profile updated it): nothing was
	// downloaded.
	AlreadyInstalled bool
}

func (u *Updater) releasesURL() string {
	if u.ReleasesURL != "" {
		return strings.TrimRight(u.ReleasesURL, "/")
	}
	return DefaultReleasesURL
}

func (u *Updater) client() *http.Client {
	if u.HTTP != nil {
		return u.HTTP
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (u *Updater) binaryVersion(ctx context.Context, path string) (string, error) {
	if u.BinaryVersion != nil {
		return u.BinaryVersion(ctx, path)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").Output()
	return string(out), err
}

// VersionOf reads the tag from `poimo-agent version` output ("poimo-agent v0.16.0 (linux/amd64)"), or from a binary
// that still answers as collie-agent.
func VersionOf(output string) string {
	fields := strings.Fields(output)
	if len(fields) >= 2 && (fields[0] == BinaryName || fields[0] == LegacyBinaryName) {
		return fields[1]
	}
	return ""
}

// Archive is the release archive's name for this OS and CPU.
func (u *Updater) Archive() string {
	return fmt.Sprintf("%s_%s_%s.tar.gz", BinaryName, u.GOOS, u.GOARCH)
}

// Install puts release tag over Exe. Errors are *Error; on any of them Exe is untouched.
func (u *Updater) Install(ctx context.Context, tag string) (Result, error) {
	if !strings.HasPrefix(tag, "v") || strings.ContainsAny(tag, "/\\ ") {
		return Result{}, fail(ReasonDownload, "not a release tag: %q", tag)
	}
	dir := filepath.Dir(u.Exe)
	unlock, err := u.lock(ctx, dir)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	// Another profile sharing this binary may have installed it already: only the restart is left.
	if out, err := u.binaryVersion(ctx, u.Exe); err == nil && VersionOf(out) == tag {
		return Result{AlreadyInstalled: true}, nil
	}

	tmp, err := os.MkdirTemp("", "poimo-agent-update-")
	if err != nil {
		return Result{}, fail(ReasonDownload, "creating a temporary folder: %v", err)
	}
	defer os.RemoveAll(tmp)
	base := u.releasesURL() + "/download/" + tag + "/"
	archive := filepath.Join(tmp, u.Archive())
	if err := u.download(ctx, base+u.Archive(), archive); err != nil {
		return Result{}, err
	}
	sums := filepath.Join(tmp, "checksums.txt")
	if err := u.download(ctx, base+"checksums.txt", sums); err != nil {
		return Result{}, err
	}
	if err := verify(archive, u.Archive(), sums); err != nil {
		return Result{}, err
	}

	staged, err := os.CreateTemp(dir, ".poimo-agent.*")
	if err != nil {
		return Result{}, fail(ReasonNotWritable, "cannot write to %s: %v", dir, err)
	}
	stagedPath := staged.Name()
	keep := false
	defer func() {
		if !keep {
			os.Remove(stagedPath)
		}
	}()
	if err := extract(archive, staged); err != nil {
		staged.Close()
		return Result{}, err
	}
	if err := staged.Close(); err != nil {
		return Result{}, fail(ReasonReplace, "writing %s: %v", stagedPath, err)
	}
	if err := os.Chmod(stagedPath, 0o755); err != nil {
		return Result{}, fail(ReasonReplace, "chmod %s: %v", stagedPath, err)
	}
	// A binary that does not start (or is another version) must never replace a working one.
	out, err := u.binaryVersion(ctx, stagedPath)
	if err != nil {
		return Result{}, fail(ReasonVersionCheck, "the downloaded binary does not run: %v", err)
	}
	if got := VersionOf(out); got != tag {
		return Result{}, fail(ReasonVersionCheck, "the downloaded binary says %q, expected %s", strings.TrimSpace(out), tag)
	}
	if err := backup(u.Exe, dir); err != nil {
		return Result{}, err
	}
	if err := os.Rename(stagedPath, u.Exe); err != nil {
		return Result{}, fail(ReasonReplace, "replacing %s: %v", u.Exe, err)
	}
	keep = true
	return Result{}, nil
}

// lock takes the install folder's update lock, so two profiles sharing the binary never update it at once. The OS
// releases it if the process dies.
func (u *Updater) lock(ctx context.Context, dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, ".poimo-agent.update.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fail(ReasonNotWritable, "cannot write to %s: %v", dir, err)
	}
	wait := u.LockWait
	if wait <= 0 {
		wait = 5 * time.Minute
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			f.Close()
			return nil, fail(ReasonReplace, "another poimo-agent is updating %s: %v", dir, err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fail(ReasonReplace, "%v", ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (u *Updater) download(ctx context.Context, url, to string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fail(ReasonDownload, "%v", err)
	}
	resp, err := u.client().Do(req)
	if err != nil {
		return fail(ReasonDownload, "%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// A 404 right after a release is published: its files may still be uploading.
		return fail(ReasonDownload, "%s answered HTTP %d", url, resp.StatusCode)
	}
	f, err := os.Create(to)
	if err != nil {
		return fail(ReasonDownload, "%v", err)
	}
	defer f.Close()
	// The binary is ~10 MB; 200 MB is far beyond any real release and keeps a broken server from filling the disk.
	if _, err := io.Copy(f, io.LimitReader(resp.Body, 200<<20)); err != nil {
		return fail(ReasonDownload, "downloading %s: %v", url, err)
	}
	return nil
}

// verify checks the archive's SHA-256 against its line in checksums.txt ("<sha256>  <name>").
func verify(archive, name, sums string) error {
	b, err := os.ReadFile(sums)
	if err != nil {
		return fail(ReasonChecksum, "%v", err)
	}
	expected := ""
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && (f[1] == name || f[1] == "*"+name) {
			expected = strings.ToLower(f[0])
		}
	}
	if expected == "" {
		return fail(ReasonChecksum, "checksums.txt has no entry for %s", name)
	}
	f, err := os.Open(archive)
	if err != nil {
		return fail(ReasonChecksum, "%v", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fail(ReasonChecksum, "%v", err)
	}
	if actual := hex.EncodeToString(h.Sum(nil)); actual != expected {
		return fail(ReasonChecksum, "%s does not match checksums.txt (expected %s, got %s)", name, expected, actual)
	}
	return nil
}

// extract writes the archive's poimo-agent binary (and nothing else) to w. An archive with a collie-agent binary
// instead (a release from before the rename, installed on purpose with --version) works too.
func extract(archive string, w io.Writer) error {
	f, err := os.Open(archive)
	if err != nil {
		return fail(ReasonDownload, "%v", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fail(ReasonDownload, "reading the archive: %v", err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return fail(ReasonDownload, "the archive has no %s", BinaryName)
		}
		if err != nil {
			return fail(ReasonDownload, "reading the archive: %v", err)
		}
		if name := filepath.Clean(h.Name); h.Typeflag != tar.TypeReg || (name != BinaryName && name != LegacyBinaryName) {
			continue
		}
		if _, err := io.Copy(w, io.LimitReader(tr, 200<<20)); err != nil {
			return fail(ReasonNotWritable, "writing the binary: %v", err)
		}
		return nil
	}
}

// backup copies the running binary to poimo-agent.prev (replaced in one step), for a manual rollback.
func backup(exe, dir string) error {
	src, err := os.Open(exe)
	if err != nil {
		return fail(ReasonReplace, "reading %s: %v", exe, err)
	}
	defer src.Close()
	tmp, err := os.CreateTemp(dir, ".poimo-agent.prev.*")
	if err != nil {
		return fail(ReasonNotWritable, "cannot write to %s: %v", dir, err)
	}
	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return fail(ReasonReplace, "copying %s: %v", exe, err)
	}
	tmp.Close()
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		os.Remove(tmp.Name())
		return fail(ReasonReplace, "%v", err)
	}
	if err := os.Rename(tmp.Name(), exe+".prev"); err != nil {
		os.Remove(tmp.Name())
		return fail(ReasonReplace, "keeping %s.prev: %v", exe, err)
	}
	return nil
}

// maxLatestRedirects is how many redirects Latest follows before the one that names the tag.
const maxLatestRedirects = 5

// Latest asks the releases page which tag is the latest release: GitHub redirects <base>/latest to
// <base>/tag/<tag>. After the repo is renamed, its old address redirects to the new one's /latest first, so it follows
// redirects until one names a tag.
func (u *Updater) Latest(ctx context.Context) (string, error) {
	c := *u.client()
	tag := ""
	c.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if dir, last := path.Split(next.URL.Path); strings.HasSuffix(dir, "/tag/") {
			tag = last
			return http.ErrUseLastResponse
		}
		if len(via) >= maxLatestRedirects {
			return fmt.Errorf("more than %d redirects", maxLatestRedirects)
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.releasesURL()+"/latest", nil)
	if err != nil {
		return "", err
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if tag == "" {
		return "", fmt.Errorf("cannot tell the latest release from %s (HTTP %d)", u.releasesURL()+"/latest", resp.StatusCode)
	}
	return tag, nil
}
