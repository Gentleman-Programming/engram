//go:build linux

package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Gentleman-Programming/engram/v3/internal/vault/broker"
)

// A process of the same user that is not the harness tries to open the
// broker's standard-input pipe through /proc/<pid>/fd and write a request.
// The broker is not dumpable, so /proc refuses it; and a line written
// without the channel key would change nothing anyway.
func TestVaultServeStdioPipeCannotBeUsedByAnotherProcess(t *testing.T) {
	cfg, _, _ := brokerTestConfig(t)
	s, _ := startKeyed(t, cfg, testVaultPass)
	if got := s.ask(`{"id":1,"op":"session","name":"agent","token_sha256":"` + testTokenHash(testHarnessTok) + `"}`); got != `{"id":1,"ok":true}` {
		t.Fatalf("session: %q", got)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(int(s.in.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	// The attacker: a separate shell process, started in a new session.
	script := fmt.Sprintf(`for f in /proc/%d/fd/*; do if [ "$(readlink "$f")" = "pipe:[%d]" ]; then printf '%%s\n' '{"id":99,"op":"grant","session":"agent","entry":"vps"}' > "$f" && echo wrote "$f" && exit 0; fi; done; echo none; exit 1`, os.Getpid(), st.Ino)
	attack := func() bool {
		out, err := exec.Command("setsid", "sh", "-c", script).CombinedOutput()
		t.Logf("attacker: %s err=%v", strings.TrimSpace(string(out)), err)
		if err == nil {
			if got := s.verify(s.readLine()); got != `{"id":0,"ok":false,"error":"the request is not authenticated with the channel key"}` {
				t.Fatalf("broker answered the injected line with %q", got)
			}
		}
		return err == nil
	}
	// The broker made the process non-dumpable, so /proc refuses the attacker.
	if attack() {
		t.Errorf("another process opened the broker's stdio pipe although the process is not dumpable")
	}
	// Without that protection the line gets through, and the channel key
	// alone refuses it.
	setDumpable(t, true)
	t.Cleanup(func() { setDumpable(t, true) })
	if !attack() {
		t.Errorf("the attacker could not reach the pipe even with the process dumpable; the mac path was not exercised")
	}
	if got := s.ask(`{"id":2,"op":"grants"}`); strings.Contains(got, `"vps"`) {
		t.Fatalf("a process other than the harness granted itself an entry through the stdio pipe: %s", got)
	}
}

func setDumpable(t *testing.T, on bool) {
	t.Helper()
	v := uintptr(0)
	if on {
		v = 1
	}
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, v, 0, 0, 0); err != nil {
		t.Fatalf("set dumpable: %v", err)
	}
}

func dumpable(t *testing.T) int {
	t.Helper()
	v, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
	if err != nil {
		t.Fatalf("get dumpable: %v", err)
	}
	return v
}

// Both serve modes make the process non-dumpable before reading the
// passphrase, so other processes of the user cannot open its /proc entries.
// The broker runs in the test process here, so the test sets the flag back.
func TestVaultServeMakesTheProcessNotDumpable(t *testing.T) {
	setDumpable(t, true)
	t.Cleanup(func() { setDumpable(t, true) })
	cfg, dir, _ := brokerTestConfig(t)
	s, _ := startKeyed(t, cfg, testVaultPass)
	if got := dumpable(t); got != 0 {
		t.Fatalf("serve --stdio: dumpable = %d, want 0", got)
	}
	s.stop()

	setDumpable(t, true)
	stubVaultTerminal(t, true, testVaultPass)
	got := -1
	old := vaultWaitForStop
	vaultWaitForStop = func(<-chan error) error {
		got = dumpable(t)
		if c, err := net.Dial("unix", broker.SocketPath(dir)); err == nil {
			_ = c.Close()
		}
		return nil
	}
	t.Cleanup(func() { vaultWaitForStop = old })
	if _, stderr, code := runVaultCmd(t, cfg, "serve"); code != 0 || got != 0 {
		t.Fatalf("serve: exit=%d dumpable=%d stderr=%q", code, got, stderr)
	}
}
