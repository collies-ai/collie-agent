package discovery

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAgyIsAKnownAgent(t *testing.T) {
	if !slices.Contains(KnownAgents, Agy) {
		t.Fatalf("KnownAgents %v has no agy", KnownAgents)
	}
	if got := AgentLabel(Agy); got != "Antigravity" {
		t.Errorf("label %q", got)
	}
	if got := InstallCommand(Agy); got != "curl -fsSL https://antigravity.google/cli/install.sh | bash" {
		t.Errorf("install %q", got)
	}
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("SSH_TTY", "")
	t.Setenv("DISPLAY", ":0")
	if got := LoginCommand(Agy); got != "agy login" {
		t.Errorf("login %q", got)
	}
	t.Setenv("SSH_CONNECTION", "10.0.0.2 5000 10.0.0.1 22")
	if got := LoginCommand(Agy); got != "agy login --no-browser" {
		t.Errorf("login over SSH %q", got)
	}
	fakeAgent(t, "agy", `echo "1.6.1"`)
	if got := FindAgents(context.Background()); len(got) != 1 || got[0].Name != Agy || got[0].Version != "1.6.1" {
		t.Errorf("found %+v", got)
	}
}

// What agy 1.6.1 prints (T4437): exit 0 "Signed in as … (Google OAuth)." or exit 1 "Error: not signed in; run 'agy
// login' to sign in". It reads the file token store only when it believes it runs over SSH.
func TestAgyLogin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_CONNECTION", "")
	os.Unsetenv("SSH_CONNECTION")
	os.Unsetenv("SSH_CLIENT")
	os.Unsetenv("SSH_TTY")
	const script = `[ "$1 $2" = "login --status" ] || exit 9
if [ -f "$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified" ] && [ -z "$SSH_CONNECTION" ]; then echo "Error: not signed in; run 'agy login' to sign in"; exit 1; fi
if [ -f "$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified" ] || [ -f "$HOME/.gemini/antigravity-unified-session" ]; then echo "Signed in as someone@example.com (Google OAuth)."; exit 0; fi
echo "Error: not signed in; run 'agy login' to sign in"; exit 1`
	fakeAgent(t, "agy", script)
	got := CheckLogin(context.Background(), Agy)
	if got.Status != LoginFailed || strings.Contains(got.Message, "@") {
		t.Errorf("signed out: %+v", got)
	}

	// A keychain sign-in (macOS): only the marker.
	write(t, filepath.Join(home, ".gemini", "antigravity-unified-session"), "")
	if got := CheckLogin(context.Background(), Agy); got.Status != LoginOK || got.Message != "" {
		t.Errorf("keychain sign-in: %+v", got)
	}

	// A sign-in made over SSH: the file store, which agy reads only with SSH_CONNECTION.
	os.Remove(filepath.Join(home, ".gemini", "antigravity-unified-session"))
	write(t, filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token-unified"), "{}")
	if got := CheckLogin(context.Background(), Agy); got.Status != LoginOK {
		t.Errorf("file store sign-in: %+v", got)
	}

	fakeAgent(t, "agy", `echo "surprise"`)
	if got := CheckLogin(context.Background(), Agy); got.Status != LoginUnknown {
		t.Errorf("an answer it cannot read: %+v", got)
	}
}

func TestAgyLoginFilesAndEnv(t *testing.T) {
	home := t.TempDir()
	for _, f := range []string{
		".gemini/antigravity-unified-session",
		".gemini/antigravity-cli/antigravity-oauth-token-unified",
		".gemini/antigravity-cli/antigravity-unified-session",
		".gemini/antigravity-cli/mcp-oauth-tokens.json", // the MCP servers' tokens: never copied
		".gemini/oauth_creds.json",                      // Gemini CLI's
		".gemini/config/mcp_config.json",
	} {
		write(t, filepath.Join(home, f), "x")
	}
	files, fileStore := AgyLoginFiles(home)
	want := []string{".gemini/antigravity-unified-session", ".gemini/antigravity-cli/antigravity-oauth-token-unified", ".gemini/antigravity-cli/antigravity-unified-session"}
	slices.Sort(files)
	slices.Sort(want)
	if !slices.Equal(files, want) || !fileStore {
		t.Errorf("files %v (file store %v), want %v", files, fileStore, want)
	}

	env := AgyEnv([]string{"HOME=/home/jose", "PATH=/bin"}, "/sessions/1/agy/home", true)
	if !slices.Equal(env, []string{"PATH=/bin", "HOME=/sessions/1/agy/home", "SSH_CONNECTION=127.0.0.1 1 127.0.0.1 22"}) {
		t.Errorf("env %v", env)
	}
	env = AgyEnv([]string{"HOME=/home/jose", "SSH_TTY=/dev/pts/1"}, "/h", true)
	if !slices.Equal(env, []string{"SSH_TTY=/dev/pts/1", "HOME=/h"}) {
		t.Errorf("env over ssh %v", env)
	}
	if env := AgyEnv([]string{"HOME=/home/jose"}, "/h", false); !slices.Equal(env, []string{"HOME=/h"}) {
		t.Errorf("keychain env %v", env)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
