package cli

import "syscall"

const ioctlGetTermios = syscall.TIOCGETA

const ioctlSetTermios = syscall.TIOCSETA
