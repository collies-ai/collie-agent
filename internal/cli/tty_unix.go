//go:build darwin || linux

package cli

import (
	"os"
	"syscall"
	"unsafe"
)

// stdinIsTerminal reports whether the process's stdin is a terminal. It asks the terminal driver for its settings
// (tcgetattr): character devices that are not terminals, such as /dev/null, fail it.
func stdinIsTerminal() bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), ioctlGetTermios, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// hideInput turns the terminal's echo off until restore is called.
func hideInput() (restore func(), err error) {
	var was syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), ioctlGetTermios, uintptr(unsafe.Pointer(&was))); errno != 0 {
		return nil, errno
	}
	hidden := was
	hidden.Lflag &^= syscall.ECHO
	set := func(t *syscall.Termios) error {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), ioctlSetTermios, uintptr(unsafe.Pointer(t))); errno != 0 {
			return errno
		}
		return nil
	}
	if err := set(&hidden); err != nil {
		return nil, err
	}
	return func() { _ = set(&was) }, nil
}
