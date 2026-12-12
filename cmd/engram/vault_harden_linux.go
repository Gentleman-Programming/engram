package main

import (
	"fmt"
	"io"

	"golang.org/x/sys/unix"
)

// vaultHardenProcess makes the broker process non-dumpable before it reads
// the passphrase, so other processes of the same user cannot open its
// /proc/<pid>/fd entries (the stdio pipe) or read its memory. A failure is
// reported and is not fatal.
func vaultHardenProcess(human io.Writer) {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		_, _ = fmt.Fprintf(human, "engram vault: could not make this process non-dumpable (%v); other processes of this user may be able to read its memory\n", err)
	}
}
