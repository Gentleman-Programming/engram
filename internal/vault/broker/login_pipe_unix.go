//go:build !windows

package broker

import (
	"io"
	"os"
	"os/exec"
)

// debugPipes creates the two pipes of the DevTools protocol. With
// --remote-debugging-pipe the browser reads commands from fd 3 and writes
// answers to fd 4; exec.Cmd.ExtraFiles puts the browser's ends there, and
// every other descriptor of the broker is close-on-exec. It returns the
// flags for the browser, the broker's ends, and a function that closes the
// browser's ends in this process once the browser has started.
func debugPipes(cmd *exec.Cmd) (flags []string, toBrowser io.WriteCloser, fromBrowser io.ReadCloser, closeChildEnds func(), err error) {
	browserIn, brokerOut, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	brokerIn, browserOut, err := os.Pipe()
	if err != nil {
		_ = browserIn.Close()
		_ = brokerOut.Close()
		return nil, nil, nil, nil, err
	}
	cmd.ExtraFiles = []*os.File{browserIn, browserOut}
	closeChildEnds = func() {
		_ = browserIn.Close()
		_ = browserOut.Close()
	}
	return []string{"--remote-debugging-pipe"}, brokerOut, brokerIn, closeChildEnds, nil
}
