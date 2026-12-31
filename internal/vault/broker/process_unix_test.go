//go:build !windows

package broker

import "syscall"

// processAlive reports whether the process with pid is still running. The
// broker waits for the browser, so an exited one is not left as a zombie.
func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}
