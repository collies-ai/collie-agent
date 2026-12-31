package site

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSiteOfAPage(t *testing.T) {
	for address, want := range map[string]Site{
		"https://app.example.com/login?x=1": "example.com",
		"https://example.com":               "example.com",
		"https://a.b.shop.co.uk":            "shop.co.uk",
		// Shared hosting: every customer is a site.
		"https://a.vercel.app":           "a.vercel.app",
		"https://deep.a.vercel.app":      "a.vercel.app",
		"https://someone.github.io/repo": "someone.github.io",
		"https://x.pages.dev":            "x.pages.dev",
		"https://vercel.app":             "vercel.app",
		// The ways one name can be written.
		"HTTPS://A.Vercel.App":     "a.vercel.app",
		"https://APP.Example.COM":  "example.com",
		"https://app.example.com.": "example.com",
		"https://a.vercel.app.":    "a.vercel.app",
		// Names that are not ASCII, in the form browsers have and as people write them.
		"https://app.xn--55qx5d.cn":     "app.xn--55qx5d.cn",
		"https://a.app.xn--55qx5d.cn":   "app.xn--55qx5d.cn",
		"https://app.公司.cn":             "app.xn--55qx5d.cn",
		"https://www.bücher.example.de": "example.de",
		"https://www.Bücher.de":         "xn--bcher-kva.de",
		// Wildcards and their exceptions.
		"https://a.b.shop.ck": "b.shop.ck",
		"https://a.www.ck":    "www.ck",
		// An ending the list does not have: only that host.
		"https://a.b.corp": "a.b.corp",
		"https://nas":      "nas",
		// This machine and IP addresses: only that host and port.
		"http://localhost:3000":       "localhost:3000",
		"http://localhost":            "localhost:80",
		"https://LOCALHOST.":          "localhost:443",
		"http://shop.localhost:3000":  "shop.localhost:3000",
		"http://127.0.0.1:3000":       "127.0.0.1:3000",
		"http://[::1]:3000":           "[::1]:3000",
		"https://192.168.1.5":         "192.168.1.5:443",
		"https://192.168.1.5:8443":    "192.168.1.5:8443",
		"https://[2001:DB8::1]:8443/": "[2001:db8::1]:8443",
	} {
		if got, err := OfPage(address); err != nil || got != want {
			t.Errorf("%s: %q, %v, want %q", address, got, err, want)
		}
	}
	for _, address := range []string{"http://example.com", "http://192.168.1.5:3000", "http://nas", "http://localhost.example.com"} {
		if got, err := OfPage(address); err != ErrNotSecure {
			t.Errorf("%s: %q, %v", address, got, err)
		}
	}
	for _, address := range []string{"", "about:blank", "about:srcdoc", "null", "data:text/html,x", "javascript:1", "file:///etc/passwd", "blob:https://example.com/1",
		"https://", "https://.", "https://a..example.com", "https://example.com..", "https://ex ample.com", "https:example.com", "https://exa%6dple.com%2f"} {
		if got, err := OfPage(address); err == nil {
			t.Errorf("%s is %q", address, got)
		}
	}
}

func TestSiteAPersonMeans(t *testing.T) {
	for written, want := range map[string]Site{
		"example.net": "example.net", "login.example.net": "example.net", "https://login.example.net/a": "example.net",
		"http://staging.example.com": "example.com", "localhost:3000": "localhost:3000", "localhost": "localhost:80", "10.0.0.5:8443": "10.0.0.5:8443",
		"10.0.0.5": "10.0.0.5:443", "tenant.eu.auth0.com": "auth0.com",
	} {
		if got, err := Of(written); err != nil || got != want {
			t.Errorf("%s: %q, %v, want %q", written, got, err, want)
		}
	}
	for _, written := range []string{"", "ftp://example.net", "two words", "/path"} {
		if got, err := Of(written); err == nil {
			t.Errorf("%q is %q", written, got)
		}
	}
	for address, want := range map[string]bool{"https://example.com": true, "http://localhost:3000": true, "http://127.0.0.1": true, "http://example.com": false, "http://10.0.0.5": false, "x": false} {
		if Secure(address) != want {
			t.Errorf("Secure(%s) = %v", address, !want)
		}
	}
}

func TestTheReposListIsGood(t *testing.T) {
	b, err := os.ReadFile(keptList)
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(b); err != nil {
		t.Error(err)
	}
	text := string(b)
	for name, bad := range map[string]string{
		"empty": "", "a web page": "<html>502</html>", "cut": text[:len(text)/2], "cut in the private section": text[:len(text)-3000],
		"no private section": text[:strings.Index(text, "// ===BEGIN PRIVATE")],
		"a rule gone":        strings.Replace(text, "\nvercel.app\n", "\n", 1),
	} {
		if Check([]byte(bad)) == nil {
			t.Errorf("%s: taken as a list", name)
		}
	}
}

// The release step: the newest list, else the repo's copy with a warning, else no release.
func TestRefreshingTheListForARelease(t *testing.T) {
	good, err := os.ReadFile(keptList)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "check-ignore", refreshedList).CombinedOutput(); err != nil {
		t.Errorf("git does not ignore %s, so GoReleaser would refuse the tree: %v %s", refreshedList, err, out)
	}
	for name, c := range map[string]struct {
		status          int
		served, kept    string
		ok, new, warned bool
	}{
		"downloaded":                  {200, string(good) + "// newer\n", string(good), true, true, false},
		"the download fails":          {503, "", string(good), true, false, true},
		"the download is not a list":  {200, "<html>", string(good), true, false, true},
		"it fails and no good copy":   {503, "", "// nothing", false, false, false},
		"not a list and no good copy": {200, "<html>", "", false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.served))
			}))
			defer s.Close()
			dir := t.TempDir()
			kept, refreshed := filepath.Join(dir, "public_suffix_list.dat"), filepath.Join(dir, "refreshed.dat")
			for path, text := range map[string]string{kept: c.kept, refreshed: "left by another release"} {
				if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", "../../scripts/refresh-suffix-list.sh")
			cmd.Env = append(os.Environ(), "SUFFIX_LIST_URL="+s.URL, "SUFFIX_LIST_DIR="+dir, "SUFFIX_LIST_RETRIES=0")
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.ok {
				t.Errorf("it ended with %v:\n%s", err, out)
			}
			if strings.Contains(string(out), "::warning") != c.warned {
				t.Errorf("warned: %v\n%s", !c.warned, out)
			}
			b, err := os.ReadFile(refreshed)
			if c.new && string(b) != c.served || !c.new && !os.IsNotExist(err) {
				t.Errorf("refreshed.dat: %d bytes, %v", len(b), err)
			}
		})
	}
}

func TestHost(t *testing.T) {
	for in, want := range map[string]string{
		"https://Staging.Example.com./login": "staging.example.com", "app.example.com": "app.example.com", "https://a.example.com:443/": "a.example.com",
		"https://a.example.com:8443": "a.example.com:8443", "http://localhost:3000/x": "localhost:3000", "localhost:3000": "localhost:3000", "https://127.0.0.1": "127.0.0.1:443",
		"ftp://a.example.com": "", "": "", "not a host": "",
	} {
		if got, err := Host(in); got != want || (err == nil) != (want != "") {
			t.Errorf("Host(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}
