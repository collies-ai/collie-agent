package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestQAAccounts(t *testing.T) {
	p := Profile{Name: "default", Dir: t.TempDir() + "/poimo-agent"}
	whole := QAAccount{Project: "shop", AppURL: "https://shop.example.com", Username: "u1", Password: "p1"}
	web := QAAccount{Project: "shop", Codebase: "web", AppURL: "http://localhost:3000", Username: "u2", Password: " p 2 "}
	for _, q := range []QAAccount{whole, web} {
		if err := p.SetQAAccount(q); err != nil {
			t.Fatal(err)
		}
	}
	if fi, err := os.Stat(p.QAPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("qa.json: %v %v", fi, err)
	}
	all, err := p.LoadQAAccounts()
	if err != nil || len(all) != 2 || all[1] != web {
		t.Fatalf("accounts = %d, %v", len(all), err)
	}
	for _, c := range []struct {
		project, codebase, user string
	}{{"shop", "web", "u2"}, {"shop", "api", "u1"}, {"shop", "", "u1"}, {"other", "web", ""}} {
		if got, ok := QAAccountFor(all, c.project, c.codebase); got.Username != c.user || ok != (c.user != "") {
			t.Errorf("%s/%s: user %q, %v", c.project, c.codebase, got.Username, ok)
		}
	}
	whole.Password = "changed"
	_ = p.SetQAAccount(whole)
	if all, _ = p.LoadQAAccounts(); len(all) != 2 || all[0].Password != "changed" {
		t.Error("setting an account again must replace it")
	}
	if found, err := p.RemoveQAAccount("shop", ""); !found || err != nil {
		t.Errorf("remove = %v, %v", found, err)
	}
	if found, _ := p.RemoveQAAccount("shop", "api"); found {
		t.Error("removed an account that is not there")
	}
	if all, _ = p.LoadQAAccounts(); len(all) != 1 || all[0] != web {
		t.Error("remove took the wrong account")
	}
}

func TestQAAccountIsNotPrintedNorSerialized(t *testing.T) {
	q := QAAccount{Project: "shop", AppURL: "https://a.b", Username: "SECRETUSER", Password: "SECRETPASS"}
	b, _ := json.Marshal(struct{ Q any }{q})
	for _, s := range []string{string(b), fmt.Sprintf("%v %+v %#v %s", q, q, q, q), fmt.Sprintf("%+v %#v", []QAAccount{q}, &q)} {
		if strings.Contains(s, "SECRET") {
			t.Errorf("shows the account: %s", s)
		}
	}
}

func TestQAAccountValidation(t *testing.T) {
	good := QAAccount{Project: "shop", AppURL: "https://a.b", Username: "u", Password: "topsecret"}
	for name, change := range map[string]func(*QAAccount){
		"no project":        func(q *QAAccount) { q.Project = "" },
		"no scheme":         func(q *QAAccount) { q.AppURL = "a.b" },
		"another scheme":    func(q *QAAccount) { q.AppURL = "file:///etc" },
		"account in url":    func(q *QAAccount) { q.AppURL = "https://u:topsecret@a.b" },
		"no user":           func(q *QAAccount) { q.Username = "" },
		"no password":       func(q *QAAccount) { q.Password = "" },
		"two-line password": func(q *QAAccount) { q.Password = "topsecret\nx" },
	} {
		q := good
		change(&q)
		if err := q.Validate(); err == nil || strings.Contains(err.Error(), "topsecret") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := good.Validate(); err != nil {
		t.Error(err)
	}
}
