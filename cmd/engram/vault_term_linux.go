package main

import "golang.org/x/sys/unix"

const (
	vaultIoctlGetTermios = unix.TCGETS
	vaultIoctlSetTermios = unix.TCSETS
)
