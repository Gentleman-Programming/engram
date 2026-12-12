package broker

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// The broker keeps only the SHA-256 of each session token, whether it made
// the token (socket API) or the harness did (stdio).
func TestBrokerKeepsOnlyTokenHashes(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "http")
	harness := strings.Repeat("7c", 32)
	if err := e.broker.CreateSessionWithTokenHash("harness", sha256.Sum256([]byte(harness))); err != nil {
		t.Fatalf("CreateSessionWithTokenHash: %v", err)
	}

	e.broker.mu.Lock()
	held := fmt.Sprint(e.broker.sessions)
	e.broker.mu.Unlock()
	if strings.Contains(held, token) || strings.Contains(held, harness) {
		t.Fatalf("the broker holds a session token in memory")
	}

	e.grant(t, "http", "vps")
	e.grant(t, "harness", "vps")
	fakeSSH(t, 0)
	for _, tok := range []string{token, harness} {
		if r := e.ssh(t, tok, "vps", "id"); r.status != http.StatusOK {
			t.Fatalf("ssh with a valid token: %d %s", r.status, r.body)
		}
	}
	if r := e.ssh(t, strings.Repeat("7d", 32), "vps", "id"); r.status != http.StatusUnauthorized {
		t.Fatalf("ssh with an unknown token: %d", r.status)
	}

	err := e.broker.CreateSessionWithTokenHash("again", sha256.Sum256([]byte(harness)))
	var ae *AdminError
	if !errors.As(err, &ae) || ae.Message != "another session already uses this token" {
		t.Fatalf("duplicate token hash: %v", err)
	}
	if err := e.broker.CreateSessionWithTokenHash("bad name!", sha256.Sum256([]byte("x"))); err == nil {
		t.Fatalf("invalid session name accepted")
	}
}

func TestRefusedStdioRequestIsAudited(t *testing.T) {
	e := newEnv(t)
	e.broker.RecordRefusedStdioRequest()
	_, lines := readAudit(t, e.dir)
	last := lines[len(lines)-1]
	if last.Operation != "stdio-request" || last.Outcome != "denied" || last.Session != "" {
		t.Fatalf("audit line = %+v", last)
	}
}
