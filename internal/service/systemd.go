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
	b.WriteString("Documentation=https://github.com/collies-ai/collie-agent\n")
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

// Install writes the unit, reloads systemd and enables and starts the unit.
func (d *Systemd) Install(s Spec) error {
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

// Uninstall stops and disables the unit, deletes it and reloads systemd. If stopping fails the file is kept, so the
// CLI never says it removed a service that still runs. With the file already gone, systemd may still have the unit
// loaded and running: it is stopped, and only a unit systemd confirms it does not know counts as already stopped.
func (d *Systemd) Uninstall() error {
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

// Start starts the unit; a unit already running keeps running.
func (d *Systemd) Start() error {
	if _, err := os.Stat(d.Path()); err != nil {
		return ErrNotInstalled
	}
	if out, err := d.Run("systemctl", "--user", "start", d.Name()); err != nil {
		return fmt.Errorf("systemctl --user start %s: %v: %s", d.Name(), err, out)
	}
	return nil
}

// Stop stops the unit. It stays enabled: systemd starts it again at the next login, or Start does.
func (d *Systemd) Stop() error {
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

// Restart restarts the unit, or starts it when it was stopped.
func (d *Systemd) Restart() error {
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

// Retire disables the unit, removes it and reloads systemd, and only then stops it: when the caller is that unit,
// the stop ends it, and nothing is left to start it again. The stop is queued (--no-block): stopping a unit kills
// every process in its cgroup, so a caller inside it would see its own systemctl killed and report a failure.
func (d *Systemd) Retire() error {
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

// Refresh rewrites the unit when it is not the one Install writes now, reloads systemd and queues a restart of the
// unit. --no-block: systemd stops the calling process to restart it, so waiting for the job would never return.
func (d *Systemd) Refresh(s Spec) (bool, error) {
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
