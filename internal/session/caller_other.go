//go:build !darwin && !linux

package session

import (
	"errors"
	"net"
)

var errNoCaller = errors.New("this system does not say which process calls")

func callerOf(*net.UnixConn) (caller, error) { return caller{}, errNoCaller }
func callerProgram(caller) (string, error)   { return "", errNoCaller }
func processOf(int) (process, error)         { return process{}, errNoCaller }
