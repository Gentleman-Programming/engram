package broker

import (
	"errors"
	"net"
	"net/http"
	"os"
	"runtime"
	"testing"
)

func TestSecondBrokerOnSameVaultIsAlreadyRunning(t *testing.T) {
	e := newEnv(t)
	second, err := Start(e.dir, e.vault)
	if !errors.Is(err, ErrAlreadyRunning) {
		if second != nil {
			_ = second.Close()
		}
		t.Fatalf("second Start: err = %v, want ErrAlreadyRunning", err)
	}
	// The first broker still serves.
	if r := e.do(t, "GET", "/v1/entries", nil, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("first broker stopped answering: %d %s", r.status, r.body)
	}
}

func TestStaleSocketFileIsReplaced(t *testing.T) {
	dir, v := newVault(t)
	path := SocketPath(dir)
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = l.Close()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("stale socket file was not left behind: %v", err)
	}

	b, err := Start(dir, v)
	if err != nil {
		t.Fatalf("Start over a stale socket: %v", err)
	}
	defer func() { _ = b.Close() }()
	if r := (&testEnv{client: socketClient(path)}).do(t, "GET", "/v1/entries", nil, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("broker over a stale socket does not answer: %d %s", r.status, r.body)
	}
}

func TestCloseRemovesSocketAndStopsServing(t *testing.T) {
	dir, v := newVault(t)
	b, err := Start(dir, v)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := os.Lstat(SocketPath(dir)); err != nil {
		t.Fatalf("socket file missing while serving: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := b.Wait(); err != nil {
		t.Fatalf("Wait after Close: %v", err)
	}
	if _, err := os.Lstat(SocketPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("socket file left after Close (stat err = %v)", err)
	}
	if conn, err := net.Dial("unix", SocketPath(dir)); err == nil {
		_ = conn.Close()
		t.Fatalf("something still accepts connections after Close")
	}
	if err := b.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// A new broker can start on the same vault.
	again, err := Start(dir, v)
	if err != nil {
		t.Fatalf("Start after Close: %v", err)
	}
	_ = again.Close()
}

func TestSocketIsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no file modes; the vault directory's owner-only ACL applies")
	}
	e := newEnv(t)
	info, err := os.Lstat(SocketPath(e.dir))
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket mode = %o, want 600", perm)
	}
}
