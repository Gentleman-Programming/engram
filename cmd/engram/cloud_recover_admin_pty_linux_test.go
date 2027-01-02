package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"golang.org/x/sys/unix"
)

func recoveryPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	return master, slave
}

func TestRecoverAdminNoTerminalProbe(t *testing.T) {
	binary := buildCompatibilityBinary(t)
	master, slave := recoveryPTY(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "cloud", "bootstrap", "recover-admin")
	cmd.Env = []string{"TERM=xterm-256color", "ENGRAM_NO_UPDATE_CHECK=1", "HOME=" + t.TempDir()}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, &stderr
	err := cmd.Run()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || stderr.String() != "usage: engram cloud bootstrap recover-admin --username <name>\n" {
		t.Fatalf("exit: %v, stderr: %q", err, stderr.String())
	}
	_ = slave.Close()
	// Linux reports EIO once the last slave closes and all output is drained.
	out, err := io.ReadAll(master)
	if err != nil && !errors.Is(err, unix.EIO) {
		t.Fatal(err)
	}
	if len(out) != 0 {
		t.Fatalf("expected silent stdout (no OSC or cursor query), got %q", out)
	}
}

func TestRecoverAdminHiddenInput(t *testing.T) {
	master, slave := recoveryPTY(t)
	store := &recoveryStoreStub{marker: true, credentials: cloudstore.DashboardCredentials{
		PrincipalID: "admin-id", Username: "alice", Role: cloudstore.PrincipalRoleAdmin,
	}}
	oldStdin, oldOpen := os.Stdin, openRecoveryStore
	t.Cleanup(func() { os.Stdin, openRecoveryStore = oldStdin, oldOpen })
	os.Stdin = slave
	openRecoveryStore = func(cloud.Config) (adminRecoveryStore, error) { return store, nil }

	done := make(chan error, 1)
	go func() { done <- recoverAdmin(t.Context(), "alice") }()
	// Wait for the reader, not just the prompt: echo is disabled after printing.
	deadline := time.Now().Add(5 * time.Second)
	for {
		state, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
		if err != nil {
			t.Fatal(err)
		}
		if state.Lflag&unix.ECHO == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("password reader did not disable echo")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := master.WriteString("private\nprivate\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil || store.writes != 1 {
			t.Fatalf("recovery: %v, writes: %d", err, store.writes)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not finish")
	}
	_ = slave.Close()
	if out, err := io.ReadAll(master); len(out) != 0 || !errors.Is(err, unix.EIO) {
		t.Fatalf("unexpected terminal echo: %d bytes, err: %v", len(out), err)
	}
}
