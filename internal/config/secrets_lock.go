package config

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// secretsLockWait is how long a change waits for another one, which takes some seconds at most.
var secretsLockWait = 30 * time.Second

// LockSecrets keeps every other process and goroutine from changing the profile's test accounts and saved passwords, from
// the read a change starts with to its write: without it, of two at once one is lost. It is not reentrant.
func (p Profile) LockSecrets() (unlock func(), err error) {
	if err := p.EnsureDir(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(p.Dir, secretsLockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for end := time.Now().Add(secretsLockWait); ; time.Sleep(10 * time.Millisecond) {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil // closing it lets go of the lock
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) || time.Now().After(end) {
			f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, errors.New("another poimo-agent is changing the saved accounts and does not end: nothing was changed")
			}
			return nil, err
		}
	}
}
