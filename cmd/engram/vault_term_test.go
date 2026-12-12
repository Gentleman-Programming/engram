package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The other vault tests replace the terminal check with a stub. This one runs
// the real check for each system against inputs an agent's subprocess has.
func TestVaultIsTerminalRefusesNonTerminals(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()
	file, err := os.Create(filepath.Join(t.TempDir(), "stdin.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	for name, f := range map[string]*os.File{"pipe": r, "file": file, "null device": null} {
		if vaultIsTerminal(f) {
			t.Errorf("vaultIsTerminal(%s) = true, want false", name)
		}
		if _, err := vaultDisableEcho(f); err == nil {
			t.Errorf("vaultDisableEcho(%s) succeeded on a non-terminal", name)
		}
	}
}
