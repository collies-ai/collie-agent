package cli

import (
	"errors"
	"log"
	"os"
	"path/filepath"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/service"
)

// collie-agent was renamed poimo-agent (goal 255). A machine set up before keeps working and moves over by itself the
// first time its service runs the new binary, which is what a self-update does:
//
//   - the binary: collie-agent is renamed poimo-agent, and collie-agent becomes a link to it, so scripts, PATH and
//     muscle memory keep working;
//   - the service: poimo-agent's (ai.poimo.poimo-agent, poimo-agent.service) is installed pointing at poimo-agent,
//     and collie-agent's is retired. The new one starts while this process still holds the profile's lock, so it
//     waits for it (run --service retries); retiring the old one ends this process and releases the lock. Two
//     services never run the same profile at once.
//
// The profile's directory stays where it is (config.Resolve), and so do the environment variables (agentEnv).
// POIMO_AGENT_NO_MIGRATE=1 leaves everything as it was.

// migrateBinary renames a collie-agent binary to poimo-agent and links collie-agent to it. It returns the binary to
// run and update from now on: exe itself when there is nothing to move or it cannot be moved (a read-only directory,
// a package manager's), which is fine, since the binary answers to both names.
func migrateBinary(exe string, logger *log.Logger) string {
	if exe == "" || filepath.Base(exe) != config.LegacyAppName {
		return exe
	}
	target := filepath.Join(filepath.Dir(exe), config.AppName)
	if _, err := os.Lstat(target); err == nil {
		return exe
	}
	if err := os.Rename(exe, target); err != nil {
		logger.Printf("kept %s: could not rename it to %s: %v", exe, target, err)
		return exe
	}
	if err := os.Symlink(config.AppName, exe); err != nil {
		if err := os.Rename(target, exe); err != nil {
			logger.Printf("renamed %s to %s but could not link the old name nor move it back: %v", exe, target, err)
			return target
		}
		logger.Printf("kept %s: could not link it to %s: %v", exe, target, err)
		return exe
	}
	logger.Printf("renamed %s to %s; %s is now a link to it", exe, target, filepath.Base(exe))
	return target
}

// migrateService moves the profile from collie-agent's service to poimo-agent's. It returns true when the new service
// is installed and the old one retired while this process kept running (it was not the old service itself): then
// this process must stop and leave the profile to the new service.
func (a *App) migrateService(p config.Profile, exe string, logger *log.Logger) bool {
	if exe == "" {
		return false
	}
	legacy, err := service.New(service.Options{GOOS: a.GOOS, Home: a.Home, UID: a.UID, Run: a.Commander, Profile: p, Legacy: true})
	if err != nil {
		return false
	}
	current, err := service.New(service.Options{GOOS: a.GOOS, Home: a.Home, UID: a.UID, Run: a.Commander, Profile: p})
	if err != nil || !fileExists(legacy.Path()) || fileExists(current.Path()) {
		return false
	}
	env, err := envFrom(a.Getenv)
	if err != nil {
		logger.Printf("kept the %s service: %v", legacy.Name(), err)
		return false
	}
	if err := current.Install(service.Spec{Profile: p, Executable: exe, Env: env}); err != nil {
		logger.Printf("kept the %s service: installing %s failed: %v", legacy.Name(), current.Name(), err)
		_ = current.Uninstall()
		return false
	}
	// launchd may leave a job it just loaded for a "speculative" spawn that never comes: start it now, so it is
	// waiting for the profile's lock when the old service lets go of it.
	if err := current.Start(); err != nil {
		logger.Printf("kept the %s service: starting %s failed: %v", legacy.Name(), current.Name(), err)
		_ = current.Uninstall()
		return false
	}
	logger.Printf("installed and started the %s service; retiring %s", current.Name(), legacy.Name())
	// When this process is the old service, the next call ends it and the new service takes the profile's lock.
	if err := legacy.Retire(); err != nil {
		// Once the old service's file is gone it cannot come back: keep the new one, which is installed and started,
		// rather than leave the machine with none. Only an old service still in place is kept instead.
		if fileExists(legacy.Path()) {
			logger.Printf("could not retire %s (%v): keeping it and removing %s", legacy.Name(), err, current.Name())
			if err := current.Uninstall(); err != nil {
				logger.Printf("removing %s: %v", current.Name(), err)
			}
			return false
		}
		logger.Printf("retiring %s did not finish cleanly (%v); %s runs this profile from now on", legacy.Name(), err, current.Name())
	}
	return true
}

// serviceManagerFor is the profile's service as it is installed: collie-agent's while a machine set up before the
// rename has not moved yet (start, stop, restart and status act on it), poimo-agent's otherwise.
func (a *App) serviceManagerFor(p config.Profile) (service.Manager, error) {
	current, err := a.serviceManager(p)
	if err != nil || fileExists(current.Path()) {
		return current, err
	}
	legacy, err := service.New(service.Options{GOOS: a.GOOS, Home: a.Home, UID: a.UID, Run: a.Commander, Profile: p, Legacy: true})
	if err == nil && fileExists(legacy.Path()) {
		return legacy, nil
	}
	return current, nil
}

// retireLegacyService removes collie-agent's service for `service install` and `service uninstall`, which replace or
// remove the profile's service as a whole. It returns the name it removed, or "".
func (a *App) retireLegacyService(p config.Profile) (string, error) {
	legacy, err := service.New(service.Options{GOOS: a.GOOS, Home: a.Home, UID: a.UID, Run: a.Commander, Profile: p, Legacy: true})
	if err != nil || !fileExists(legacy.Path()) {
		return "", nil //nolint:nilerr // an OS without a service manager has no old service either
	}
	if err := legacy.Uninstall(); err != nil {
		return "", err
	}
	return legacy.Name(), nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}
