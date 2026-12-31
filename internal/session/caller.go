package session

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// Who is at the other end of a session's private socket. What protects is that the caller descends from the session: a
// program of this user can pass for another program, but not for a child of a process that did not start it.

// caller is the process that connected, as the system says.
type caller struct {
	uid, pid int
	token    [8]uint32 // macOS's audit token, which is another one once the process runs another program
}

// process is one process now. started tells it from a later one with the same id; only its order matters.
type process struct {
	pid, parent int
	started     uint64
}

var errCaller = errors.New("this program was not started by the QA session")

// checkCaller says whether a connection comes from program, run by this user somewhere under the session's process. It gives
// a second check, for right before the answer: the caller may have ended or changed meanwhile.
func checkCaller(conn *net.UnixConn, program string, session process) (again func() error, err error) {
	c, err := callerOf(conn)
	if err != nil {
		return nil, errCaller
	}
	first, err := processOf(c.pid)
	if err != nil {
		return nil, errCaller
	}
	again = func() error {
		if c.uid != os.Getuid() {
			return errCaller
		}
		if path, err := callerProgram(c); err != nil || !sameProgram(path, program) {
			return errCaller
		}
		if now, err := processOf(c.pid); err != nil || now.started != first.started || !descends(now, session) {
			return errCaller
		}
		return nil
	}
	return again, again()
}

// descends walks from a process up to the session's. Without a parent in the middle the chain is lost: that is a refusal.
func descends(p, session process) bool {
	for range 64 {
		if p.pid == session.pid {
			return p.started == session.started
		}
		if p.parent <= 1 {
			return false
		}
		parent, err := processOf(p.parent)
		if err != nil || parent.started > p.started {
			return false // another process has the parent's id now
		}
		p = parent
	}
	return false
}

func sameProgram(path, program string) bool {
	path = strings.TrimSuffix(path, " (deleted)") // Linux, once an update replaced it
	if path == program {
		return true
	}
	a, errA := os.Stat(path)
	b, errB := os.Stat(program)
	return errA == nil && errB == nil && os.SameFile(a, b)
}

// resolved is a program's path as the system names the processes that run it.
func resolved(program string) string {
	if path, err := filepath.EvalSymlinks(program); err == nil {
		return path
	}
	return program
}
