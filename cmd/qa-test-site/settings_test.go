package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSettings(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // whatever the umask
		t.Fatal(err)
	}
	return path
}

const goodSettings = `{"send_with":"smtp","token":"` + testToken + `","sender":"QA@sender.example","recipients":["Trial-A@poimo.example"]}`

func TestReadSettings(t *testing.T) {
	s, err := readSettings(writeSettings(t, goodSettings, 0o600))
	if err != nil {
		t.Fatal(err)
	}
	if s.SMTPHost != "smtp.mx.cloudflare.net" || s.SMTPUser != "api_token" || newMailer(s).smtpAddr != "smtp.mx.cloudflare.net:465" {
		t.Errorf("defaults: %q, %q", s.SMTPHost, s.SMTPUser)
	}
	if s.Sender != "qa@sender.example" || !s.allows(testTo) || s.allows("trial-b@poimo.example") {
		t.Errorf("addresses: %q, %q", s.Sender, s.Recipients)
	}

	for _, mode := range []os.FileMode{0o640, 0o604, 0o620, 0o610} {
		// The site does not start, nor does it send the test email.
		path := writeSettings(t, goodSettings, mode)
		for _, args := range [][]string{{"-settings", path}, {"send-test", "-settings", path, "-to", testTo}} {
			if err := run(args, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "chmod 600") {
				t.Errorf("%v with %v: %v", args, mode, err)
			}
		}
	}

	for name, content := range map[string]string{
		"no way to send":   strings.Replace(goodSettings, "smtp", "", 1),
		"no account":       strings.Replace(goodSettings, "smtp", "https", 1),
		"no token":         strings.Replace(goodSettings, testToken, "", 1),
		"no recipients":    strings.Replace(goodSettings, `"Trial-A@poimo.example"`, "", 1),
		"a named address":  strings.Replace(goodSettings, "Trial-A@poimo.example", "A <a@poimo.example>", 1),
		"a second header":  strings.Replace(goodSettings, "QA@sender.example", `qa@sender.example\r\nBcc: a@poimo.example`, 1),
		"an unknown field": strings.Replace(goodSettings, "send_with", "sendwith", 1),
		"two of them":      goodSettings + goodSettings,
		"not JSON":         testToken,
	} {
		_, err := readSettings(writeSettings(t, content, 0o600))
		if err == nil || strings.Contains(err.Error(), testToken) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSendTestRefusesUnlisted(t *testing.T) {
	path := writeSettings(t, goodSettings, 0o600)
	if err := run([]string{"send-test", "-settings", path, "-to", "other@poimo.example"}, &bytes.Buffer{}); err != errNotAllowed {
		t.Errorf("err = %v", err)
	}
}

func TestOpenStoreRefusesAnotherFile(t *testing.T) {
	path := writeSettings(t, "not accounts", 0o600)
	if _, err := openStore(path); err == nil {
		t.Error("opened")
	}
	if kept, _ := os.ReadFile(path); string(kept) != "not accounts" {
		t.Errorf("the file now holds %q", kept)
	}
}
