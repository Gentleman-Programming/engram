//go:build windows

package vault

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockFile blocks until it holds an exclusive LockFileEx lock on the first
// byte of file. The lock belongs to the handle, so two opens in one process
// also exclude each other, and the system drops it when the process dies.
func lockFile(file *os.File) error {
	event, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(event) }()
	var overlapped windows.Overlapped
	overlapped.HEvent = event
	err = windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &overlapped)
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		var done uint32
		return windows.GetOverlappedResult(windows.Handle(file.Fd()), &overlapped, &done, true)
	}
	return err
}

func unlockFile(file *os.File) error {
	var overlapped windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &overlapped)
}
