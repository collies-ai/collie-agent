package session

import (
	"errors"
	"net"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

var libSystem struct {
	getsockopt func(fd, level, name int32, value unsafe.Pointer, length *uint32) int32
	pidpath    func(token *[8]uint32, buffer unsafe.Pointer, size uint32) int32
	pidinfo    func(pid, flavor int32, arg uint64, buffer unsafe.Pointer, size int32) int32
}

// loadLibSystem finds the functions, without cgo.
var loadLibSystem = sync.OnceValue(func() (err error) {
	defer func() {
		if recover() != nil { // RegisterLibFunc does when a function is gone
			err = errors.New("this macOS does not have the functions that tell which process calls")
		}
	}()
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return err
	}
	purego.RegisterLibFunc(&libSystem.getsockopt, lib, "getsockopt")
	purego.RegisterLibFunc(&libSystem.pidpath, lib, "proc_pidpath_audittoken")
	purego.RegisterLibFunc(&libSystem.pidinfo, lib, "proc_pidinfo")
	return nil
})

// From <sys/un.h> and <sys/proc_info.h>.
const (
	solLocal        = 0
	localPeerToken  = 6
	procPidTBSDInfo = 3
	pidPathMax      = 4 * 1024
)

func callerOf(conn *net.UnixConn) (c caller, err error) {
	if err := loadLibSystem(); err != nil {
		return c, err
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return c, err
	}
	code, size := int32(-1), uint32(unsafe.Sizeof(c.token))
	if err := raw.Control(func(fd uintptr) {
		code = libSystem.getsockopt(int32(fd), solLocal, localPeerToken, unsafe.Pointer(&c.token), &size)
	}); err != nil {
		return c, err
	}
	if code != 0 || size != uint32(unsafe.Sizeof(c.token)) {
		return c, errors.New("macOS does not say who called")
	}
	c.uid, c.pid = int(c.token[1]), int(c.token[5])
	return c, nil
}

func callerProgram(c caller) (string, error) {
	buffer := make([]byte, pidPathMax)
	n := libSystem.pidpath(&c.token, unsafe.Pointer(&buffer[0]), uint32(len(buffer)))
	if n <= 0 {
		return "", errors.New("the caller is gone or runs another program")
	}
	return string(buffer[:n]), nil
}

// bsdInfo is struct proc_bsdinfo.
type bsdInfo struct {
	flags, status, xstatus, pid, ppid  uint32
	uid, gid, ruid, rgid, svuid, svgid uint32
	_                                  uint32
	comm                               [16]byte
	name                               [32]byte
	nfiles, pgid, pjobc, tdev, tpgid   uint32
	nice                               int32
	startSec, startUsec                uint64
}

func processOf(pid int) (process, error) {
	if err := loadLibSystem(); err != nil {
		return process{}, err
	}
	var info bsdInfo
	size := int32(unsafe.Sizeof(info))
	if libSystem.pidinfo(int32(pid), procPidTBSDInfo, 0, unsafe.Pointer(&info), size) != size || int(info.pid) != pid {
		return process{}, errors.New("there is no such process of this user")
	}
	return process{pid: pid, parent: int(info.ppid), started: info.startSec*1e6 + info.startUsec}, nil
}
