package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
)

// A service's name comes from the profile's name alone, so a poimo-agent with another config folder, a test copy say,
// has the same one as the machine's real service. Nothing may change a service before it proved that it is its own
// (goal 553). There are two proofs, and the methods that change a service exist only on the Owned they return:
//
//   - OwnedByProcess, for `run --service`: the service manager says this process is the service's main process. A
//     self-update keeps the process id. The arguments, INVOCATION_ID and XPC_SERVICE_NAME prove nothing: a copy can
//     be given the first, and a session inherits the others.
//   - OwnedByFolder, for the commands a person types: the installed service uses this command's config folder.

// changer is what a service manager does to a service. Only Owned calls it.
type changer interface {
	install(Spec) error
	uninstall() error
	start() error
	stop() error
	restart() error
	retire() error
	refresh(Spec) (bool, error)
}

// Owned is a service that was proven to be the caller's: the only way to change one.
type Owned struct {
	c         changer
	installed bool
}

// Installed reports whether there is a service: OwnedByFolder also returns the one that may be installed when there is
// none.
func (o *Owned) Installed() bool { return o.installed }

// Install writes the plist or unit and starts the service on it.
func (o *Owned) Install(s Spec) error { return o.c.install(s) }

// Uninstall stops the service and deletes its plist or unit.
func (o *Owned) Uninstall() error { return o.c.uninstall() }

// Start starts the installed service; one already running keeps running.
func (o *Owned) Start() error { return o.c.start() }

// Stop stops the service until the next login or Start. It stays installed.
func (o *Owned) Stop() error { return o.c.stop() }

// Restart stops the service if it runs and starts it again, so it rereads its config and binary. It does not rewrite
// the plist or unit: Install does that.
func (o *Owned) Restart() error { return o.c.restart() }

// Retire removes the plist or unit first and then stops the service, so it is never started again. Unlike Uninstall
// it works from inside the service itself, which stopping it ends.
func (o *Owned) Retire() error { return o.c.retire() }

// Refresh brings an installed plist or unit up to what Install writes for the spec now, after an update changed it,
// and has the service manager reload it, which restarts the service: called from inside the service, it ends the
// calling process soon after. It returns false and does nothing when the file is current or not installed.
func (o *Owned) Refresh(s Spec) (bool, error) { return o.c.refresh(s) }

// queryTimeout is how long a question to the service manager may take. Tests shorten it.
var queryTimeout = 10 * time.Second

// ask runs a command that only reads, and gives up on it after queryTimeout.
func ask(run Commander, name string, args ...string) (string, error) {
	type answer struct {
		out string
		err error
	}
	got := make(chan answer, 1)
	go func() {
		out, err := run(name, args...)
		got <- answer{out, err}
	}()
	timer := time.NewTimer(queryTimeout)
	defer timer.Stop()
	select {
	case a := <-got:
		return a.out, a.err
	case <-timer.C:
		return "", fmt.Errorf("no answer in %s", queryTimeout)
	}
}

// ownedByProcess returns c as Owned when pid, the service's main process as its manager says (0: none), is this one.
func ownedByProcess(c changer, pid int, err error) (*Owned, error) {
	switch {
	case err != nil:
		return nil, err
	case pid == 0:
		return nil, errors.New("the service manager knows no running process of it")
	case pid != os.Getpid():
		return nil, fmt.Errorf("its process is %d, not this one (%d)", pid, os.Getpid())
	}
	return &Owned{c, true}, nil
}

// definition is one plist or unit as its service uses it.
type definition struct {
	file string
	env  map[string]string // the variables of ownerVars it sets
	// home and configHome are where file is: <home>/Library/LaunchAgents, or <configHome>/systemd/user with
	// configHome <home>/.config. "" when file is somewhere else.
	home, configHome string
}

// ownerVars are the variables that decide which folders a service uses.
var ownerVars = []string{"POIMO_AGENT_CONFIG_DIR", "COLLIE_AGENT_CONFIG_DIR", "XDG_CONFIG_HOME", "HOME",
	"POIMO_AGENT_DATA_DIR", "COLLIE_AGENT_DATA_DIR", "XDG_DATA_HOME"}

func isOwnerVar(name string) bool {
	for _, v := range ownerVars {
		if v == name {
			return true
		}
	}
	return false
}

// folder is the config folder the service uses: config.BaseDir, with the service's environment.
func (d definition) folder() (string, error) {
	for _, k := range []string{"POIMO_AGENT_CONFIG_DIR", "COLLIE_AGENT_CONFIG_DIR"} {
		if v := d.env[k]; v != "" {
			if !filepath.IsAbs(v) {
				return "", fmt.Errorf("%s is the relative path %q", k, v)
			}
			return filepath.Clean(v), nil
		}
	}
	if v := d.env["XDG_CONFIG_HOME"]; filepath.IsAbs(v) {
		return filepath.Clean(v), nil
	}
	home := d.env["HOME"]
	if home == "" {
		home = d.home
	}
	if !filepath.IsAbs(home) {
		return "", errors.New("it names no config folder and is not in a home directory poimo-agent knows")
	}
	return filepath.Join(home, ".config"), nil
}

// ownedByFolder returns c as Owned when every definition found under the service's name uses p's config folder and is
// at path, where c changes it. None means there is no service.
func ownedByFolder(c changer, name, path string, p config.Profile, defs []definition) (*Owned, error) {
	ours := filepath.Dir(p.Dir)
	for _, d := range defs {
		folder, err := d.folder()
		if err != nil {
			return nil, &UnknownFolderError{Name: name, File: d.file, Err: err}
		}
		if !sameFolder(folder, ours) || !sameFolder(d.file, path) {
			return nil, &OtherFolderError{Name: name, File: d.file, Folder: folder, Ours: ours, path: path, def: d}
		}
	}
	return &Owned{c, len(defs) > 0}, nil
}

// sameFolder compares two absolute paths, of folders or files. Neither has to exist.
func sameFolder(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
}

// OtherFolderError means the installed service uses another config folder than the command, or the same one from a plist
// or unit that is not where the command looks (another HOME).
type OtherFolderError struct {
	Name   string // the launchd label or systemd unit
	File   string // its plist or unit
	Folder string // the config folder it uses
	Ours   string // the command's
	path   string // where the command looks for File
	def    definition
}

func (e *OtherFolderError) Error() string {
	if sameFolder(e.Folder, e.Ours) {
		return fmt.Sprintf("the installed %s service uses the config folder %s, but its file is not where this command looks for it. Nothing was changed.\n"+
			"  Its file: %s\n  This command looks for: %s", e.Name, e.Folder, e.File, e.path)
	}
	return fmt.Sprintf("the installed %s service uses the config folder %s, and this command uses %s. Nothing was changed.\n  Its file: %s",
		e.Name, e.Folder, e.Ours, e.File)
}

// Command is the shell command that runs poimo-agent with args on the installed service: from the shell of the
// command that was refused, it sets or unsets the variables that point that command somewhere else.
func (e *OtherFolderError) Command(args ...string) string {
	env := e.def.env
	first := func(names ...string) string {
		for _, n := range names {
			if env[n] != "" {
				return env[n]
			}
		}
		return ""
	}
	want := map[string]string{
		"POIMO_AGENT_CONFIG_DIR": first("POIMO_AGENT_CONFIG_DIR", "COLLIE_AGENT_CONFIG_DIR"),
		"XDG_CONFIG_HOME":        env["XDG_CONFIG_HOME"],
		"HOME":                   e.def.home,
	}
	// On Linux XDG_CONFIG_HOME also says where the unit is looked for.
	if ch := e.def.configHome; ch != "" && filepath.Clean(want["XDG_CONFIG_HOME"]) != ch {
		want["XDG_CONFIG_HOME"] = ""
		if e.def.home == "" {
			want["XDG_CONFIG_HOME"] = ch
		}
	}
	home := want["HOME"]
	if home == "" {
		home = os.Getenv("HOME")
	}
	base := filepath.Join(home, ".config")
	if v := want["XDG_CONFIG_HOME"]; v != "" {
		base = filepath.Clean(v)
	}
	if want["POIMO_AGENT_CONFIG_DIR"] == "" && base != e.Folder {
		want["POIMO_AGENT_CONFIG_DIR"] = e.Folder
	}
	names := []string{"HOME", "POIMO_AGENT_CONFIG_DIR", "COLLIE_AGENT_CONFIG_DIR", "XDG_CONFIG_HOME"}
	// install writes the data folder in the plist or unit too: keep the service's.
	for _, a := range args {
		if a == "install" {
			want["POIMO_AGENT_DATA_DIR"] = first("POIMO_AGENT_DATA_DIR", "COLLIE_AGENT_DATA_DIR")
			want["XDG_DATA_HOME"] = env["XDG_DATA_HOME"]
			names = append(names, "POIMO_AGENT_DATA_DIR", "COLLIE_AGENT_DATA_DIR", "XDG_DATA_HOME")
			break
		}
	}
	var unset, set []string
	for _, n := range names {
		v, now := want[n], os.Getenv(n)
		switch {
		case v == now || n == "HOME" && (v == "" || sameFolder(v, now)):
		case v != "":
			set = append(set, n+"="+shellQuote(v))
		default:
			unset = append(unset, "-u "+n)
		}
	}
	words := append(unset, set...)
	if len(unset) > 0 {
		words = append([]string{"env"}, words...)
	}
	words = append(words, config.AppName)
	for _, a := range args {
		words = append(words, shellQuote(a))
	}
	return strings.Join(words, " ")
}

// UnknownFolderError means a service is installed and its file does not say which config folder it uses.
type UnknownFolderError struct {
	Name string
	File string
	Err  error
	// remove are the commands that remove the service by hand.
	remove []string
}

func (e *UnknownFolderError) Error() string {
	return fmt.Sprintf("cannot tell which config folder the installed %s service uses: %v. Nothing was changed.\n  Its file: %s\n"+
		"If that service is not in use, remove it by hand and run `poimo-agent service install` again:\n  %s",
		e.Name, e.Err, e.File, strings.Join(e.remove, "\n  "))
}

func (e *UnknownFolderError) Unwrap() error { return e.Err }

// StaleError means the service manager has another definition of the service loaded than its file says now. One of the
// two may be another folder's, so no command acts on the service until they are the same.
type StaleError struct {
	Name   string
	File   string
	Folder string // the config folder of the loaded definition, "" when it cannot be told
	fix    string // what makes both the same
}

func (e *StaleError) Error() string {
	loaded := ""
	if e.Folder != "" {
		loaded = " (it uses the config folder " + e.Folder + ")"
	}
	return fmt.Sprintf("the %s service was loaded%s before its file last changed. Nothing was changed.\n  Its file: %s\n"+
		"Load what the file says now, and then run this command again:\n  %s", e.Name, loaded, e.File, e.fix)
}
