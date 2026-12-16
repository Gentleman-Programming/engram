package broker

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// The tests replace the ssh client with this test binary. When the
// environment says so, init turns the process into a fake ssh before the
// test framework parses its flags: it records its argument vector, writes
// "out:<command>" to stdout and "err:<command>" to stderr, reports any
// standard input it received, and exits with the chosen status.
const (
	fakeSSHEnv       = "ENGRAM_BROKER_TEST_FAKE_SSH"
	fakeSSHRecordEnv = "ENGRAM_BROKER_TEST_FAKE_SSH_RECORD"
	fakeSSHExitEnv   = "ENGRAM_BROKER_TEST_FAKE_SSH_EXIT"
)

func init() {
	if os.Getenv(fakeSSHEnv) != "1" {
		return
	}
	args := os.Args[1:]
	if path := os.Getenv(fakeSSHRecordEnv); path != "" {
		raw, _ := json.Marshal(args)
		_ = os.WriteFile(path, raw, 0o600)
	}
	command := ""
	if len(args) > 0 {
		command = args[len(args)-1]
	}
	stdin, _ := io.ReadAll(os.Stdin)
	_, _ = fmt.Fprintf(os.Stdout, "out:%s\n", command)
	if len(stdin) > 0 {
		fmt.Fprintf(os.Stderr, "stdin:%d\n", len(stdin))
	}
	fmt.Fprintf(os.Stderr, "err:%s\n", command)
	code, _ := strconv.Atoi(os.Getenv(fakeSSHExitEnv))
	os.Exit(code)
}

// fakeSSH makes the broker start the fake and returns the file where the fake
// records its argument vector. The file does not exist until the fake runs.
func fakeSSH(t *testing.T, exit int) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("test binary: %v", err)
	}
	old := SSHProgram
	SSHProgram = self
	t.Cleanup(func() { SSHProgram = old })
	record := shortTempDir(t) + string(os.PathSeparator) + "argv.json"
	t.Setenv(fakeSSHEnv, "1")
	t.Setenv(fakeSSHRecordEnv, record)
	t.Setenv(fakeSSHExitEnv, strconv.Itoa(exit))
	return record
}

func recordedArgs(t *testing.T, record string) []string {
	t.Helper()
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("the fake ssh did not run: %v", err)
	}
	var args []string
	if err := json.Unmarshal(raw, &args); err != nil {
		t.Fatalf("parse recorded args: %v", err)
	}
	return args
}

func assertNotStarted(t *testing.T, record string) {
	t.Helper()
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("ssh was started (record file stat err = %v)", err)
	}
}

// Hang mode: the fake prints "started", starts a grandchild that inherits
// its stdout and stderr and sleeps, then sleeps itself. Killing the fake
// leaves the pipes open in the grandchild, as a ProxyCommand would.
const (
	fakeSSHHangEnv       = "ENGRAM_BROKER_TEST_FAKE_SSH_HANG"
	fakeSSHGrandchildEnv = "ENGRAM_BROKER_TEST_GRANDCHILD"
)

func init() {
	if os.Getenv(fakeSSHGrandchildEnv) == "1" {
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}
	if os.Getenv(fakeSSHHangEnv) == "" {
		return
	}
	_, _ = fmt.Fprintln(os.Stdout, "started")
	self, _ := os.Executable()
	child := exec.Command(self)
	child.Env = append(os.Environ(), fakeSSHGrandchildEnv+"=1", fakeSSHHangEnv+"=")
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Start(); err == nil {
		_ = os.WriteFile(os.Getenv(fakeSSHHangEnv), []byte(strconv.Itoa(child.Process.Pid)), 0o600)
	}
	time.Sleep(60 * time.Second)
	os.Exit(0)
}
