package main

import "golang.org/x/sys/unix"

const (
	vaultIoctlGetTermios = unix.TIOCGETA
	vaultIoctlSetTermios = unix.TIOCSETA
)
