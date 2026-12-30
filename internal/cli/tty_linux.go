package cli

import "syscall"

const ioctlGetTermios = syscall.TCGETS

const ioctlSetTermios = syscall.TCSETS
