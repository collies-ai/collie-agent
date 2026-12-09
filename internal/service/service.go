// Package service registers `poimo-agent run` as a per-user service: a launchd user agent on macOS and a systemd
// user unit on Linux. Each profile gets its own service name, so a second profile runs as a second service.
package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/collies-ai/collie-agent/internal/config"
)

// Spec is what a service runs.
type Spec struct {
	Profile config.Profile
	// Executable is the absolute path of the poimo-agent binary.
	Executable string
	// Env is passed to the service: PATH (so it finds the agent CLIs later) and the config overrides in use.
	Env map[string]string
}

// Args are the arguments the service passes to poimo-agent.
func (s Spec) Args() []string {
	args := []string{"run", "--service"}
	if !s.Profile.IsDefault() {
		args = append(args, "--profile", s.Profile.Name)
	}
	return args
}

// Status is what the OS says about the service.
type Status struct {
	Installed bool   // the plist or unit file exists
	Running   bool   // the OS reports it running
	Detail    string // the OS's own words (launchd state, systemd ActiveState)
	Path      string // the plist or unit file
	Warning   string // something that keeps the service from running unattended, such as systemd lingering off
}

// Commander runs an OS command and returns its combined output. Tests replace it.
type Commander func(name string, args ...string) (string, error)

// ExecCommander runs the command for real.
func ExecCommander(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Manager installs, removes and inspects the service of one profile.
type Manager interface {
	// Name is the launchd label or the systemd unit name.
	Name() string
	// Path is the plist or unit file.
	Path() string
	// Render returns the plist or unit file contents.
	Render(Spec) (string, error)
	Install(Spec) error
	Uninstall() error
	Status() (Status, error)
	// Start starts the installed service; one already running keeps running.
	Start() error
	// Stop stops the service until the next login or Start. It stays installed.
	Stop() error
	// Restart stops the service if it runs and starts it again, so it rereads its config and binary. It does not
	// rewrite the plist or unit: Install does that.
	Restart() error
	// Retire removes the plist or unit first and then stops the service, so it is never started again. Unlike
	// Uninstall it works from inside the service itself, which stopping it ends.
	Retire() error
	// Refresh brings an installed plist or unit up to what Install writes for the spec now, after an update changed
	// it, and has the service manager reload it, which restarts the service: called from inside the service, it ends
	// the calling process soon after. It returns false and does nothing when the file is current or not installed.
	Refresh(Spec) (bool, error)
}

// ErrNotInstalled means start or restart found no plist or unit file.
var ErrNotInstalled = errors.New("the service is not installed (run `poimo-agent service install`)")

// ErrUnsupported means the OS has no service manager poimo-agent knows.
var ErrUnsupported = errors.New("service install supports macOS (launchd) and Linux (systemd) only")

// Options say where the service manager keeps its files.
type Options struct {
	GOOS    string
	Home    string // the user's home directory
	UID     int
	Run     Commander
	Profile config.Profile
	// Legacy is the service collie-agent installed before the rename (sh.collies.collie-agent, collie-agent.service).
	Legacy bool
}

// New returns the Manager for opts.GOOS.
func New(opts Options) (Manager, error) {
	if opts.Run == nil {
		opts.Run = ExecCommander
	}
	switch opts.GOOS {
	case "darwin":
		return &Launchd{Home: opts.Home, UID: opts.UID, Run: opts.Run, Profile: opts.Profile, Legacy: opts.Legacy}, nil
	case "linux":
		cfg := os.Getenv("XDG_CONFIG_HOME")
		if cfg == "" || !filepath.IsAbs(cfg) {
			cfg = filepath.Join(opts.Home, ".config")
		}
		return &Systemd{ConfigHome: cfg, UID: opts.UID, Run: opts.Run, Profile: opts.Profile, Legacy: opts.Legacy}, nil
	default:
		return nil, ErrUnsupported
	}
}

// LaunchdLabel is the launchd label of a profile: ai.poimo.poimo-agent, or ai.poimo.poimo-agent-<profile>.
func LaunchdLabel(p config.Profile) string { return "ai.poimo." + config.AppName + p.Suffix() }

// SystemdUnit is the systemd unit of a profile: poimo-agent.service, or poimo-agent-<profile>.service.
func SystemdUnit(p config.Profile) string { return config.AppName + p.Suffix() + ".service" }

// LegacyLaunchdLabel is the label collie-agent used before the rename: sh.collies.collie-agent[-<profile>].
func LegacyLaunchdLabel(p config.Profile) string {
	return "sh.collies." + config.LegacyAppName + p.Suffix()
}

// LegacySystemdUnit is the unit collie-agent used before the rename: collie-agent[-<profile>].service.
func LegacySystemdUnit(p config.Profile) string {
	return config.LegacyAppName + p.Suffix() + ".service"
}

// exitCode is the exit status of a failed command, or -1 when err is not an exit status.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// refreshed is what Refresh writes at path: render(s), with the binary the installed file already runs when it names
// one, so a refresh changes the service's definition and never which binary it runs (s.Executable may be a resolved
// symlink, such as a versioned Homebrew path). It returns "" when the file is missing or already current.
func refreshed(path string, s Spec, render func(Spec) (string, error), executable func(string) string) (string, error) {
	got, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if exe := executable(string(got)); filepath.IsAbs(exe) {
		s.Executable = exe
	}
	want, err := render(s)
	if err != nil || want == string(got) {
		return "", err
	}
	return want, nil
}

func writeFile(path, contents string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(contents), 0o644)
}

func validateSpec(s Spec) error {
	if !filepath.IsAbs(s.Executable) {
		return fmt.Errorf("executable %q must be an absolute path", s.Executable)
	}
	return nil
}
