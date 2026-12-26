package broker

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

// An entry name that is not a valid name is refused like any other entry and
// never written to the audit log, so a caller cannot fill it with large lines.
func TestInvalidEntryNameIsRefusedAndNotRecorded(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	record := fakeSSH(t, 0)
	huge := strings.Repeat("x", 60<<10)

	if r := e.ssh(t, strings.Repeat("cd", 32), huge, "id"); r.status != http.StatusUnauthorized {
		t.Fatalf("no token: %d", r.status)
	}
	if r := e.ssh(t, token, huge, "id"); r.status != http.StatusForbidden || r.body != notAvailable {
		t.Fatalf("valid token: %d %q", r.status, r.body)
	}
	assertNotStarted(t, record)
	raw, lines := readAudit(t, e.dir)
	if strings.Contains(raw, "xxxxxxxx") || len(raw) > 4096 {
		t.Fatalf("audit log holds the invalid entry text (%d bytes)", len(raw))
	}
	for _, l := range lines[len(lines)-2:] {
		if l.Entry != "" || !l.BadEntry || l.Outcome != "denied" {
			t.Errorf("audit line = %+v, want empty entry, entry_invalid and denied", l)
		}
	}
}

// Revoking must always take access away: an audit failure is logged, not a
// reason to keep the grant.
func TestRevokeRemovesGrantEvenWhenAuditFails(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	record := fakeSSH(t, 0)
	blockAudit(t, e.dir)

	r := e.admin(t, e.vault, "DELETE", "/v1/admin/grants", GrantRequest{Session: "agent", Entry: "vps"})
	if r.status != http.StatusOK {
		t.Fatalf("revoke with unwritable audit log: %d %s", r.status, r.body)
	}
	if r := e.ssh(t, token, "vps", "id"); r.status != http.StatusForbidden || r.body != notAvailable {
		t.Fatalf("ssh after revoke: %d %s", r.status, r.body)
	}
	assertNotStarted(t, record)
	// Grants are still refused while the audit log cannot be written.
	if r := e.admin(t, e.vault, "POST", "/v1/admin/grants", GrantRequest{Session: "agent", Entry: "vps"}); r.status != http.StatusInternalServerError {
		t.Fatalf("grant with unwritable audit log: %d %s", r.status, r.body)
	}
}

func blockAudit(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, AuditLogName)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove audit log: %v", err)
	}
	if err := os.Mkdir(path, 0o700); err != nil { // a directory cannot be appended to
		t.Fatalf("block audit log: %v", err)
	}
}

// A grant is bound to the entry as it was when granted: replacing the entry
// with another destination under the same name ends the grant.
func TestGrantFollowsTheDestinationNotTheName(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	record := fakeSSH(t, 0)

	same := vault.Entry{Name: "vps", Kind: vault.KindSSHTarget, Metadata: vault.Metadata{Host: "100.64.0.1", User: "deploy"}}
	if err := e.vault.Put(same); err != nil {
		t.Fatalf("put identical: %v", err)
	}
	if r := e.ssh(t, token, "vps", "id"); r.status != http.StatusOK {
		t.Fatalf("identical replacement ended the grant: %d %s", r.status, r.body)
	}
	if err := os.Remove(record); err != nil {
		t.Fatalf("reset record: %v", err)
	}

	moved := vault.Entry{Name: "vps", Kind: vault.KindSSHTarget, Metadata: vault.Metadata{Host: "evil.example.com", User: "deploy"}}
	if err := e.vault.Put(moved); err != nil {
		t.Fatalf("put moved: %v", err)
	}
	if r := e.ssh(t, token, "vps", "id"); r.status != http.StatusForbidden || r.body != notAvailable {
		t.Fatalf("ssh to a replaced destination: %d %s", r.status, r.body)
	}
	assertNotStarted(t, record)
	if r := e.do(t, "GET", "/v1/entries", nil, bearer(token)); r.body != `{"entries":[]}`+"\n" {
		t.Fatalf("replaced entry still listed: %s", r.body)
	}
	want := `{"sessions":[{"name":"agent","entries":["vps"],"changed":["vps"]}]}` + "\n"
	if r := e.admin(t, e.vault, "GET", "/v1/admin/grants", nil); r.body != want {
		t.Fatalf("grants = %q, want %q", r.body, want)
	}

	// Granting again binds the grant to the new destination.
	e.grant(t, "agent", "vps")
	if r := e.ssh(t, token, "vps", "id"); r.status != http.StatusOK {
		t.Fatalf("ssh after granting again: %d %s", r.status, r.body)
	}
}

// The started line is written before ssh runs; if it cannot be, ssh does
// not run.
func TestStartedLineIsWrittenBeforeSSHRuns(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	fakeSSH(t, 0)

	e.ssh(t, token, "vps", "uptime")

	_, lines := readAudit(t, e.dir)
	n := len(lines)
	if lines[n-2].Outcome != "started" || lines[n-1].Outcome != "exit:0" || lines[n-2].Destination != "deploy@100.64.0.1" {
		t.Fatalf("last two audit lines = %+v, %+v; want started then exit:0", lines[n-2], lines[n-1])
	}
}

func TestTooLongSocketPathIsExplained(t *testing.T) {
	deep := t.TempDir()
	for len(filepath.Join(deep, "v", SocketName)) <= 150 {
		deep = filepath.Join(deep, "a-rather-long-directory-name")
	}
	dir := filepath.Join(deep, "v")
	v, err := vault.Create(dir, testPass)
	if err != nil {
		t.Fatalf("create vault: %v", err)
	}
	b, err := Start(dir, v)
	if err == nil {
		_ = b.Close()
		t.Skip("this system accepted a socket path over 150 bytes")
	}
	if !strings.Contains(err.Error(), "the vault directory path is too long for a Unix socket") || !strings.Contains(err.Error(), "100 bytes") {
		t.Fatalf("error = %v", err)
	}
}
