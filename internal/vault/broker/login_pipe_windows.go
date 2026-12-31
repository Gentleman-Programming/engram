//go:build windows

package broker

import (
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// debugPipes creates the two anonymous pipes of the DevTools protocol. The
// browser gets its ends as inherited handles named by
// --remote-debugging-io-pipes; the handle list of the new process holds only
// those two, and the broker's ends are never inheritable. It returns the
// flags for the browser, the broker's ends, and a function that closes the
// browser's ends in this process once the browser has started.
func debugPipes(cmd *exec.Cmd) (flags []string, toBrowser io.WriteCloser, fromBrowser io.ReadCloser, closeChildEnds func(), err error) {
	var browserIn, brokerOut, brokerIn, browserOut syscall.Handle
	if err := syscall.CreatePipe(&browserIn, &brokerOut, nil, 0); err != nil {
		return nil, nil, nil, nil, err
	}
	if err := syscall.CreatePipe(&brokerIn, &browserOut, nil, 0); err != nil {
		_ = syscall.CloseHandle(browserIn)
		_ = syscall.CloseHandle(brokerOut)
		return nil, nil, nil, nil, err
	}
	closeChildEnds = func() {
		_ = syscall.CloseHandle(browserIn)
		_ = syscall.CloseHandle(browserOut)
	}
	for _, h := range []syscall.Handle{browserIn, browserOut} {
		if err := syscall.SetHandleInformation(h, syscall.HANDLE_FLAG_INHERIT, syscall.HANDLE_FLAG_INHERIT); err != nil {
			closeChildEnds()
			_ = syscall.CloseHandle(brokerOut)
			_ = syscall.CloseHandle(brokerIn)
			return nil, nil, nil, nil, err
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: []syscall.Handle{browserIn, browserOut}}
	flags = []string{"--remote-debugging-pipe", "--remote-debugging-io-pipes=" + strconv.FormatUint(uint64(browserIn), 10) + "," + strconv.FormatUint(uint64(browserOut), 10)}
	return flags, os.NewFile(uintptr(brokerOut), "devtools-to-browser"), os.NewFile(uintptr(brokerIn), "devtools-from-browser"), closeChildEnds, nil
}
