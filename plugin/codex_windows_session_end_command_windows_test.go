//go:build windows

package plugin_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func runCodexWindowsManifestCommand(t *testing.T, command, input, port string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return runCodexWindowsManifestCommandContext(t, ctx, command, input, port)
}

const manifestProcessTest = "-test.run=^TestCodexWindowsManifestProcess$"

func newCodexManifestCommand(t *testing.T, ctx context.Context, command string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := exec.CommandContext(ctx, self, manifestProcessTest, "--", command)
	// Bound inherited-pipe draining after cancellation as well as the command process.
	run.WaitDelay = time.Second
	return run
}

func runCodexWindowsManifestCommandContext(t *testing.T, ctx context.Context, command, input, port string) (string, string, int) {
	t.Helper()
	run := newCodexManifestCommand(t, ctx, command)
	run.Env = append(os.Environ(), "ENGRAM_PORT="+port)
	run.Stdin = strings.NewReader(input)
	var stdout, stderr strings.Builder
	run.Stdout = &stdout
	run.Stderr = &stderr
	err := run.Run()
	if ctx.Err() != nil {
		t.Fatalf("run manifest command canceled: %v (process error: %v), stdout=%q stderr=%q", ctx.Err(), err, stdout.String(), stderr.String())
	}
	if err == nil {
		return stdout.String(), stderr.String(), 0
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		return stdout.String(), stderr.String(), exitErr.ExitCode()
	}
	t.Fatalf("run manifest command: %v", err)
	return "", "", -1
}

func TestCodexWindowsManifestCommandCancellation(t *testing.T) {
	const modeKey = "ENGRAM_TEST_MANIFEST_CANCELLATION"
	if mode := os.Getenv(modeKey); mode != "" {
		ctx, cancel := context.WithCancel(context.Background())
		if mode == "deadline" {
			cancel()
			ctx, cancel = context.WithDeadline(context.Background(), time.Unix(0, 0))
		} else {
			cancel()
		}
		defer cancel()
		runCodexWindowsManifestCommandContext(t, ctx, "exit 23", "", "")
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"canceled", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, self, "-test.run=^TestCodexWindowsManifestCommandCancellation$")
			cmd.Env = append(os.Environ(), modeKey+"="+mode)
			output, err := cmd.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatalf("diagnostic subprocess timed out: %v", ctx.Err())
			}
			want := context.Canceled.Error()
			if mode == "deadline" {
				want = context.DeadlineExceeded.Error()
			}
			if err == nil || !strings.Contains(string(output), "run manifest command canceled: "+want) {
				t.Fatalf("error=%v output=%s, want explicit %s diagnostic", err, output, want)
			}
		})
	}
}

func TestCodexWindowsManifestProcess(t *testing.T) {
	if len(os.Args) == 4 && os.Args[1] == manifestProcessTest && os.Args[2] == "--" {
		runInManifestJob(t, os.Args[3])
		return
	}

	// Observe the exact PowerShell process before canceling its parent.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run := newCodexManifestCommand(t, ctx, `powershell.exe -NoProfile -NonInteractive -Command "[Console]::Out.WriteLine($PID); [Threading.Thread]::Sleep(10000)"`)
	out, err := run.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = run.Wait()
	}()
	var pid uint32
	if _, err := fmt.Fscanln(out, &pid); err != nil {
		t.Fatal(err)
	}
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(process) }()
	if state, err := windows.WaitForSingleObject(process, 0); err != nil || state != uint32(windows.WAIT_TIMEOUT) || ctx.Err() != nil {
		t.Fatalf("expected active PowerShell before cancellation: state=%d err=%v ctx=%v", state, err, ctx.Err())
	}
	cancel()
	if state, err := windows.WaitForSingleObject(process, 1000); err != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatalf("PowerShell survived manifest cancellation: state=%d err=%v", state, err)
	}
}

// A private process owns a non-inheritable job before cmd can create children.
// Killing just cmd on timeout leaves PowerShell running past fixture cleanup.
func runInManifestJob(t *testing.T, command string) {
	t.Helper()
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		t.Fatal(err)
	}
	if err = windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		t.Fatal(err)
	}
	// Keep the only job handle open until this process exits, including cancellation.
	cmd := exec.Command("cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: "/D /S /C " + command}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			os.Exit(exit.ExitCode())
		}
		t.Fatal(err)
	}
	os.Exit(0)
}
