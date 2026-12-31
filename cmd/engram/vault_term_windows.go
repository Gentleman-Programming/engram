//go:build windows

package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// vaultIsTerminal reports whether f is a Windows console. Pipes, files and
// mintty (Git Bash) pseudo-terminals are not consoles.
func vaultIsTerminal(f *os.File) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}

// vaultDisableEcho turns off console echo, keeping line input, and returns a
// function that restores the previous console mode.
func vaultDisableEcho(f *os.File) (func() error, error) {
	h := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return nil, err
	}
	noEcho := mode&^windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT
	if err := windows.SetConsoleMode(h, noEcho); err != nil {
		return nil, err
	}
	return func() error { return windows.SetConsoleMode(h, mode) }, nil
}
