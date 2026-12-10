//go:build !linux

package main

import "io"

// vaultHardenProcess has no equivalent here yet: on Windows it would be a
// restrictive process ACL, which is not built. See docs/VAULT.md.
func vaultHardenProcess(io.Writer) {}
