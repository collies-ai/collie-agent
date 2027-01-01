package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
)

// Launchd manages a launchd user agent in ~/Library/LaunchAgents.
type Launchd struct {
	Home    string
	UID     int
	Run     Commander
	Profile config.Profile
	// Legacy is collie-agent's service from before the rename (LegacyLaunchdLabel, collie-agent.log).
	Legacy bool
	// Sleep waits between launchctl retries; nil means time.Sleep. Tests replace it.
	Sleep func(time.Duration)
}

// Name is the launchd label.
func (l *Launchd) Name() string {
	if l.Legacy {
		return LegacyLaunchdLabel(l.Profile)
	}
	return LaunchdLabel(l.Profile)
}

// Path is ~/Library/LaunchAgents/<label>.plist.
func (l *Launchd) Path() string {
	return filepath.Join(l.Home, "Library", "LaunchAgents", l.Name()+".plist")
}

// LogPath is where the agent's output goes: ~/Library/Logs/poimo-agent[-<profile>].log.
func (l *Launchd) LogPath() string {
	name := config.AppName
	if l.Legacy {
		name = config.LegacyAppName
	}
	return filepath.Join(l.Home, "Library", "Logs", name+l.Profile.Suffix()+".log")
}

func (l *Launchd) domain() string { return "gui/" + strconv.Itoa(l.UID) }

// Render returns the plist. It starts at login, and launchd restarts it when it exits with an error; a clean exit
// (the machine was revoked or is not paired) leaves it stopped.
func (l *Launchd) Render(s Spec) (string, error) {
	if err := validateSpec(s); err != nil {
		return "", err
	}
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n<dict>\n")
	key(&b, "Label")
	str(&b, l.Name())
	key(&b, "ProgramArguments")
	b.WriteString("\t<array>\n")
	for _, a := range append([]string{s.Executable}, s.Args()...) {
		b.WriteString("\t")
		str(&b, a)
	}
	b.WriteString("\t</array>\n")
	if len(s.Env) > 0 {
		key(&b, "EnvironmentVariables")
		b.WriteString("\t<dict>\n")
		keys := make([]string, 0, len(s.Env))
		for k := range s.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString("\t")
			key(&b, k)
			b.WriteString("\t")
			str(&b, s.Env[k])
		}
		b.WriteString("\t</dict>\n")
	}
	key(&b, "RunAtLoad")
	b.WriteString("\t<true/>\n")
	key(&b, "KeepAlive")
	b.WriteString("\t<dict>\n\t\t<key>SuccessfulExit</key>\n\t\t<false/>\n\t</dict>\n")
	key(&b, "ThrottleInterval")
	b.WriteString("\t<integer>10</integer>\n")
	// Interactive, the priority of an app: the sessions do work a person asked for. Background kept the agent and
	// everything it starts (the sessions, their test suites and builds) on the efficiency cores with throttled I/O: a
	// collie Rails suite took 238 s instead of 27 s. Standard still makes launchd spawn it as a daemon, at base
	// priority 20 instead of an app's 31: on a busy Mac 8 CPU-bound workers took 19 s instead of 9 s.
	key(&b, "ProcessType")
	str(&b, "Interactive")
	key(&b, "StandardOutPath")
	str(&b, l.LogPath())
	key(&b, "StandardErrorPath")
	str(&b, l.LogPath())
	b.WriteString("</dict>\n</plist>\n")
	return b.String(), nil
}

func key(b *bytes.Buffer, k string) {
	b.WriteString("\t<key>")
	_ = xml.EscapeText(b, []byte(k))
	b.WriteString("</key>\n")
}

func str(b *bytes.Buffer, v string) {
	b.WriteString("\t<string>")
	_ = xml.EscapeText(b, []byte(v))
	b.WriteString("</string>\n")
}

// How long Install waits for launchd to let go of a booted-out job, and how often it looks.
const (
	launchdBootoutTimeout = 15 * time.Second
	launchdBootoutPoll    = 250 * time.Millisecond
)

// launchdBootstrapBackoff are the waits between bootstrap attempts that fail with EIO.
var launchdBootstrapBackoff = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second}

// install writes the plist and (re)loads it with launchctl bootstrap.
//
// bootout returns before launchd has finished tearing the old job down, and a bootstrap in that window fails with
// "Bootstrap failed: 5: Input/output error". So Install waits until launchctl print no longer knows the label, then
// bootstraps, retrying on EIO. If it still fails the error says how to load the agent by hand.
func (l *Launchd) install(s Spec) error {
	plist, err := l.Render(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.LogPath()), 0o755); err != nil {
		return err
	}
	if err := writeFile(l.Path(), plist); err != nil {
		return err
	}
	// A previous version may be loaded: unload it first, ignoring "not loaded".
	_, _ = l.Run("launchctl", "bootout", l.target())
	l.waitUntilGone()
	return l.bootstrap()
}

// target is the service target of launchctl: gui/<uid>/<label>.
func (l *Launchd) target() string { return l.domain() + "/" + l.Name() }

// bootstrap loads the plist, retrying while launchd is still tearing down a job that was just booted out. If it still
// fails the error says how to load the agent by hand.
func (l *Launchd) bootstrap() error {
	var out string
	var err error
	for attempt := 0; ; attempt++ {
		out, err = l.Run("launchctl", "bootstrap", l.domain(), l.Path())
		if err == nil {
			return nil
		}
		if attempt >= len(launchdBootstrapBackoff) || !launchdBusy(out, err) {
			break
		}
		l.sleep(launchdBootstrapBackoff[attempt])
	}
	if launchdBusy(out, err) {
		// Out of retries while launchd was still busy: wait for the old job once more and make a last attempt, so a
		// teardown that just finished does not leave the agent unloaded.
		l.waitUntilGone()
		if out, err = l.Run("launchctl", "bootstrap", l.domain(), l.Path()); err == nil {
			return nil
		}
	}
	return fmt.Errorf("launchctl bootstrap: %v: %s\nThe agent is not loaded. Load it with: launchctl bootstrap %s %s",
		err, out, l.domain(), shellQuote(l.Path()))
}

// loaded asks launchctl print whether launchd knows the label. Only launchd's own "not found" means no: any other
// failure leaves the state unknown and is returned.
func (l *Launchd) loaded() (bool, error) {
	out, err := l.Run("launchctl", "print", l.target())
	if err == nil {
		return true, nil
	}
	if launchdNotFound(out, err) {
		return false, nil
	}
	return false, fmt.Errorf("launchctl print %s: %v: %s", l.target(), err, out)
}

// installed reports whether the plist exists.
func (l *Launchd) installed() bool {
	_, err := os.Stat(l.Path())
	return err == nil
}

// start loads the plist when launchd does not know the agent (stopped, or never loaded since login), and otherwise
// asks launchd to run it; an agent already running keeps running.
func (l *Launchd) start() error {
	if !l.installed() {
		return ErrNotInstalled
	}
	loaded, err := l.loaded()
	if err != nil {
		return err
	}
	if !loaded {
		return l.bootstrap()
	}
	if out, err := l.Run("launchctl", "kickstart", l.target()); err != nil {
		return fmt.Errorf("launchctl kickstart %s: %v: %s", l.target(), err, out)
	}
	return nil
}

// stop unloads the agent (bootout), so KeepAlive does not bring it back. The plist stays: launchd loads it again at
// the next login, or Start does.
func (l *Launchd) stop() error {
	loaded, err := l.loaded()
	if err != nil {
		return err
	}
	if !loaded {
		if !l.installed() {
			return ErrNotInstalled
		}
		return nil // already stopped
	}
	if out, err := l.Run("launchctl", "bootout", l.target()); err != nil && !launchdNotFound(out, err) {
		return fmt.Errorf("launchctl bootout %s: %v: %s", l.target(), err, out)
	}
	l.waitUntilGone()
	return nil
}

// restart kills the running agent and starts it again (kickstart -k), or loads it when launchd does not know it.
// The agent gets SIGTERM, so it stops its sessions as on any shutdown.
func (l *Launchd) restart() error {
	if !l.installed() {
		return ErrNotInstalled
	}
	loaded, err := l.loaded()
	if err != nil {
		return err
	}
	if !loaded {
		return l.bootstrap()
	}
	if out, err := l.Run("launchctl", "kickstart", "-k", l.target()); err != nil {
		return fmt.Errorf("launchctl kickstart -k %s: %v: %s", l.target(), err, out)
	}
	return nil
}

// shellQuote single-quotes s for a POSIX shell when it holds anything but safe characters.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+:@,", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// waitUntilGone polls launchctl print until launchd no longer knows the label, for at most launchdBootoutTimeout.
// Any other answer than "loaded" or "not found" ends the wait: the bootstrap that follows reports the real problem.
func (l *Launchd) waitUntilGone() {
	target := l.domain() + "/" + l.Name()
	for waited := time.Duration(0); ; waited += launchdBootoutPoll {
		if _, err := l.Run("launchctl", "print", target); err != nil || waited >= launchdBootoutTimeout {
			return
		}
		l.sleep(launchdBootoutPoll)
	}
}

// launchdBusy reports whether bootstrap failed with EIO, which launchd returns while the old job is still going away.
func launchdBusy(out string, err error) bool {
	return exitCode(err) == 5 || strings.Contains(out, "Input/output error")
}

func (l *Launchd) sleep(d time.Duration) {
	if l.Sleep != nil {
		l.Sleep(d)
		return
	}
	time.Sleep(d)
}

// uninstall unloads the agent and deletes the plist. A label launchd does not know is already stopped; any other
// bootout failure is returned before the plist is touched, so the CLI never says it removed an agent that still runs.
func (l *Launchd) uninstall() error {
	target := l.domain() + "/" + l.Name()
	if out, err := l.Run("launchctl", "print", target); err != nil {
		// Only a job launchd confirms it does not know is already stopped. Any other failure (permissions, the
		// service manager) leaves its state unknown: keep the plist and say so.
		if !launchdNotFound(out, err) {
			return fmt.Errorf("launchctl print %s: %v: %s", target, err, out)
		}
	} else if out, err := l.Run("launchctl", "bootout", target); err != nil && !launchdNotFound(out, err) {
		return fmt.Errorf("launchctl bootout %s: %v: %s", target, err, out)
	}
	if err := os.Remove(l.Path()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// launchdNotFoundExit is launchctl's exit status for an unknown service (ESRCH as reported by launchctl: 113).
const launchdNotFoundExit = 113

// launchdNotFound reports whether launchctl failed because the job is not loaded, and nothing else: exit 113, or
// launchctl's own "Could not find service" message.
func launchdNotFound(out string, err error) bool {
	if err == nil {
		return false
	}
	return exitCode(err) == launchdNotFoundExit || strings.Contains(out, "Could not find service")
}

// Status asks launchctl print about the label.
func (l *Launchd) Status() (Status, error) {
	st := Status{Path: l.Path()}
	if _, err := os.Stat(l.Path()); err == nil {
		st.Installed = true
	}
	out, err := l.Run("launchctl", "print", l.domain()+"/"+l.Name())
	if err != nil {
		st.Detail = "not loaded"
		return st, nil
	}
	st.Detail = "loaded"
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "state = "); ok {
			st.Detail = v
			st.Running = v == "running"
			break
		}
	}
	return st, nil
}

// retire removes the plist and then boots the job out. When the caller is that job, launchd stops it there, so the
// plist goes first: launchd never starts it again, whether or not the bootout returns.
func (l *Launchd) retire() error {
	if err := os.Remove(l.Path()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if out, err := l.Run("launchctl", "bootout", l.target()); err != nil && !launchdNotFound(out, err) {
		return fmt.Errorf("launchctl bootout %s: %v: %s", l.target(), err, out)
	}
	return nil
}

// refresh rewrites the plist when it is not the one Install writes now and reloads the job. launchd reads a plist
// only when the job is bootstrapped (kickstart -k reuses the loaded one), and a job cannot reload itself: booting it
// out ends the process that would bootstrap it again. So a one-shot helper job, reloadLabel, does it: it removes its
// boots the agent out, bootstraps and starts it from the new plist, removes its own plist and boots itself out.
func (l *Launchd) refresh(s Spec) (bool, error) {
	plist, err := refreshed(l.Path(), s, l.Render, plistExecutable)
	if err != nil || plist == "" {
		return false, err
	}
	if err := writeFile(l.Path(), plist); err != nil {
		return false, err
	}
	if err := writeFile(l.reloadPath(), l.renderReload()); err != nil {
		return true, err
	}
	helper := l.domain() + "/" + l.reloadLabel()
	_, _ = l.Run("launchctl", "bootout", helper) // one left over from an earlier attempt
	if out, err := l.Run("launchctl", "bootstrap", l.domain(), l.reloadPath()); err != nil {
		_ = os.Remove(l.reloadPath())
		return true, fmt.Errorf("launchctl bootstrap %s: %v: %s", l.reloadPath(), err, out)
	}
	// launchd may leave a job it just loaded waiting for a "speculative" spawn that never comes.
	if out, err := l.Run("launchctl", "kickstart", helper); err != nil {
		return true, fmt.Errorf("launchctl kickstart %s: %v: %s", helper, err, out)
	}
	return true, nil
}

// Outdated reports whether the installed plist is not the one install writes now.
func (l *Launchd) Outdated(s Spec) (bool, error) {
	plist, err := refreshed(l.Path(), s, l.Render, plistExecutable)
	return plist != "", err
}

// OwnedByProcess compares this process with the pid of launchctl print.
func (l *Launchd) OwnedByProcess() (*Owned, error) {
	job, err := l.printed()
	pid, _ := strconv.Atoi(job.pid)
	return ownedByProcess(l, pid, err)
}

// OwnedByFolder reads the plist at Path and the job launchd has loaded under the label: with another HOME, Path is not
// where the real one is, and a plist can change after it was loaded.
func (l *Launchd) OwnedByFolder() (*Owned, error) {
	var defs []definition
	if def, err := plistDefinition(l.Path()); err == nil {
		defs = append(defs, def)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, l.unknownFolder(l.Path(), err)
	}
	job, err := l.printed()
	if err != nil {
		// Without launchd's answer a plist of another folder is still refused as such.
		var other *OtherFolderError
		if _, ownErr := l.ownedBy(defs); errors.As(ownErr, &other) {
			return nil, other
		}
		return nil, fmt.Errorf("%w. Nothing was changed", err)
	}
	if !job.loaded {
		return l.ownedBy(defs)
	}
	loaded := launchAgentAt(job.path)
	loaded.env = job.env
	folder, err := loaded.folder()
	if err != nil {
		return nil, l.unknownFolder(job.path, err)
	}
	// A plist deleted while its job is loaded leaves only the job.
	if def, err := plistDefinition(job.path); err == nil {
		if now, err := def.folder(); err != nil {
			return nil, l.unknownFolder(job.path, err)
		} else if !sameFolder(now, folder) {
			// A job cannot be loaded again in place: unload it, and the plist is all there is.
			return nil, &StaleError{Name: l.Name(), File: job.path, Folder: folder, fix: "launchctl bootout " + l.target()}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, l.unknownFolder(job.path, err)
	}
	return l.ownedBy(append(defs, loaded))
}

func (l *Launchd) ownedBy(defs []definition) (*Owned, error) {
	o, err := ownedByFolder(l, l.Name(), l.Path(), l.Profile, defs)
	var unknown *UnknownFolderError
	if errors.As(err, &unknown) {
		return nil, l.unknownFolder(unknown.File, unknown.Err)
	}
	return o, err
}

func (l *Launchd) unknownFolder(file string, err error) error {
	return &UnknownFolderError{Name: l.Name(), File: file, Err: err,
		remove: []string{"launchctl bootout " + l.target(), "rm " + shellQuote(file)}}
}

// launchdJob is what launchctl print says about a job.
type launchdJob struct {
	loaded    bool
	pid, path string
	env       map[string]string // the ownerVars of its plist
}

// printed asks launchctl print about the label. Its own fields are indented by one tab, those of the groups inside it
// by more.
func (l *Launchd) printed() (launchdJob, error) {
	out, err := ask(l.Run, "launchctl", "print", l.target())
	if launchdNotFound(out, err) {
		return launchdJob{}, nil
	}
	if err != nil {
		return launchdJob{}, fmt.Errorf("launchctl print %s: %v: %s", l.target(), err, out)
	}
	job := launchdJob{loaded: true, env: map[string]string{}}
	group := ""
	for _, line := range strings.Split(out, "\n") {
		field, ok := strings.CutPrefix(line, "\t")
		if !ok {
			continue
		}
		if inner, ok := strings.CutPrefix(field, "\t"); ok {
			if k, v, ok := strings.Cut(inner, " => "); ok && group == "environment" && isOwnerVar(k) {
				job.env[k] = v
			}
			continue
		}
		k, v, _ := strings.Cut(field, " = ")
		group = ""
		switch {
		case v == "{":
			group = k
		case k == "pid":
			job.pid = v
		case k == "path":
			job.path = v
		}
	}
	if job.path == "" {
		return launchdJob{}, fmt.Errorf("launchctl print %s does not say which plist is loaded", l.target())
	}
	return job, nil
}

// launchAgentAt is the definition at path with no environment: what <home>/Library/LaunchAgents says by itself.
func launchAgentAt(path string) definition {
	def := definition{file: path, env: map[string]string{}}
	if home, ok := strings.CutSuffix(filepath.Dir(path), filepath.FromSlash("/Library/LaunchAgents")); ok {
		def.home = home
	}
	return def
}

// plistDefinition reads the environment of the plist at path.
func plistDefinition(path string) (definition, error) {
	def := launchAgentAt(path)
	b, err := os.ReadFile(path)
	if err != nil {
		return def, err
	}
	def.env, err = plistEnv(b)
	return def, err
}

// plistEnv is the ownerVars in a plist's EnvironmentVariables. It fails on anything but a whole XML plist of a job.
func plistEnv(doc []byte) (map[string]string, error) {
	type node struct {
		XMLName xml.Name
		Text    string `xml:",chardata"`
		Nodes   []node `xml:",any"`
	}
	var root node
	d := xml.NewDecoder(bytes.NewReader(doc))
	if err := d.Decode(&root); err != nil {
		return nil, fmt.Errorf("it is not an XML plist: %v", err)
	}
	if root.XMLName.Local != "plist" || len(root.Nodes) != 1 || root.Nodes[0].XMLName.Local != "dict" {
		return nil, errors.New("it is not the plist of a launchd job")
	}
	// pairs calls f for each key of a dict.
	pairs := func(dict node, f func(key string, value node) error) error {
		if len(dict.Nodes)%2 != 0 {
			return errors.New("its plist has a key without a value")
		}
		for i := 0; i < len(dict.Nodes); i += 2 {
			if dict.Nodes[i].XMLName.Local != "key" {
				return errors.New("its plist has a value without a key")
			}
			if err := f(dict.Nodes[i].Text, dict.Nodes[i+1]); err != nil {
				return err
			}
		}
		return nil
	}
	env, job := map[string]string{}, false
	err := pairs(root.Nodes[0], func(k string, v node) error {
		switch k {
		case "ProgramArguments", "Program":
			job = true
		case "EnvironmentVariables":
			if v.XMLName.Local != "dict" {
				return errors.New("its EnvironmentVariables is not a dict")
			}
			return pairs(v, func(k string, v node) error {
				if isOwnerVar(k) {
					if v.XMLName.Local != "string" {
						return fmt.Errorf("its %s is not a string", k)
					}
					env[k] = v.Text
				}
				return nil
			})
		}
		return nil
	})
	if err == nil && !job {
		err = errors.New("its plist names no program")
	}
	return env, err
}

// plistExecutable is the first of a plist's ProgramArguments, or "".
func plistExecutable(plist string) string {
	_, rest, ok := strings.Cut(plist, "<key>ProgramArguments</key>")
	if !ok {
		return ""
	}
	_, rest, ok = strings.Cut(rest, "<string>")
	if !ok {
		return ""
	}
	v, _, ok := strings.Cut(rest, "</string>")
	if !ok {
		return ""
	}
	return html.UnescapeString(v)
}

// reloadLabel is the label of Refresh's helper job: <label>.reload.
func (l *Launchd) reloadLabel() string { return l.Name() + ".reload" }

// reloadPath is the helper's plist, in the profile's directory: launchd ends a job whose plist leaves
// ~/Library/LaunchAgents, and one left there by a helper that never ran would run at every login.
func (l *Launchd) reloadPath() string {
	return filepath.Join(l.Profile.Dir, l.reloadLabel()+".plist")
}

// renderReload is the helper job's plist: a one-line shell script that writes to the agent's log. It waits up to 30 s for
// launchd to let go of the agent (as Install does) and retries the bootstrap while launchd answers EIO.
func (l *Launchd) renderReload() string {
	q := shellQuote
	target := l.target()
	script := strings.Join([]string{
		"launchctl bootout " + q(target),
		"i=0; while launchctl print " + q(target) + " >/dev/null 2>&1 && [ $i -lt 120 ]; do sleep 0.25; i=$((i+1)); done",
		"i=0; until launchctl bootstrap " + q(l.domain()) + " " + q(l.Path()) + "; do i=$((i+1)); [ $i -ge 10 ] && break; sleep 1; done",
		"launchctl kickstart " + q(target),
		"rm -f " + q(l.reloadPath()),
		"launchctl bootout " + q(l.domain()+"/"+l.reloadLabel()),
	}, "; ") // one line: launchd keeps only the first line of an argument
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	key(&b, "Label")
	str(&b, l.reloadLabel())
	key(&b, "ProgramArguments")
	b.WriteString("\t<array>\n")
	for _, a := range []string{"/bin/sh", "-c", script} {
		b.WriteString("\t")
		str(&b, a)
	}
	b.WriteString("\t</array>\n")
	key(&b, "RunAtLoad")
	b.WriteString("\t<true/>\n")
	key(&b, "StandardOutPath")
	str(&b, l.LogPath())
	key(&b, "StandardErrorPath")
	str(&b, l.LogPath())
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}
