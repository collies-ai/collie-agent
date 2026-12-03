package discovery

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGh puts a gh script in PATH (through LookPath) that runs body.
func fakeGh(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gh")
	writeFile(t, path, "#!/bin/sh\n"+body+"\n")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	old := LookPath
	LookPath = func(string) (string, error) { return path, nil }
	t.Cleanup(func() { LookPath = old })
}

func TestCheckGhFindsTheStackExtension(t *testing.T) {
	fakeGh(t, `case "$1" in
--version) echo "gh version 2.83.0 (2026-11-20)" ;;
extension) printf 'gh stack\tgithub/gh-stack\tv0.3.0\n' ;;
esac`)
	c := CheckGh(context.Background())
	if !c.OK() || c.Version != "gh version 2.83.0 (2026-11-20)" || GhHint(c) != "" {
		t.Fatalf("CheckGh = %+v", c)
	}
}

func TestCheckGhWithoutTheStackExtension(t *testing.T) {
	fakeGh(t, `case "$1" in
--version) echo "gh version 2.83.0 (2026-11-20)" ;;
extension) printf 'gh dash\tdlvhdr/gh-dash\tv4.0.0\n' ;;
esac`)
	c := CheckGh(context.Background())
	if c.OK() || c.Error != "" || c.Stack {
		t.Fatalf("CheckGh = %+v", c)
	}
	if h := GhHint(c); !strings.Contains(h, "gh extension install github/gh-stack") {
		t.Fatalf("hint = %q", h)
	}
}

func TestCheckGhWhenExtensionsCannotBeListed(t *testing.T) {
	fakeGh(t, `case "$1" in
--version) echo "gh version 2.83.0" ;;
*) echo "failed to read config: permission denied" >&2; exit 1 ;;
esac`)
	c := CheckGh(context.Background())
	if c.OK() || !strings.Contains(c.Error, "`gh extension list` failed: failed to read config: permission denied") {
		t.Fatalf("CheckGh = %+v", c)
	}
}

func TestCheckGhWithoutGh(t *testing.T) {
	old := LookPath
	LookPath = func(string) (string, error) { return "", errors.New("not found") }
	t.Cleanup(func() { LookPath = old })
	c := CheckGh(context.Background())
	if c.OK() || c.Path != "" || !strings.Contains(c.Error, "not installed") {
		t.Fatalf("CheckGh = %+v", c)
	}
	if h := GhHint(c); !strings.Contains(h, "gh auth login") {
		t.Fatalf("hint = %q", h)
	}
}
