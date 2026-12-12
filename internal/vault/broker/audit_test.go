package broker

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestAuditRecordsRunsRefusalsAndAdminChanges(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps-port")
	e.grant(t, "agent", "keyed")
	fakeSSH(t, 3)

	e.ssh(t, token, "vps-port", "systemctl status app")      // runs, exit 3
	e.ssh(t, token, "api", "cat /etc/passwd")                // denied: not granted
	e.ssh(t, token, "keyed", "uptime")                       // denied: stored key
	e.ssh(t, strings.Repeat("cd", 32), "vps-port", "whoami") // denied: unknown token
	e.admin(t, e.vault, "DELETE", "/v1/admin/grants", GrantRequest{Session: "agent", Entry: "keyed"})

	raw, lines := readAudit(t, e.dir)
	want := []auditLine{
		{Session: "agent", Operation: "session-create", Outcome: "ok"},
		{Session: "agent", Entry: "vps-port", Operation: "grant-add", Outcome: "ok"},
		{Session: "agent", Entry: "keyed", Operation: "grant-add", Outcome: "ok"},
		{Session: "agent", Entry: "vps-port", Operation: "ssh", Destination: "admin@db.example.com:2222", Command: "systemctl status app", Outcome: "started"},
		{Session: "agent", Entry: "vps-port", Operation: "ssh", Destination: "admin@db.example.com:2222", Command: "systemctl status app", Outcome: "exit:3"},
		{Session: "agent", Entry: "api", Operation: "ssh", Command: "cat /etc/passwd", Outcome: "denied"},
		{Session: "agent", Entry: "keyed", Operation: "ssh", Destination: "root@k.example.com", Command: "uptime", Outcome: "denied"},
		{Session: "", Entry: "vps-port", Operation: "ssh", Command: "whoami", Outcome: "denied"},
		{Session: "agent", Entry: "keyed", Operation: "grant-remove", Outcome: "ok"},
	}
	if len(lines) != len(want) {
		t.Fatalf("audit has %d lines, want %d:\n%s", len(lines), len(want), raw)
	}
	for i, got := range lines {
		ts, err := time.Parse(time.RFC3339, got.Time)
		if err != nil || ts.Location() != time.UTC || !strings.HasSuffix(got.Time, "Z") {
			t.Errorf("line %d time %q is not RFC 3339 UTC", i, got.Time)
		}
		got.Time = ""
		if got != want[i] {
			t.Errorf("line %d = %+v\nwant     %+v", i, got, want[i])
		}
	}
	for _, s := range []string{token, apiSecret, keySecret, testPass, strings.Repeat("cd", 32)} {
		if strings.Contains(raw, s) {
			t.Fatalf("audit log contains a token, passphrase or secret value")
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(e.dir, AuditLogName))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("audit log mode = %v (%v), want 600", info.Mode().Perm(), err)
		}
	}
}

func TestUnwritableAuditLogRefusesSSHBeforeItRuns(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	record := fakeSSH(t, 0)
	path := filepath.Join(e.dir, AuditLogName)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove audit log: %v", err)
	}
	if err := os.Mkdir(path, 0o700); err != nil { // a directory cannot be appended to
		t.Fatalf("block audit log: %v", err)
	}

	r := e.ssh(t, token, "vps", "uptime")

	if r.status != http.StatusInternalServerError || r.body != `{"error":"the audit log cannot be written; the command was not run"}`+"\n" {
		t.Fatalf("ssh with unwritable audit log: %d %q", r.status, r.body)
	}
	assertNotStarted(t, record)

	// Admin changes are refused too, and change nothing.
	if r := e.admin(t, e.vault, "POST", "/v1/admin/sessions", SessionRequest{Name: "other"}); r.status != http.StatusInternalServerError {
		t.Fatalf("session with unwritable audit log: %d %s", r.status, r.body)
	}
	if got := e.grants(t); len(got.Sessions) != 1 {
		t.Fatalf("sessions = %+v, want only the first", got.Sessions)
	}
}

func TestAuditRecordsRefusedAdminRequests(t *testing.T) {
	e := newEnv(t)
	at := time.Now().Add(2 * time.Minute)
	setClock(t, at)
	body := []byte(`{"session":"agent","entry":"vps"}`)
	e.do(t, "POST", "/v1/admin/sessions", []byte(`{"name":"x"}`), nil)
	e.do(t, "POST", "/v1/admin/grants", body, proofHeader(newNonce(t), at.UnixNano(), make([]byte, 32)))
	e.do(t, "DELETE", "/v1/admin/grants", body, signed(e.vault, newNonce(t), at.Add(-2*time.Minute).UnixNano(), "DELETE", "/v1/admin/grants", body))
	e.do(t, "GET", "/v1/admin/grants", nil, map[string]string{ProofHeader: "garbage"})

	_, lines := readAudit(t, e.dir)
	want := []auditLine{
		{Operation: "session-create", Outcome: "denied"},
		{Operation: "grant-add", Outcome: "denied"},
		{Operation: "grant-remove", Outcome: "denied"},
		{Operation: "grants-list", Outcome: "denied"},
	}
	if len(lines) != len(want) {
		t.Fatalf("audit has %d lines, want %d: %+v", len(lines), len(want), lines)
	}
	for i, got := range lines {
		got.Time = ""
		if got != want[i] {
			t.Errorf("line %d = %+v, want %+v", i, got, want[i])
		}
	}
}

// A refused request's command is cut to 256 bytes on a UTF-8 boundary and
// marked; a granted run keeps the whole command.
func TestAuditTruncatesDeniedCommands(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	fakeSSH(t, 0)
	long := strings.Repeat("a", 255) + "é" + strings.Repeat("b", 100) // "é" spans bytes 256-257

	e.ssh(t, token, "api", long) // denied
	e.ssh(t, token, "vps", long) // runs
	e.ssh(t, token, "api", "short")

	_, lines := readAudit(t, e.dir)
	n := len(lines)
	ssh := []auditLine{lines[n-4], lines[n-2], lines[n-1]} // the started line is checked apart
	if started := lines[n-3]; started.Outcome != "started" || started.Command != long || started.Truncated {
		t.Errorf("started line recorded %d bytes, outcome %q (truncated=%v)", len(started.Command), started.Outcome, started.Truncated)
	}
	if got := ssh[0]; got.Outcome != "denied" || got.Command != strings.Repeat("a", 255) || !got.Truncated {
		t.Errorf("denied long command recorded as %q (%d bytes, truncated=%v)", got.Command, len(got.Command), got.Truncated)
	}
	if got := ssh[1]; got.Outcome != "exit:0" || got.Command != long || got.Truncated {
		t.Errorf("granted run recorded %d bytes (truncated=%v), want the whole command", len(got.Command), got.Truncated)
	}
	if got := ssh[2]; got.Command != "short" || got.Truncated {
		t.Errorf("short denied command recorded as %q truncated=%v", got.Command, got.Truncated)
	}
}
