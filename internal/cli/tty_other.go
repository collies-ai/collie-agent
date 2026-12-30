//go:build !darwin && !linux

package cli

import "errors"

// stdinIsTerminal is false where poimo-agent cannot tell a terminal apart: pair asks nothing there.
func stdinIsTerminal() bool { return false }

func hideInput() (restore func(), err error) { return nil, errors.New("not supported on this system") }
