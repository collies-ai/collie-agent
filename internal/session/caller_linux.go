package session

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
)

func callerOf(conn *net.UnixConn) (caller, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return caller{}, err
	}
	var cred *syscall.Ucred
	var failed error
	if err := raw.Control(func(fd uintptr) {
		cred, failed = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return caller{}, err
	}
	if failed != nil {
		return caller{}, failed
	}
	return caller{uid: int(cred.Uid), pid: int(cred.Pid)}, nil
}

func callerProgram(c caller) (string, error) { return os.Readlink(fmt.Sprintf("/proc/%d/exe", c.pid)) }

func processOf(pid int) (process, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return process{}, err
	}
	// The name, in parentheses, can have anything: what follows starts at field 3.
	text := string(b)
	fields := strings.Fields(text[strings.LastIndexByte(text, ')')+1:])
	if len(fields) < 20 {
		return process{}, errors.New("/proc has a form poimo-agent does not know")
	}
	parent, errParent := strconv.Atoi(fields[1])
	started, errStarted := strconv.ParseUint(fields[19], 10, 64)
	return process{pid: pid, parent: parent, started: started}, errors.Join(errParent, errStarted)
}
