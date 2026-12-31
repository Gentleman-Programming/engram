//go:build linux || darwin

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// vaultIsTerminal reports whether f is a terminal.
func vaultIsTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), vaultIoctlGetTermios)
	return err == nil
}

// vaultDisableEcho turns off terminal echo, keeping canonical line input and
// signals, and returns a function that restores the previous settings.
func vaultDisableEcho(f *os.File) (func() error, error) {
	fd := int(f.Fd())
	old, err := unix.IoctlGetTermios(fd, vaultIoctlGetTermios)
	if err != nil {
		return nil, err
	}
	noEcho := *old
	noEcho.Lflag &^= unix.ECHO
	noEcho.Lflag |= unix.ICANON | unix.ISIG
	noEcho.Iflag |= unix.ICRNL
	if err := unix.IoctlSetTermios(fd, vaultIoctlSetTermios, &noEcho); err != nil {
		return nil, err
	}
	return func() error { return unix.IoctlSetTermios(fd, vaultIoctlSetTermios, old) }, nil
}
