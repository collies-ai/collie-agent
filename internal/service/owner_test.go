package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
)

func inFolder(dir string) config.Profile {
	return config.Profile{Name: config.DefaultProfile, Dir: filepath.Join(dir, "poimo-agent")}
}

func TestFolderOfAUnitFile(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "env")
	_ = os.WriteFile(envFile, []byte("API_KEY=1\n"), 0o600)
	dirFile := filepath.Join(t.TempDir(), "env")
	_ = os.WriteFile(dirFile, []byte("XDG_CONFIG_HOME=/x\n"), 0o600)
	cases := []struct{ name, lines, want string }{
		{"no variable: the default of its home", "", "/home/ana/.config"},
		{"quoted", `Environment="POIMO_AGENT_CONFIG_DIR=/a b"`, "/a b"},
		{"unquoted, with others", `Environment=PATH=/bin POIMO_AGENT_CONFIG_DIR=/a X=1`, "/a"},
		{"only the value quoted", `Environment=POIMO_AGENT_CONFIG_DIR='/a b'`, "/a b"},
		{"spaces around =", `Environment = POIMO_AGENT_CONFIG_DIR=/a/`, "/a"},
		{"old variable", `Environment="COLLIE_AGENT_CONFIG_DIR=/old"`, "/old"},
		{"the new one wins", "Environment=COLLIE_AGENT_CONFIG_DIR=/old\nEnvironment=POIMO_AGENT_CONFIG_DIR=/a", "/a"},
		{"XDG", `Environment="XDG_CONFIG_HOME=/x/"`, "/x"},
		{"relative XDG does not count", `Environment="XDG_CONFIG_HOME=x"`, "/home/ana/.config"},
		{"HOME", `Environment="HOME=/h"`, "/h/.config"},
		{"the last one wins", "Environment=POIMO_AGENT_CONFIG_DIR=/a\nEnvironment=POIMO_AGENT_CONFIG_DIR=/b", "/b"},
		{"an empty value resets", "Environment=POIMO_AGENT_CONFIG_DIR=/a\nEnvironment=", "/home/ana/.config"},
		{"continued line", "Environment=X=1 \\\n  POIMO_AGENT_CONFIG_DIR=/a", "/a"},
		{"comment", "#Environment=POIMO_AGENT_CONFIG_DIR=/a", "/home/ana/.config"},
		{"escapes", `Environment="POIMO_AGENT_CONFIG_DIR=/a\"\\\x41%%"`, `/a"\A%`},
		{"home specifier", `Environment=POIMO_AGENT_CONFIG_DIR=%h/x`, "/home/ana/x"},
		{"another section", "[Install]\nEnvironment=POIMO_AGENT_CONFIG_DIR=/a", "/home/ana/.config"},
		{"environment file", "EnvironmentFile=" + envFile + "\nEnvironmentFile=-/nowhere", "/home/ana/.config"},
		{"environment file with a folder", "EnvironmentFile=" + dirFile, ""},
		{"missing environment file", "EnvironmentFile=/nowhere", ""},
		{"unknown specifier", `Environment=POIMO_AGENT_CONFIG_DIR=%t/x`, ""},
		{"relative folder", `Environment=POIMO_AGENT_CONFIG_DIR=a`, ""},
		{"open quote", `Environment="POIMO_AGENT_CONFIG_DIR=/a`, ""},
		{"not an assignment", `Environment=POIMO_AGENT_CONFIG_DIR`, ""},
		{"not a unit's line", `garbage`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			def := unitAt("/home/ana/.config/systemd/user/poimo-agent.service")
			var err error
			def.env, err = unitEnv("[Unit]\nDescription=x\n\n[Service]\nExecStart=/x\n"+c.lines+"\n", def.home)
			folder := ""
			if err == nil {
				folder, err = def.folder()
			}
			if folder != c.want || (err != nil) != (c.want == "") {
				t.Errorf("folder = %q, %v; want %q", folder, err, c.want)
			}
		})
	}
	if _, err := unitEnv("[Unit]\n", ""); err == nil {
		t.Error("a unit without [Service] was understood")
	}
	if _, err := unitAt("/etc/systemd/user/poimo-agent.service").folder(); err == nil {
		t.Error("a unit outside a home has no default folder")
	}
}

// What install writes reads back as the folder it was given, on both systems.
func TestFolderRoundTrips(t *testing.T) {
	for _, dir := range []string{"/home/ana/cfg", "/a b/c", `/a"q"/100%/b\c`, "/a&b/<x>/'y'", "/new\nline"} {
		for _, key := range []string{"POIMO_AGENT_CONFIG_DIR", "COLLIE_AGENT_CONFIG_DIR", "XDG_CONFIG_HOME"} {
			s := Spec{Profile: inFolder(dir), Executable: "/bin/poimo-agent", Env: map[string]string{key: dir, "PATH": "/bin:/a b"}}
			unit, _ := (&Systemd{Profile: s.Profile}).Render(s)
			env, err := unitEnv(unit, "")
			if got, ferr := (definition{env: env}).folder(); got != dir || err != nil || ferr != nil {
				t.Errorf("unit: %s %q = %q, %v, %v", key, dir, got, err, ferr)
			}
			plist, _ := (&Launchd{Home: "/Users/ana", Profile: s.Profile}).Render(s)
			env, err = plistEnv([]byte(plist))
			if got, ferr := (definition{env: env}).folder(); got != dir || err != nil || ferr != nil {
				t.Errorf("plist: %s %q = %q, %v, %v", key, dir, got, err, ferr)
			}
		}
	}
}

func TestPlistsThatCannotBeRead(t *testing.T) {
	for _, doc := range []string{"", "bplist00\x01", "<plist/>", "<plist><dict/></plist>", "<plist><dict><key>Program</key></dict></plist>",
		"<plist><dict><key>Program</key><string>/x</string>",
		"<plist><dict><key>Program</key><string>/x</string><key>EnvironmentVariables</key><dict><key>HOME</key><integer>1</integer></dict></dict></plist>"} {
		if env, err := plistEnv([]byte(doc)); err == nil {
			t.Errorf("%q = %v", doc, env)
		}
	}
}

// systemd's answer counts the drop-ins, which the unit file does not show.
func TestSystemdOwnerComesFromSystemd(t *testing.T) {
	home := t.TempDir()
	d := &Systemd{ConfigHome: filepath.Join(home, ".config"), Profile: inFolder(filepath.Join(home, ".config"))}
	if err := writeFile(d.Path(), "[Service]\nExecStart=/x\n"); err != nil {
		t.Fatal(err)
	}
	answer := func(out string, err error) { d.Run = func(string, ...string) (string, error) { return out, err } }
	shown := "LoadState=loaded\nFragmentPath=" + d.Path() + "\n"

	answer(shown+"Environment=PATH=/bin \"X=a b\"", nil)
	if _, err := d.OwnedByFolder(); err != nil {
		t.Errorf("the default folder: %v", err)
	}
	var other *OtherFolderError
	answer(shown+`Environment=PATH=/bin "POIMO_AGENT_CONFIG_DIR=/drop in"`, nil)
	if _, err := d.OwnedByFolder(); !errors.As(err, &other) || other.Folder != "/drop in" {
		t.Errorf("a drop-in's folder: %v", err)
	}
	var unknown *UnknownFolderError
	answer(shown+"Environment=\nEnvironmentFiles=/nowhere (ignore_errors=no)", nil)
	if _, err := d.OwnedByFolder(); !errors.As(err, &unknown) {
		t.Errorf("an unreadable EnvironmentFile: %v", err)
	}
	answer(shown+"Environment=\nEnvironmentFiles=/nowhere (ignore_errors=yes)", nil)
	if _, err := d.OwnedByFolder(); err != nil {
		t.Errorf("an optional EnvironmentFile: %v", err)
	}
	for _, out := range []string{"LoadState=masked", "LoadState=error", "LoadState=loaded\nFragmentPath=/etc/systemd/user/x.service"} {
		answer(out, nil)
		if _, err := d.OwnedByFolder(); !errors.As(err, &unknown) {
			t.Errorf("%q: %v", out, err)
		}
	}
	// A unit systemd does not know yet is read from its file, and no answer is no proof.
	answer("LoadState=not-found", nil)
	if _, err := d.OwnedByFolder(); err != nil {
		t.Errorf("not loaded: %v", err)
	}
	for _, out := range []string{"", "garbage"} {
		answer(out, nil)
		if _, err := d.OwnedByFolder(); err == nil {
			t.Errorf("went on after the answer %q", out)
		}
	}
	answer("Failed to connect to bus", errors.New("exit status 1"))
	if _, err := d.OwnedByFolder(); err == nil || !strings.Contains(err.Error(), "Failed to connect to bus") {
		t.Errorf("no bus: %v", err)
	}
	d.Profile = inFolder("/elsewhere")
	if _, err := d.OwnedByFolder(); !errors.As(err, &other) {
		t.Errorf("no bus, another folder: %v", err)
	}
}

// A plist that was deleted while its job is loaded: launchd still knows its environment.
func TestLaunchdOwnerOfADeletedPlist(t *testing.T) {
	l := &Launchd{Home: t.TempDir(), UID: 501, Profile: inFolder("/a")}
	gone := filepath.Join(t.TempDir(), "Library", "LaunchAgents", l.Name()+".plist")
	print := "gui/501/x = {\n\tpath = " + gone + "\n\tinherited environment = {\n\t\tPOIMO_AGENT_CONFIG_DIR => /no\n\t}\n\n" +
		"\tenvironment = {\n\t\tPATH => /bin\n\t\tPOIMO_AGENT_CONFIG_DIR => %s\n\t}\n}"
	for folder, ours := range map[string]bool{"/a": true, "/b": false} {
		l.Run = func(string, ...string) (string, error) { return fmt.Sprintf(print, folder), nil }
		if _, err := l.OwnedByFolder(); (err == nil) != ours {
			t.Errorf("%s: %v", folder, err)
		}
	}
	l.Run = func(string, ...string) (string, error) { return "gui/501/x = {\n}", nil }
	if _, err := l.OwnedByFolder(); err == nil {
		t.Error("went on without knowing which plist is loaded")
	}
}

func TestOwnedByProcess(t *testing.T) {
	var out string
	run := func(string, ...string) (string, error) { return out, nil }
	for name, c := range map[string]struct {
		m      Manager
		answer string
	}{
		"systemd": {&Systemd{Run: run, Profile: inFolder("/a")}, "MainPID=%d"},
		"launchd": {&Launchd{Run: run, Profile: inFolder("/a")}, "x = {\n\tpath = /x.plist\n\tpid = %d\n}"},
	} {
		out = fmt.Sprintf(c.answer, os.Getpid())
		if _, err := c.m.OwnedByProcess(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		for _, pid := range []int{0, 1, os.Getppid()} {
			out = fmt.Sprintf(c.answer, pid)
			if _, err := c.m.OwnedByProcess(); err == nil {
				t.Errorf("%s: pid %d passed for this process", name, pid)
			}
		}
		out = ""
		if _, err := c.m.OwnedByProcess(); err == nil {
			t.Errorf("%s: an empty answer passed", name)
		}
	}
	// Only the job's own pid counts, not one of a group inside it.
	out = fmt.Sprintf("x = {\n\tpath = /x.plist\n\tcoalition = {\n\t\tpid = %d\n\t}\n}", os.Getpid())
	if _, err := (&Launchd{Run: run, Profile: inFolder("/a")}).OwnedByProcess(); err == nil {
		t.Error("launchd: a nested pid passed")
	}
}

func TestAManagerThatDoesNotAnswerProvesNothing(t *testing.T) {
	old := queryTimeout
	queryTimeout = 20 * time.Millisecond
	defer func() { queryTimeout = old }()
	block := make(chan struct{})
	defer close(block)
	run := func(string, ...string) (string, error) { <-block; return "", nil }
	for _, m := range []Manager{&Systemd{ConfigHome: t.TempDir(), Run: run, Profile: inFolder("/a")}, &Launchd{Home: t.TempDir(), Run: run, Profile: inFolder("/a")}} {
		if _, err := m.OwnedByProcess(); err == nil || !strings.Contains(err.Error(), "no answer") {
			t.Errorf("%T by process: %v", m, err)
		}
		if _, err := m.OwnedByFolder(); err == nil || !strings.Contains(err.Error(), "no answer") {
			t.Errorf("%T by folder: %v", m, err)
		}
	}
}

func TestSameFolder(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if !sameFolder(dir+"/", dir) || !sameFolder(link, dir) || !sameFolder("/gone/x/", "/gone/x") || sameFolder(dir, "/gone/x") || sameFolder("/gone/x", "/gone/y") {
		t.Error("sameFolder is wrong")
	}
}
