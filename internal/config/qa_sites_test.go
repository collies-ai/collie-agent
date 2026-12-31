package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/site"
)

func TestQASitesAreKeptApartFromTheAccounts(t *testing.T) {
	p := Profile{Name: DefaultProfile, Dir: filepath.Join(t.TempDir(), "p")}
	shop := QAAccount{Project: "shop", AppURL: "https://shop.example.com", Username: "u", Password: "pw"}
	web := shop
	web.Codebase = "web"
	for _, q := range []QAAccount{shop, web} {
		if err := p.SetQAAccount(q); err != nil {
			t.Fatal(err)
		}
	}
	want := func(q QAAccount, want ...site.Site) {
		t.Helper()
		if got, err := p.QASites(q); err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: %v, %v; want %v", q, got, err, want)
		}
	}
	before, _ := os.ReadFile(p.QAPath())
	want(shop)
	for _, s := range []site.Site{"example.net", "localhost:3000", "example.net"} {
		if err := p.AllowQASite(shop, s, true); err != nil {
			t.Fatal(err)
		}
	}
	_ = p.AllowQASite(web, "example.org", true)
	want(shop, "localhost:3000", "example.net")
	want(web, "example.org")
	if fi, err := os.Stat(p.QASitesPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the file: %v, %v", fi, err)
	}
	if after, _ := os.ReadFile(p.QAPath()); string(after) != string(before) {
		t.Errorf("qa.json changed: %s", after)
	}
	// A new password keeps them, as they are the person's; an account that is gone takes its own with it.
	shop.Password = "pw2"
	_ = p.SetQAAccount(shop)
	want(shop, "localhost:3000", "example.net")
	_ = p.AllowQASite(shop, "localhost:3000", false)
	want(shop, "example.net")
	if _, err := p.RemoveQAAccount("shop", ""); err != nil {
		t.Fatal(err)
	}
	want(shop)
	want(web, "example.org")

	// A broken file allows nothing, and says which one it is.
	_ = os.WriteFile(p.QASitesPath(), []byte(`{"accounts":[{"project":"shop","sites":["not a site"]}]}`), 0o600)
	if got, err := p.QASites(shop); err == nil || got != nil || !strings.Contains(err.Error(), "qa-sites.json") {
		t.Errorf("a file with no site: %v, %v", got, err)
	}
}

func TestAccountsSavedAtOnceAreAllKept(t *testing.T) {
	p := Profile{Name: DefaultProfile, Dir: filepath.Join(t.TempDir(), "p")}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q := QAAccount{Project: fmt.Sprintf("p%d", i), AppURL: "https://shop.example.com", Username: "u", Password: "pw"}
			if err := p.SetQAAccount(q); err != nil {
				t.Error(err)
			}
			if err := p.AllowQASite(q, "example.net", true); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	accounts, err := p.LoadQAAccounts()
	if err != nil || len(accounts) != 20 {
		t.Fatalf("%d of 20 accounts were kept, %v", len(accounts), err)
	}
	for _, q := range accounts {
		if sites, err := p.QASites(q); err != nil || len(sites) != 1 {
			t.Errorf("%s has the sites %v, %v", q, sites, err)
		}
	}
	// A lock somebody holds for too long stops the change with its reason.
	unlock, err := p.LockSecrets()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	secretsLockWait = 50 * time.Millisecond
	defer func() { secretsLockWait = 30 * time.Second }()
	if err := p.SetQAAccount(accounts[0]); err == nil || !strings.Contains(err.Error(), "another poimo-agent") {
		t.Errorf("with the lock held: %v", err)
	}
}
