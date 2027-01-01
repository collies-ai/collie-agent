package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// fakeServices stands in for the service manager of one machine, systemd or launchd: it knows the services of its
// user's real home whatever environment poimo-agent runs with, as the real ones do.
type fakeServices struct {
	home string
	// pid is the main process of every service it has: this process, unless a test says otherwise.
	pid int
	// loaded are launchd's jobs, label to plist. systemd needs none: it has every unit in its folder.
	loaded map[string]string
	// down makes every command fail.
	down bool
}

func (f *fakeServices) run(name string, args ...string) (string, error) {
	if f.down {
		return "Failed to connect", errors.New("exit status 1")
	}
	switch {
	case name == "launchctl" && len(args) > 1:
		label := args[1][strings.LastIndex(args[1], "/")+1:]
		switch args[0] {
		case "print":
			plist, ok := f.loaded[label]
			if !ok {
				return "Could not find service", errors.New("exit status 113")
			}
			return fmt.Sprintf("%s = {\n\tactive count = 1\n\tpath = %s\n\tstate = running\n\n\tpid = %d\n\tcoalition = {\n\t\tpid = 1\n\t}\n}", args[1], plist, f.pid), nil
		case "bootout":
			delete(f.loaded, label)
		case "bootstrap":
			f.loaded[strings.TrimSuffix(filepath.Base(args[2]), ".plist")] = args[2]
		}
	case name == "systemctl" && len(args) > 1 && args[1] == "show":
		unit := args[len(args)-1]
		path := filepath.Join(f.home, ".config", "systemd", "user", unit)
		b, err := os.ReadFile(path)
		if err != nil {
			return "LoadState=not-found\nMainPID=0\nFragmentPath=\nEnvironment=", nil
		}
		if !strings.Contains(string(b), "ExecStart=") {
			return "LoadState=bad-setting\nMainPID=0\nEnvironment=\nFragmentPath=" + path, nil
		}
		var env []string
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "Environment="); ok {
				env = append(env, v)
			}
		}
		return fmt.Sprintf("MainPID=%d\nLoadState=loaded\nEnvironment=%s\nFragmentPath=%s", f.pid, strings.Join(env, " "), path), nil
	}
	return "", nil
}

// changes are the commands that reached the service manager and are not questions.
func (h *harness) changes() []string {
	var out []string
	for _, c := range h.commands {
		if !strings.HasPrefix(c, "launchctl print ") && !strings.HasPrefix(c, "systemctl --user show ") &&
			!strings.HasPrefix(c, "systemctl --user is-active ") && !strings.HasPrefix(c, "loginctl show-user ") {
			out = append(out, c)
		}
	}
	return out
}
