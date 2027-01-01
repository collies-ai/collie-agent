package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/collies-ai/collie-agent/internal/config"
)

// Systemd manages a systemd user unit in ~/.config/systemd/user.
type Systemd struct {
	ConfigHome string // $XDG_CONFIG_HOME or ~/.config
	UID        int    // the user whose lingering Linger and EnableLinger read and set
	Run        Commander
	Profile    config.Profile
	// Legacy is collie-agent's unit from before the rename (LegacySystemdUnit).
	Legacy bool
}

// Name is the unit name.
func (d *Systemd) Name() string {
	if d.Legacy {
		return LegacySystemdUnit(d.Profile)
	}
	return SystemdUnit(d.Profile)
}

// Path is ~/.config/systemd/user/<unit>.
func (d *Systemd) Path() string { return filepath.Join(d.ConfigHome, "systemd", "user", d.Name()) }

// Render returns the unit. systemd restarts it when it fails; a clean exit (the machine was revoked or is not
// paired) leaves it stopped.
func (d *Systemd) Render(s Spec) (string, error) {
	if err := validateSpec(s); err != nil {
		return "", err
	}
	var b strings.Builder
	desc := "poimo-agent: runs coding agents on collie's tasks"
	if !s.Profile.IsDefault() {
		desc += " (profile " + s.Profile.Name + ")"
	}
	b.WriteString("[Unit]\n")
	b.WriteString("Description=" + desc + "\n")
	b.WriteString("Documentation=https://github.com/poimo-ai/poimo-agent\n")
	b.WriteString("Wants=network-online.target\n")
	b.WriteString("After=network-online.target\n\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	args := append([]string{s.Executable}, s.Args()...)
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = systemdQuote(a)
	}
	b.WriteString("ExecStart=" + strings.Join(quoted, " ") + "\n")
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString("Environment=" + systemdQuote(k+"="+s.Env[k]) + "\n")
	}
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=10\n\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=default.target\n")
	return b.String(), nil
}

// systemdQuote double-quotes a word for ExecStart= and Environment=, escaping what systemd would otherwise
// interpret: backslashes, quotes, specifiers (%) and variable expansion ($).
func systemdQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$", "\n", `\n`)
	return `"` + r.Replace(s) + `"`
}

// install writes the unit, reloads systemd and enables and starts the unit.
func (d *Systemd) install(s Spec) error {
	unit, err := d.Render(s)
	if err != nil {
		return err
	}
	if err := writeFile(d.Path(), unit); err != nil {
		return err
	}
	if out, err := d.Run("systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl --user daemon-reload: %v: %s", err, out)
	}
	if out, err := d.Run("systemctl", "--user", "enable", d.Name()); err != nil {
		return fmt.Errorf("systemctl --user enable: %v: %s", err, out)
	}
	// restart, not start: an upgrade re-runs install and must pick up the new binary.
	if out, err := d.Run("systemctl", "--user", "restart", d.Name()); err != nil {
		return fmt.Errorf("systemctl --user restart: %v: %s", err, out)
	}
	return nil
}

// uninstall stops and disables the unit, deletes it and reloads systemd. If stopping fails the file is kept, so the
// CLI never says it removed a service that still runs. With the file already gone, systemd may still have the unit
// loaded and running: it is stopped, and only a unit systemd confirms it does not know counts as already stopped.
func (d *Systemd) uninstall() error {
	if _, err := os.Stat(d.Path()); errors.Is(err, os.ErrNotExist) {
		if out, err := d.Run("systemctl", "--user", "stop", d.Name()); err != nil && !systemdNotLoaded(out, err) {
			return fmt.Errorf("systemctl --user stop %s: %v: %s", d.Name(), err, out)
		}
		return nil
	}
	if out, err := d.Run("systemctl", "--user", "disable", "--now", d.Name()); err != nil {
		return fmt.Errorf("systemctl --user disable --now %s: %v: %s", d.Name(), err, out)
	}
	if err := os.Remove(d.Path()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if out, err := d.Run("systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl --user daemon-reload: %v: %s", err, out)
	}
	return nil
}

// systemdNotLoadedExit is systemctl's exit status for an unknown unit (LSB "program is not installed").
const systemdNotLoadedExit = 5

// systemdNotLoaded reports whether systemctl failed because the unit is not loaded, and nothing else. Only the exit
// status counts: the output is free text that other failures can share.
func systemdNotLoaded(_ string, err error) bool {
	return exitCode(err) == systemdNotLoadedExit
}

// start starts the unit; a unit already running keeps running.
func (d *Systemd) start() error {
	if _, err := os.Stat(d.Path()); err != nil {
		return ErrNotInstalled
	}
	if out, err := d.Run("systemctl", "--user", "start", d.Name()); err != nil {
		return fmt.Errorf("systemctl --user start %s: %v: %s", d.Name(), err, out)
	}
	return nil
}

// stop stops the unit. It stays enabled: systemd starts it again at the next login, or Start does.
func (d *Systemd) stop() error {
	if out, err := d.Run("systemctl", "--user", "stop", d.Name()); err != nil {
		if systemdNotLoaded(out, err) {
			if _, statErr := os.Stat(d.Path()); statErr != nil {
				return ErrNotInstalled
			}
			return nil
		}
		return fmt.Errorf("systemctl --user stop %s: %v: %s", d.Name(), err, out)
	}
	return nil
}

// restart restarts the unit, or starts it when it was stopped.
func (d *Systemd) restart() error {
	if _, err := os.Stat(d.Path()); err != nil {
		return ErrNotInstalled
	}
	if out, err := d.Run("systemctl", "--user", "restart", d.Name()); err != nil {
		return fmt.Errorf("systemctl --user restart %s: %v: %s", d.Name(), err, out)
	}
	return nil
}

// Status asks systemctl is-active about the unit.
func (d *Systemd) Status() (Status, error) {
	st := Status{Path: d.Path()}
	if _, err := os.Stat(d.Path()); err == nil {
		st.Installed = true
	}
	out, _ := d.Run("systemctl", "--user", "is-active", d.Name()) // non-zero exit when not active
	st.Detail = strings.TrimSpace(out)
	if st.Detail == "" {
		st.Detail = "unknown"
	}
	st.Running = st.Detail == "active"
	if st.Installed && d.Linger() == LingerOff {
		st.Warning = "lingering is off: systemd stops the service when your last session ends " +
			"(turn it on with `loginctl enable-linger " + d.uid() + "`)"
	}
	return st, nil
}

// Linger is whether systemd-logind keeps a user's services running while the user has no session open. Without it
// a user unit starts at login and stops at logout, so an agent installed over SSH dies when the SSH session ends.
type Linger int

const (
	LingerUnknown Linger = iota // loginctl is missing or said something else
	LingerOff
	LingerOn
)

func (d *Systemd) uid() string { return strconv.Itoa(d.UID) }

// Linger asks loginctl whether lingering is on for the user.
func (d *Systemd) Linger() Linger {
	out, err := d.Run("loginctl", "show-user", d.uid(), "--property=Linger", "--value")
	out = strings.TrimSpace(out)
	switch {
	case err == nil && out == "yes":
		return LingerOn
	case err == nil && out == "no":
		return LingerOff
	case err != nil && strings.Contains(out, "not logged in or lingering"):
		// logind knows no user with neither a session nor lingering: lingering is off.
		return LingerOff
	}
	return LingerUnknown
}

// EnableLinger turns lingering on for the user, so the unit keeps running with no session open and starts at boot.
// It reports whether it had to: with lingering already on it runs nothing more. A user may turn on their own
// lingering without root on most distributions; where polkit says no, the error carries loginctl's words.
func (d *Systemd) EnableLinger() (changed bool, err error) {
	if d.Linger() == LingerOn {
		return false, nil
	}
	if out, err := d.Run("loginctl", "enable-linger", d.uid()); err != nil {
		return false, fmt.Errorf("loginctl enable-linger %s: %v: %s", d.uid(), err, out)
	}
	return true, nil
}

// retire disables the unit, removes it and reloads systemd, and only then stops it: when the caller is that unit,
// the stop ends it, and nothing is left to start it again. The stop is queued (--no-block): stopping a unit kills
// every process in its cgroup, so a caller inside it would see its own systemctl killed and report a failure.
func (d *Systemd) retire() error {
	if out, err := d.Run("systemctl", "--user", "disable", d.Name()); err != nil && !systemdNotLoaded(out, err) {
		return fmt.Errorf("systemctl --user disable %s: %v: %s", d.Name(), err, out)
	}
	if err := os.Remove(d.Path()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if out, err := d.Run("systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl --user daemon-reload: %v: %s", err, out)
	}
	if out, err := d.Run("systemctl", "--user", "stop", "--no-block", d.Name()); err != nil && !systemdNotLoaded(out, err) {
		return fmt.Errorf("systemctl --user stop --no-block %s: %v: %s", d.Name(), err, out)
	}
	return nil
}

// refresh rewrites the unit when it is not the one Install writes now, reloads systemd and queues a restart of the
// unit. --no-block: systemd stops the calling process to restart it, so waiting for the job would never return.
func (d *Systemd) refresh(s Spec) (bool, error) {
	unit, err := refreshed(d.Path(), s, d.Render, unitExecutable)
	if err != nil || unit == "" {
		return false, err
	}
	if err := writeFile(d.Path(), unit); err != nil {
		return false, err
	}
	if out, err := d.Run("systemctl", "--user", "daemon-reload"); err != nil {
		return true, fmt.Errorf("systemctl --user daemon-reload: %v: %s", err, out)
	}
	if out, err := d.Run("systemctl", "--user", "restart", "--no-block", d.Name()); err != nil {
		return true, fmt.Errorf("systemctl --user restart %s: %v: %s", d.Name(), err, out)
	}
	return true, nil
}

// Outdated reports whether the installed unit is not the one install writes now.
func (d *Systemd) Outdated(s Spec) (bool, error) {
	unit, err := refreshed(d.Path(), s, d.Render, unitExecutable)
	return unit != "", err
}

// OwnedByProcess compares this process with the unit's MainPID.
func (d *Systemd) OwnedByProcess() (*Owned, error) {
	props, err := d.show("MainPID")
	if err != nil {
		return nil, err
	}
	pid, err := strconv.Atoi(strings.Join(props["MainPID"], ""))
	if err != nil {
		return nil, fmt.Errorf("systemctl --user show %s gives no MainPID", d.Name())
	}
	return ownedByProcess(d, pid, nil)
}

// OwnedByFolder asks systemd for the environment of the unit it has under the name, wherever its file is: that
// counts the unit's drop-ins. It does not count what changed on disk after systemd loaded them: then it refuses. The
// unit file at Path is read by itself only when it is not the one systemd has.
func (d *Systemd) OwnedByFolder() (*Owned, error) {
	props, err := d.show("LoadState", "NeedDaemonReload", "FragmentPath", "Environment", "EnvironmentFiles")
	if err != nil {
		// Without systemd's answer a unit of another folder is still refused as such.
		if def, fileErr := unitDefinition(d.Path()); fileErr == nil {
			var other *OtherFolderError
			if _, ownErr := d.ownedBy([]definition{def}); errors.As(ownErr, &other) {
				return nil, other
			}
		}
		return nil, fmt.Errorf("%w. Nothing was changed", err)
	}
	var defs []definition
	fragment := strings.Join(props["FragmentPath"], "")
	switch state := strings.Join(props["LoadState"], ""); state {
	case "loaded":
		def := unitAt(fragment)
		def.env, err = shownEnv(props["Environment"], props["EnvironmentFiles"])
		if strings.Join(props["NeedDaemonReload"], "") == "yes" {
			folder := ""
			if err == nil {
				folder, _ = def.folder()
			}
			return nil, &StaleError{Name: d.Name(), File: fragment, Folder: folder, fix: "systemctl --user daemon-reload"}
		}
		if err == nil && fragment == "" {
			err = errors.New("systemd names no file for it")
		}
		if err != nil {
			return nil, d.unknownFolder(fragment, err)
		}
		defs = append(defs, def)
	case "not-found":
		fragment = ""
	default:
		file := fragment
		if file == "" {
			file = d.Path()
		}
		return nil, d.unknownFolder(file, fmt.Errorf("systemd cannot load it (LoadState=%s)", state))
	}
	if fragment == "" || !sameFolder(fragment, d.Path()) {
		if def, err := unitDefinition(d.Path()); err == nil {
			defs = append(defs, def)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, d.unknownFolder(d.Path(), err)
		}
	}
	return d.ownedBy(defs)
}

func (d *Systemd) ownedBy(defs []definition) (*Owned, error) {
	o, err := ownedByFolder(d, d.Name(), d.Path(), d.Profile, defs)
	var unknown *UnknownFolderError
	if errors.As(err, &unknown) {
		return nil, d.unknownFolder(unknown.File, unknown.Err)
	}
	return o, err
}

func (d *Systemd) unknownFolder(file string, err error) error {
	return &UnknownFolderError{Name: d.Name(), File: file, Err: err, remove: []string{
		"systemctl --user disable --now " + d.Name(), "rm " + shellQuote(file), "systemctl --user daemon-reload"}}
}

// show asks systemd for properties of the unit: the values of each, one per line it printed. An answer without the
// first property is none.
func (d *Systemd) show(names ...string) (map[string][]string, error) {
	out, err := ask(d.Run, "systemctl", "--user", "show", "-p", strings.Join(names, ","), d.Name())
	if err != nil {
		return nil, fmt.Errorf("systemctl --user show %s: %v: %s", d.Name(), err, out)
	}
	props := map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			props[k] = append(props[k], v)
		}
	}
	if len(props[names[0]]) == 0 {
		return nil, fmt.Errorf("systemctl --user show %s gives no %s", d.Name(), names[0])
	}
	return props, nil
}

// unitAt is the definition at path with no environment: what <home>/.config/systemd/user says by itself.
func unitAt(path string) definition {
	def := definition{file: path, env: map[string]string{}}
	if base, ok := strings.CutSuffix(filepath.Dir(path), filepath.FromSlash("/systemd/user")); ok {
		def.configHome = base
		if filepath.Base(base) == ".config" {
			def.home = filepath.Dir(base)
		}
	}
	return def
}

// shownEnv is the ownerVars in the Environment and EnvironmentFiles that systemctl show prints.
func shownEnv(environment, files []string) (map[string]string, error) {
	env := map[string]string{}
	for _, line := range environment {
		if err := addEnvironment(env, line, func(v string) (string, error) { return v, nil }); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		if f == "" {
			continue
		}
		path, optional := f, false
		if p, rest, ok := strings.Cut(f, " (ignore_errors="); ok {
			path, optional = p, strings.HasPrefix(rest, "yes")
		}
		if err := checkEnvironmentFile(path, optional); err != nil {
			return nil, err
		}
	}
	return env, nil
}

// addEnvironment adds the ownerVars among the assignments of an Environment= value to env.
func addEnvironment(env map[string]string, value string, expand func(string) (string, error)) error {
	words, err := systemdWords(value)
	if err != nil {
		return err
	}
	for _, w := range words {
		k, v, ok := strings.Cut(w, "=")
		if !ok {
			return fmt.Errorf("its Environment has %q, which is not NAME=value", w)
		}
		if isOwnerVar(k) {
			if env[k], err = expand(v); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkEnvironmentFile fails when an EnvironmentFile may set one of ownerVars: it wins over Environment, and systemd
// reads it only when it starts the service, so poimo-agent does not guess.
func checkEnvironmentFile(path string, optional bool) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && optional {
		return nil
	}
	if err != nil {
		return fmt.Errorf("its EnvironmentFile cannot be read: %v", err)
	}
	for _, v := range ownerVars {
		if strings.Contains(string(b), v) {
			return fmt.Errorf("its EnvironmentFile %s mentions %s", path, v)
		}
	}
	return nil
}

// unitDefinition reads the environment of the unit file at path, without its drop-ins.
func unitDefinition(path string) (definition, error) {
	def := unitAt(path)
	b, err := os.ReadFile(path)
	if err != nil {
		return def, err
	}
	def.env, err = unitEnv(string(b), def.home)
	return def, err
}

// unitEnv is the ownerVars that a unit file's [Service] section sets.
func unitEnv(unit, home string) (map[string]string, error) {
	env, section, service := map[string]string{}, "", false
	var files []string
	expand := func(v string) (string, error) { return expandSpecifiers(v, home) }
	for _, line := range unitLines(unit) {
		if strings.HasPrefix(line, "[") {
			section = line
			service = service || section == "[Service]"
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("its line %q is not a unit's", line)
		}
		if section != "[Service]" {
			continue
		}
		v = strings.TrimSpace(v)
		switch strings.TrimSpace(k) {
		case "Environment":
			if v == "" { // an empty value drops what was set before
				env = map[string]string{}
			}
			if err := addEnvironment(env, v, expand); err != nil {
				return nil, err
			}
		case "EnvironmentFile":
			if v == "" {
				files = nil
			} else {
				files = append(files, v)
			}
		}
	}
	if !service {
		return nil, errors.New("it has no [Service] section")
	}
	for _, f := range files {
		path, optional := strings.CutPrefix(f, "-")
		path, err := expand(path)
		if err != nil {
			return nil, err
		}
		if err := checkEnvironmentFile(path, optional); err != nil {
			return nil, err
		}
	}
	return env, nil
}

// unitLines are a unit file's lines, trimmed, without comments and blank lines, and with continued lines joined.
func unitLines(unit string) []string {
	var out []string
	open := false
	for _, line := range strings.Split(unit, "\n") {
		line = strings.TrimSpace(line)
		if line == "" && !open || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		text, more := strings.CutSuffix(line, `\`)
		if more {
			text += " "
		}
		if open {
			out[len(out)-1] += text
		} else {
			out = append(out, text)
		}
		open = more
	}
	return out
}

// expandSpecifiers undoes %% and expands %h. The others need systemd.
func expandSpecifiers(v, home string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] != '%' {
			b.WriteByte(v[i])
			continue
		}
		i++
		switch {
		case i < len(v) && v[i] == '%':
			b.WriteByte('%')
		case i < len(v) && v[i] == 'h' && home != "":
			b.WriteString(home)
		default:
			return "", fmt.Errorf("its value %q has a specifier poimo-agent does not know", v)
		}
	}
	return b.String(), nil
}

// systemdWords splits a value as systemd does, and as systemctl show quotes it: at spaces outside single or double
// quotes, with C escapes. It fails on an open quote and on an escape it does not know.
func systemdWords(s string) ([]string, error) {
	var words []string
	var b strings.Builder
	in, quote := false, byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\':
			i++
			if i == len(s) {
				return nil, fmt.Errorf("its value %q ends in a backslash", s)
			}
			in = true
			switch e := s[i]; e {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 's':
				b.WriteByte(' ')
			case '\\', '"', '\'', '$', '`', ' ':
				b.WriteByte(e)
			case 'x':
				if i+2 >= len(s) {
					return nil, fmt.Errorf("its value %q has an escape poimo-agent does not know", s)
				}
				n, err := strconv.ParseUint(s[i+1:i+3], 16, 8)
				if err != nil {
					return nil, fmt.Errorf("its value %q has an escape poimo-agent does not know", s)
				}
				b.WriteByte(byte(n))
				i += 2
			default:
				return nil, fmt.Errorf("its value %q has an escape poimo-agent does not know", s)
			}
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				b.WriteByte(c)
			}
		case c == '"' || c == '\'':
			quote, in = c, true
		case c == '$' && !in && i+1 < len(s) && s[i+1] == '\'': // systemctl show quotes control characters as $'...'
		case c == ' ' || c == '\t':
			if in {
				words = append(words, b.String())
				b.Reset()
				in = false
			}
		default:
			b.WriteByte(c)
			in = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("its value %q has an open quote", s)
	}
	if in {
		words = append(words, b.String())
	}
	return words, nil
}

// unitExecutable is the first word of a unit's ExecStart= as systemdQuote writes it, or "".
func unitExecutable(unit string) string {
	for _, line := range strings.Split(unit, "\n") {
		v, ok := strings.CutPrefix(line, "ExecStart=\"")
		if !ok {
			continue
		}
		var b strings.Builder
		for i := 0; i < len(v); i++ {
			switch c := v[i]; {
			case c == '"':
				return b.String()
			case c == '\\' && i+1 < len(v):
				i++
				if v[i] == 'n' {
					b.WriteByte('\n')
				} else {
					b.WriteByte(v[i])
				}
			case (c == '%' || c == '$') && i+1 < len(v) && v[i+1] == c:
				i++
				b.WriteByte(c)
			default:
				b.WriteByte(c)
			}
		}
		return ""
	}
	return ""
}
