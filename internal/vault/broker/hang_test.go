package broker

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// If ssh leaves a child holding its output pipes and ssh is then killed, the
// request must still end and Close must return.
func TestKilledSSHWithChildHoldingPipesDoesNotHang(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	// Only hang mode is set: the plain fake mode would answer first.
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("test binary: %v", err)
	}
	oldProgram := SSHProgram
	SSHProgram = self
	t.Cleanup(func() { SSHProgram = oldProgram })
	pidFile := filepath.Join(shortTempDir(t), "grandchild.pid")
	t.Setenv(fakeSSHHangEnv, pidFile)
	oldDelay := waitDelay
	waitDelay = 500 * time.Millisecond
	t.Cleanup(func() { waitDelay = oldDelay })
	t.Cleanup(func() {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(string(raw)); err == nil {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
				_, _ = p.Wait()
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	raw, _ := json.Marshal(SSHRequest{Entry: "vps", Command: "tail -f log"})
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://vault/v1/ssh", strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("ssh: %v", err)
	}
	var first Frame
	if err := json.NewDecoder(resp.Body).Decode(&first); err != nil || string(first.Stdout) != "started\n" {
		t.Fatalf("first frame = %+v, %v", first, err)
	}
	for i := 0; i < 100; i++ { // the grandchild is running once its pid is written
		if _, err := os.Stat(pidFile); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel() // the agent goes away: the broker kills ssh
	_ = resp.Body.Close()

	closed := make(chan error, 1)
	go func() { closed <- e.broker.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("Close did not return: the request is stuck on pipes a child holds open")
	}
	_, lines := readAudit(t, e.dir)
	if last := lines[len(lines)-1]; last.Operation != "ssh" || last.Outcome != "error" {
		t.Fatalf("last audit line = %+v, want an ssh error", last)
	}
}
