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

// migrateService moves the profile from collie-agent's service to poimo-agent's, when this process is the old service:
// a copy of poimo-agent started some other way leaves it alone (service.Owned). It returns true when the new service
// is installed and the old one retired: then this process, which the service manager is about to stop, must leave the
// profile to the new service.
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
	oldService, err := legacy.OwnedByProcess()
	if err != nil {
		logger.Printf("left the installed %s service alone: %v", legacy.Name(), err)
		return false
	}
	// There is no new service's file where this process looks, but there may be one somewhere else.
	newService, err := current.OwnedByFolder()
	if err != nil {
		logger.Printf("kept the %s service: %v", legacy.Name(), err)
		return false
	}
	env, err := envFrom(a.Getenv)
	if err != nil {
		logger.Printf("kept the %s service: %v", legacy.Name(), err)
		return false
	}
	if err := newService.Install(service.Spec{Profile: p, Executable: exe, Env: env}); err != nil {
		logger.Printf("kept the %s service: installing %s failed: %v", legacy.Name(), current.Name(), err)
		_ = newService.Uninstall()
		return false
	}
	// launchd may leave a job it just loaded for a "speculative" spawn that never comes: start it now, so it is
	// waiting for the profile's lock when the old service lets go of it.
	if err := newService.Start(); err != nil {
		logger.Printf("kept the %s service: starting %s failed: %v", legacy.Name(), current.Name(), err)
		_ = newService.Uninstall()
		return false
	}
	logger.Printf("installed and started the %s service; retiring %s", current.Name(), legacy.Name())
	// This process is the old service: the next call ends it and the new service takes the profile's lock.
	if err := oldService.Retire(); err != nil {
		// Once the old service's file is gone it cannot come back: keep the new one, which is installed and started,
		// rather than leave the machine with none. Only an old service still in place is kept instead.
		if fileExists(legacy.Path()) {
			logger.Printf("could not retire %s (%v): keeping it and removing %s", legacy.Name(), err, current.Name())
			if err := newService.Uninstall(); err != nil {
				logger.Printf("removing %s: %v", current.Name(), err)
			}
			return false
		}
		logger.Printf("retiring %s did not finish cleanly (%v); %s runs this profile from now on", legacy.Name(), err, current.Name())
	}
	return true
}

// serviceManagerFor is the profile's service as it is installed: collie-agent's while a machine set up before the
// rename has not moved yet, poimo-agent's otherwise.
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

// legacyService is collie-agent's service, for the commands that act on it until it moves and for `service install` and
// `service uninstall`, which replace or remove the profile's service as a whole. owned is nil when there is none; the
// error says it is not this command's to change.
func (a *App) legacyService(p config.Profile) (m service.Manager, owned *service.Owned, err error) {
	m, err = service.New(service.Options{GOOS: a.GOOS, Home: a.Home, UID: a.UID, Run: a.Commander, Profile: p, Legacy: true})
	if err != nil {
		return nil, nil, err
	}
	owned, err = m.OwnedByFolder()
	if err != nil || !owned.Installed() {
		return m, nil, err
	}
	return m, owned, nil
}

// ownService is the profile's service, proven to be this command's: poimo-agent's, or collie-agent's when only that one
// is installed. Both are looked for wherever the service manager has them, not only in this command's home.
func (a *App) ownService(p config.Profile) (service.Manager, *service.Owned, error) {
	m, err := a.serviceManager(p)
	if err != nil {
		return nil, nil, err
	}
	own, err := m.OwnedByFolder()
	if err != nil || own.Installed() {
		return m, own, err
	}
	if legacy, old, err := a.legacyService(p); err != nil || old != nil {
		return legacy, old, err
	}
	return m, own, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}
