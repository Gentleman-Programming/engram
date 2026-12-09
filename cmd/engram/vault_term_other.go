//go:build !linux && !darwin && !windows

package main

import (
	"errors"
	"os"
)

// The vault commands are supported on Linux, macOS and Windows. On any other
// system no input counts as a terminal, so every command that needs a
// passphrase refuses to run instead of reading a secret with echo on.

// vaultIsTerminal always reports false on unsupported systems.
func vaultIsTerminal(*os.File) bool { return false }

// vaultDisableEcho always fails on unsupported systems.
func vaultDisableEcho(*os.File) (func() error, error) {
	return nil, errors.New("terminal input for the vault is not supported on this system")
}
