package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/service"
)

// A poimo-agent started from another config folder must leave the installed service alone (goal 553).

var folderVars = []string{"POIMO_AGENT_CONFIG_DIR", "COLLIE_AGENT_CONFIG_DIR", "XDG_CONFIG_HOME",
	"POIMO_AGENT_DATA_DIR", "COLLIE_AGENT_DATA_DIR", "XDG_DATA_HOME", "POIMO_AGENT_PROFILE", "COLLIE_AGENT_PROFILE"}

// useEnv gives poimo-agent the home folder and, of folderVars, only those in env.
func useEnv(t *testing.T, h *harness, home string, env map[string]string) {
	t.Helper()
	for _, k := range folderVars {
		t.Setenv(k, env[k])
	}
	t.Setenv("HOME", home)
	h.app.Home = home
}

// useFolder makes dir the config folder; "" is the default one, ~/.config of the harness's home.
func useFolder(t *testing.T, h *harness, dir string) {
	t.Helper()
	useEnv(t, h, h.home, map[string]string{"POIMO_AGENT_CONFIG_DIR": dir})
}

// others are the ways to run poimo-agent with another config folder than the installed service's.
var others = []struct {
	name string
	use  func(*testing.T, *harness)
}{
	{"another POIMO_AGENT_CONFIG_DIR", func(t *testing.T, h *harness) { useFolder(t, h, t.TempDir()) }},
	{"another HOME", func(t *testing.T, h *harness) { useEnv(t, h, t.TempDir(), nil) }},
	{"another XDG_CONFIG_HOME", func(t *testing.T, h *harness) {
		useEnv(t, h, h.home, map[string]string{"XDG_CONFIG_HOME": t.TempDir()})
	}},
}

// owners are the config folders a service can be installed with.
var owners = []struct {
	name, profile string
	dir           func(*testing.T) string
}{
	{"default folder", "", func(*testing.T) string { return "" }},
	{"own POIMO_AGENT_CONFIG_DIR", "", func(t *testing.T) string { return filepath.Join(t.TempDir(), "Ana's folder") }},
	{"named profile", "work", func(*testing.T) string { return "" }},
}

// installFor puts the service of the config folder dir on the machine, paired and running, and returns its file and
// what it says. legacy is the service collie-agent installed before the rename.
func installFor(t *testing.T, h *harness, dir, profile string, legacy bool) (path, doc string) {
	t.Helper()
	useFolder(t, h, dir)
	p, err := config.Resolve(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SaveCredentials(&config.Credentials{Server: "http://127.0.0.1:1", MachineID: "42", MachineToken: "machine-secret"}); err != nil {
		t.Fatal(err)
	}
	m, err := service.New(service.Options{GOOS: h.app.GOOS, Home: h.home, UID: 501, Run: h.app.Commander, Profile: p, Legacy: legacy})
	if err != nil {
		t.Fatal(err)
	}
	env, err := envFrom(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := env["POIMO_AGENT_CONFIG_DIR"]; ok && legacy {
		delete(env, "POIMO_AGENT_CONFIG_DIR")
		env["COLLIE_AGENT_CONFIG_DIR"] = v
	}
	if doc, err = m.Render(service.Spec{Profile: p, Executable: "/usr/local/bin/poimo-agent", Env: env}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(m.Path(), h.home) {
		t.Fatalf("%s is outside the test's home", m.Path())
	}
	writeService(t, m.Path(), doc)
	h.services.loaded[m.Name()] = m.Path()
	return m.Path(), doc
}

func writeService(t *testing.T, path, doc string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
}

// outdated is doc as an earlier version wrote it.
func outdated(t *testing.T, doc string) string {
	t.Helper()
	old := strings.NewReplacer("RestartSec=10", "RestartSec=5", "<string>Interactive</string>", "<string>Standard</string>").Replace(doc)
	if old == doc {
		t.Fatal("nothing to make outdated")
	}
	return old
}

// untouched fails when the service's file changed or a command that changes it was sent, for the service at path.
func untouched(t *testing.T, h *harness, path, before string) {
	t.Helper()
	if after, err := os.ReadFile(path); err != nil || string(after) != before {
		t.Errorf("the installed file changed (%v):\n%s\nwant:\n%s", err, after, before)
	}
	if c := h.changes(); len(c) > 0 {
		t.Errorf("commands reached the service manager:\n%s", strings.Join(c, "\n"))
	}
	for _, dir := range []string{filepath.Join(h.home, ".config", "systemd", "user"), filepath.Join(h.home, "Library", "LaunchAgents")} {
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			if p := filepath.Join(dir, f.Name()); p != path {
				t.Errorf("a new service file: %s", p)
			}
		}
	}
}

func TestRunServiceFromAnotherConfigFolderLeavesTheInstalledServiceAlone(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		for _, legacy := range []bool{false, true} {
			for _, own := range owners[:2] {
				for _, other := range others {
					t.Run(fmt.Sprintf("%s/collie-agent %v/%s/%s", goos, legacy, own.name, other.name), func(t *testing.T) {
						h := newHarness(t, goos)
						path, before := installFor(t, h, own.dir(t), "", legacy)
						h.services.pid = 4242
						other.use(t, h)
						if code := h.run("run", "--service"); code != exitOK || !strings.Contains(h.err.String(), "not paired") {
							t.Errorf("run --service did not go on: %d\n%s", code, h.err)
						}
						untouched(t, h, path, before)
						if n := strings.Count(h.err.String(), "left the installed"); n > 1 ||
							n == 0 && other.name == "another POIMO_AGENT_CONFIG_DIR" {
							t.Errorf("%d lines about the installed service, want one:\n%s", n, h.err)
						}
					})
				}
			}
		}
	}
}

// Another process of the same folder is not the service either, and no answer proves nothing.
func TestRunServiceChangesTheServiceOnlyFromItsOwnProcess(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		for _, legacy := range []bool{false, true} {
			for name, set := range map[string]func(*fakeServices){
				"another process": func(f *fakeServices) { f.pid = 4242 },
				"not running":     func(f *fakeServices) { f.pid = 0 },
				"no answer":       func(f *fakeServices) { f.down = true },
			} {
				t.Run(fmt.Sprintf("%s/collie-agent %v/%s", goos, legacy, name), func(t *testing.T) {
					h := newHarness(t, goos)
					path, doc := installFor(t, h, "", "", legacy)
					doc = outdated(t, doc)
					writeService(t, path, doc)
					set(h.services)
					p, _ := config.Resolve("")
					_ = p.DeleteCredentials() // run ends after the check instead of looping on its server
					h.run("run", "--service")
					untouched(t, h, path, doc)
					if strings.Count(h.err.String(), "left the installed") != 1 {
						t.Errorf("log:\n%s", h.err)
					}
				})
			}
		}
	}
}

// The old service does not move while a new one of another folder exists where this process does not look.
func TestMigrationStopsAtANewServiceOfAnotherFolder(t *testing.T) {
	h := newHarness(t, "darwin")
	path, before := installFor(t, h, t.TempDir(), "", true)
	elsewhere := filepath.Join(t.TempDir(), "Library", "LaunchAgents", "ai.poimo.poimo-agent.plist")
	writeService(t, elsewhere, "<plist version=\"1.0\"><dict><key>Program</key><string>/x</string></dict></plist>")
	h.services.loaded["ai.poimo.poimo-agent"] = elsewhere
	p, _ := config.Resolve("")
	_ = p.DeleteCredentials()
	h.run("run", "--service")
	untouched(t, h, path, before)
	if !strings.Contains(h.err.String(), "kept the sh.collies.collie-agent service") {
		t.Errorf("log:\n%s", h.err)
	}
}

// A self-update replaces the binary and runs it in the same process; the new version then writes its own definition.
func TestAnUpdateRefreshesTheServicesOwnDefinition(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		for _, own := range owners {
			t.Run(goos+"/"+own.name, func(t *testing.T) {
				h := newHarness(t, goos)
				srv, _ := releaseServer(t)
				path, current := installFor(t, h, own.dir(t), own.profile, false)
				p, _ := config.Resolve(own.profile)
				if err := p.SaveCredentials(&config.Credentials{Server: srv.URL, MachineID: "42", MachineToken: "machine-secret"}); err != nil {
					t.Fatal(err)
				}
				useUpdater(t, h, srv)
				ctx, stop := context.WithCancel(context.Background())
				defer stop()
				h.app.Context = ctx
				h.app.Argv = []string{"poimo-agent", "run", "--service"}
				if own.profile != "" {
					h.app.Argv = append(h.app.Argv, "--profile", own.profile)
				}
				execs := 0
				h.app.Exec = func(_ string, argv, _ []string) error {
					if execs++; execs > 1 {
						return errors.New("the new version updated again")
					}
					untouched(t, h, path, current)
					// To the new version, what the old one wrote is outdated.
					writeService(t, path, outdated(t, current))
					h.app.RunSleep = func(_ context.Context, d time.Duration) error {
						if d == serviceRefreshWait {
							stop() // the service manager's SIGTERM
						}
						return context.Canceled
					}
					if code := h.app.Run(argv[1:]); code != exitOK {
						t.Errorf("the new version = %d", code)
					}
					return errors.New("exec is a test")
				}
				h.run(h.app.Argv[1:]...)
				if execs != 1 {
					t.Fatalf("%d execs:\n%s", execs, h.err)
				}
				if got, _ := os.ReadFile(path); string(got) != current {
					t.Errorf("the service's file:\n%s\nwant:\n%s", got, current)
				}
				restart := "systemctl --user restart --no-block " + filepath.Base(path)
				if goos == "darwin" {
					restart = "launchctl kickstart gui/501/" + strings.TrimSuffix(filepath.Base(path), ".plist") + ".reload"
				}
				if got := strings.Join(h.changes(), "\n"); !strings.HasSuffix(got, restart) {
					t.Errorf("no restart was requested:\n%s", got)
				}
			})
		}
	}
}

var typed = [][]string{{"service", "install"}, {"service", "uninstall"}, {"service", "stop"}, {"service", "restart"},
	{"service", "start"}, {"stop"}, {"restart"}, {"start"}}

func TestServiceCommandsFromAnotherConfigFolderAreRefused(t *testing.T) {
	bin := standIn(t)
	for _, goos := range []string{"linux", "darwin"} {
		for _, legacy := range []bool{false, true} {
			for _, own := range owners {
				for _, other := range others {
					for _, args := range typed {
						name := fmt.Sprintf("%s/collie-agent %v/%s/%s/%s", goos, legacy, own.name, other.name, strings.Join(args, " "))
						t.Run(name, func(t *testing.T) {
							h := newHarness(t, goos)
							dir := own.dir(t)
							path, before := installFor(t, h, dir, own.profile, legacy)
							other.use(t, h)
							if own.profile != "" {
								t.Setenv("POIMO_AGENT_PROFILE", own.profile)
							}
							if code := h.run(args...); code == exitOK {
								t.Errorf("%v succeeded", args)
							}
							untouched(t, h, path, before)
							folder := dir
							if folder == "" {
								folder = filepath.Join(h.home, ".config")
							}
							if !strings.Contains(h.err.String(), "uses the config folder "+folder+",") {
								t.Fatalf("%q does not name %s", h.err, folder)
							}

							// The command it prints works when pasted in the same shell.
							_, after, ok := strings.Cut(h.err.String(), "To run this on that service:\n  ")
							if !ok {
								t.Fatalf("no command:\n%s", h.err)
							}
							line, _, _ := strings.Cut(after, "\n")
							pasted := paste(t, h, bin, line)
							if code := h.run(pasted...); code != exitOK {
								t.Errorf("%s = %d: %s", line, code, h.err)
							}
							if len(h.changes()) == 0 {
								t.Errorf("%s changed nothing", line)
							}
						})
					}
				}
			}
		}
	}
}

// standIn is a folder with a poimo-agent that prints its arguments and the environment that decides its folders. Tests
// share one: macOS checks every new program before it runs, which takes a while.
func standIn(t *testing.T) string {
	t.Helper()
	script := "#!/bin/sh\nfor a; do printf 'arg %s\\n' \"$a\"; done\nprintf 'HOME=%s\\n' \"$HOME\"\n"
	for _, k := range folderVars {
		script += fmt.Sprintf("printf '%s=%%s\\n' \"$%s\"\n", k, k)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "poimo-agent"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// paste runs line in a shell with the stand-in poimo-agent of bin, makes the environment it gets this process's, and
// returns its arguments.
func paste(t *testing.T, h *harness, bin, line string) []string {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin")
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	var args []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if a, ok := strings.CutPrefix(l, "arg "); ok {
			args = append(args, a)
		} else if k, v, ok := strings.Cut(l, "="); ok {
			t.Setenv(k, v)
		}
	}
	h.app.Home = os.Getenv("HOME")
	return args
}

// The service manager can have another definition in memory than the file's: neither folder's commands may act on it,
// since one of the two is another's.
func TestServiceCommandsRefuseAFileThatIsNotWhatIsLoaded(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		for _, legacy := range []bool{false, true} {
			for _, from := range []string{"the loaded folder", "the file's folder", "a third folder"} {
				for _, args := range typed {
					t.Run(fmt.Sprintf("%s/collie-agent %v/%s/%s", goos, legacy, from, strings.Join(args, " ")), func(t *testing.T) {
						h := newHarness(t, goos)
						loadedDir, fileDir := t.TempDir(), t.TempDir()
						path, loaded := installFor(t, h, loadedDir, "", legacy)
						path, doc := installFor(t, h, fileDir, "", legacy)
						h.services.cached = map[string]string{strings.TrimSuffix(filepath.Base(path), ".plist"): loaded}
						useFolder(t, h, map[string]string{"the loaded folder": loadedDir, "the file's folder": fileDir, "a third folder": t.TempDir()}[from])
						if code := h.run(args...); code == exitOK {
							t.Errorf("%v succeeded", args)
						}
						untouched(t, h, path, doc)
						if !strings.Contains(h.err.String(), loadedDir) {
							t.Errorf("does not name the loaded service's folder:\n%s", h.err)
						}
						fix := "systemctl --user daemon-reload"
						if goos == "darwin" {
							fix = "launchctl bootout gui/501/"
						}
						if !strings.Contains(h.err.String(), fix) {
							t.Errorf("does not say how to go on:\n%s", h.err)
						}
					})
				}
			}
		}
	}
}

// With the same config folder and another HOME the file is not where the command would change it.
func TestServiceCommandsRefuseAServiceInstalledElsewhere(t *testing.T) {
	bin := standIn(t)
	for _, goos := range []string{"linux", "darwin"} {
		for _, legacy := range []bool{false, true} {
			for _, args := range typed {
				t.Run(fmt.Sprintf("%s/collie-agent %v/%s", goos, legacy, strings.Join(args, " ")), func(t *testing.T) {
					h := newHarness(t, goos)
					dir := t.TempDir()
					path, doc := installFor(t, h, dir, "", legacy)
					useEnv(t, h, t.TempDir(), map[string]string{"POIMO_AGENT_CONFIG_DIR": dir})
					if code := h.run(args...); code == exitOK {
						t.Errorf("%v succeeded", args)
					}
					untouched(t, h, path, doc)
					_, after, _ := strings.Cut(h.err.String(), "To run this on that service:\n  ")
					line, _, _ := strings.Cut(after, "\n")
					if code := h.run(paste(t, h, bin, line)...); code != exitOK || len(h.changes()) == 0 {
						t.Errorf("%q = %d: %s", line, code, h.err)
					}
				})
			}
		}
	}
}

func TestMovingTheServiceToAnotherFolder(t *testing.T) {
	bin := standIn(t)
	for _, goos := range []string{"linux", "darwin"} {
		h := newHarness(t, goos)
		path, _ := installFor(t, h, "", "", false)
		dir := t.TempDir()
		useFolder(t, h, dir)
		p, _ := config.Resolve("")
		_ = p.SaveCredentials(&config.Credentials{Server: "http://127.0.0.1:1", MachineID: "42", MachineToken: "machine-secret"})
		h.run("service", "install")
		_, after, _ := strings.Cut(h.err.String(), "run this command again:\n  ")
		if code := h.run(paste(t, h, bin, strings.TrimSpace(after))...); code != exitOK {
			t.Fatalf("%s: uninstall = %d: %s", goos, code, h.err)
		}
		useFolder(t, h, dir)
		if code := h.run("service", "install"); code != exitOK {
			t.Fatalf("%s: install = %d: %s", goos, code, h.err)
		}
		if b, _ := os.ReadFile(path); !strings.Contains(string(b), dir) {
			t.Errorf("%s: installed:\n%s", goos, b)
		}
	}
}

// The folder a service names may be gone: it can still be uninstalled with that folder.
func TestUninstallForAFolderThatNoLongerExists(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		h := newHarness(t, goos)
		dir := filepath.Join(t.TempDir(), "gone")
		path, _ := installFor(t, h, dir, "", false)
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if code := h.run("service", "uninstall"); code != exitOK || fileExists(path) {
			t.Errorf("%s: uninstall = %d: %s", goos, code, h.err)
		}
	}
}

func TestServiceCommandsRefuseAServiceWhoseFolderTheyCannotTell(t *testing.T) {
	files := map[string][]string{
		"linux":  {"", "garbage", "[Service]\nEnvironment=\"POIMO_AGENT_CONFIG_DIR=/a\n"},
		"darwin": {"", "garbage", "<plist/>", "<plist version=\"1.0\"><dict><key>EnvironmentVariables</key>"},
	}
	for goos, docs := range files {
		for _, doc := range docs {
			for _, args := range typed {
				h := newHarness(t, goos)
				path, _ := installFor(t, h, "", "", false)
				writeService(t, path, doc)
				if code := h.run(args...); code == exitOK {
					t.Errorf("%s %q: %v succeeded", goos, doc, args)
				}
				untouched(t, h, path, doc)
				if !strings.Contains(h.err.String(), "cannot tell which config folder") || !strings.Contains(h.err.String(), "rm "+path) {
					t.Errorf("%s %q: %v says:\n%s", goos, doc, args, h.err)
				}
			}
		}
	}
}

// Both names are checked before either service changes; uninstall removes its own and leaves the other folder's.
func TestInstallAndUninstallNextToAnOldServiceOfAnotherFolder(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		h := newHarness(t, goos)
		old, oldDoc := installFor(t, h, t.TempDir(), "", true)
		path, doc := installFor(t, h, "", "", false)
		if code := h.run("service", "install"); code == exitOK || len(h.changes()) > 0 {
			t.Errorf("%s: install = %d, sent %v", goos, code, h.changes())
		}
		if b, _ := os.ReadFile(path); string(b) != doc {
			t.Errorf("%s: install changed the service", goos)
		}
		if code := h.run("service", "uninstall"); code != exitOK || fileExists(path) {
			t.Errorf("%s: uninstall = %d: %s", goos, code, h.err)
		}
		if b, _ := os.ReadFile(old); string(b) != oldDoc || !strings.Contains(h.err.String(), "Left the old") {
			t.Errorf("%s: the other folder's old service: %q\n%s", goos, b, h.err)
		}
	}
}

func TestServiceCommandsFromTheServicesOwnFolder(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		for _, own := range owners {
			for _, args := range typed {
				h := newHarness(t, goos)
				installFor(t, h, own.dir(t), own.profile, false)
				if code := h.run(append(args, "--profile", own.profile)[:len(args)+2*min(1, len(own.profile))]...); code != exitOK || len(h.changes()) == 0 {
					t.Errorf("%s, %s: %v = %d: %s", goos, own.name, args, code, h.err)
				}
			}
		}
		// With none installed, install goes on.
		h := newHarness(t, goos)
		path, _ := installFor(t, h, "", "", false)
		_ = os.Remove(path)
		h.services.loaded = map[string]string{}
		if code := h.run("service", "install"); code != exitOK || !fileExists(path) {
			t.Errorf("%s: install = %d: %s", goos, code, h.err)
		}
	}
}
