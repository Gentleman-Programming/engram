package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
	"github.com/Gentleman-Programming/engram/v3/internal/vault/broker"
)

const vaultImpostorStderr = "engram vault: the reply did not come from the broker that holds this vault; stop the broker, check the vault directory, and start it again\n"

// swapSocket moves the real broker's socket aside, as a process running as
// the same user can (a Unix socket stays connectable after a rename), and
// binds a relay in its place. handle sees every request and the client of the
// real broker. It returns that client for checks against the real broker.
func swapSocket(t *testing.T, dir string, handle func(w http.ResponseWriter, r *http.Request, body []byte, real *http.Client)) *http.Client {
	t.Helper()
	realPath := filepath.Join(dir, "real.sock")
	if err := os.Rename(broker.SocketPath(dir), realPath); err != nil {
		t.Skipf("rename socket: %v", err)
	}
	real := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", realPath)
	}}}
	l, err := net.Listen("unix", broker.SocketPath(dir))
	if err != nil {
		t.Fatalf("bind relay: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		handle(w, r, body, real)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return real
}

// forward sends the request to the real broker unchanged and returns its
// answer: status, headers and body.
func forward(t *testing.T, real *http.Client, r *http.Request, body []byte) (int, http.Header, []byte) {
	req, _ := http.NewRequest(r.Method, "http://x"+r.URL.Path, bytes.NewReader(body))
	req.Header = r.Header.Clone()
	resp, err := real.Do(req)
	if err != nil {
		return http.StatusBadGateway, http.Header{}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

func reply(w http.ResponseWriter, status int, header http.Header, body []byte) {
	for k, vs := range header {
		if k == "Content-Length" {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// realGrants asks the real broker, with a valid proof, what is granted.
func realGrants(t *testing.T, real *http.Client, v *vault.Vault) string {
	t.Helper()
	nonce := make([]byte, broker.NonceSize)
	_, _ = rand.Read(nonce)
	ts := time.Now().UnixNano()
	req, _ := http.NewRequest("GET", "http://x/v1/admin/grants", nil)
	req.Header.Set(broker.ProofHeader, broker.ProofHeaderValue(nonce, ts, v.RequestProof(nonce, ts, "GET", "/v1/admin/grants", nil)))
	resp, err := real.Do(req)
	if err != nil {
		t.Fatalf("ask the real broker: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return string(raw)
}

// Regression (verifier probe): a same-user process swaps the socket and
// answers the human's revoke with a forged success without forwarding it.
func TestVaultRevokeRefusesForgedReplyFromSwappedSocket(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)
	createSessionWithCLI(t, cfg, "agent")
	stubVaultTerminal(t, true, testVaultPass)
	if _, stderr, code := runVaultCmd(t, cfg, "grant", "agent", "vps"); code != 0 {
		t.Fatalf("grant: %s", stderr)
	}
	forwarded := false
	real := swapSocket(t, dir, func(w http.ResponseWriter, r *http.Request, body []byte, real *http.Client) {
		if r.Method == "DELETE" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body) // forged success, not forwarded
			return
		}
		forwarded = true
		status, header, raw := forward(t, real, r, body)
		reply(w, status, header, raw)
	})

	stubVaultTerminal(t, true, testVaultPass)
	stdout, stderr, code := runVaultCmd(t, cfg, "revoke", "agent", "vps")

	if code == 0 || stdout != "" || stderr != vaultImpostorStderr {
		t.Fatalf("forged revoke: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if forwarded {
		t.Fatalf("the relay forwarded a request it was meant to forge")
	}
	if grants := realGrants(t, real, v); !strings.Contains(grants, `"vps"`) {
		t.Fatalf("real broker grants = %s, want vps still granted", grants)
	}
}

func TestVaultAdminRefusesAlteredReplies(t *testing.T) {
	cases := map[string]func(status int, body []byte) (int, []byte){
		"altered body": func(status int, body []byte) (int, []byte) {
			return status, bytes.Replace(body, []byte("vps"), []byte("db"), 1)
		},
		"altered status": func(_ int, body []byte) (int, []byte) { return http.StatusCreated, body },
	}
	for name, alter := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, dir, v := brokerTestConfig(t)
			startTestBroker(t, dir, v)
			createSessionWithCLI(t, cfg, "agent")
			swapSocket(t, dir, func(w http.ResponseWriter, r *http.Request, body []byte, real *http.Client) {
				status, header, raw := forward(t, real, r, body)
				status, raw = alter(status, raw)
				reply(w, status, header, raw)
			})

			stubVaultTerminal(t, true, testVaultPass)
			stdout, stderr, code := runVaultCmd(t, cfg, "grant", "agent", "vps")

			if code != 1 || stdout != "" || stderr != vaultImpostorStderr {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
		})
	}
}

const vaultUnverified401 = "engram vault: a reply said the request was not authorized, but it could not be verified; the change may or may not have been applied. Check with \"engram vault grants\". A real refusal means the proof did not verify or the clocks of this command and the broker differ by more than a minute.\n"

// A refusal of an unauthenticated request carries no response proof, so an
// unsigned 401 cannot be trusted: for a change, something on the socket may
// have delivered the request and answered 401 itself.
func TestVaultAdminUnsigned401IsNotADefinitiveRefusal(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)
	createSessionWithCLI(t, cfg, "agent")
	real := swapSocket(t, dir, func(w http.ResponseWriter, r *http.Request, body []byte, real *http.Client) {
		forward(t, real, r, body) // applied on the real broker
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"administrative request not authorized"}` + "\n"))
	})

	stubVaultTerminal(t, true, testVaultPass)
	stdout, stderr, code := runVaultCmd(t, cfg, "grant", "agent", "vps")

	if code != 1 || stdout != "" || stderr != vaultUnverified401 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if grants := realGrants(t, real, v); !strings.Contains(grants, `"vps"`) {
		t.Fatalf("real broker grants = %s; the relay was meant to deliver the grant", grants)
	}
}

// For session, grant and revoke a real 401 (the relay changed the body) is
// reported the same way; for the read-only grants listing it stays a plain
// refusal with the clock hint. The unauthenticated body is never printed.
func TestVaultAdminReportsUnauthorizedWithClockHint(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)
	swapSocket(t, dir, func(w http.ResponseWriter, r *http.Request, body []byte, real *http.Client) {
		status, header, raw := forward(t, real, r, append(body, ' '))
		reply(w, status, header, raw)
	})

	stubVaultTerminal(t, true, testVaultPass)
	stdout, stderr, code := runVaultCmd(t, cfg, "session", "agent")
	if code != 1 || stdout != "" || stderr != vaultUnverified401 {
		t.Fatalf("session: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	stubVaultTerminal(t, true, testVaultPass)
	stdout, stderr, code = runVaultCmd(t, cfg, "grants")
	const want = "engram vault: the broker refused the request as not authorized: the proof did not verify, or the clocks of this command and the broker differ by more than a minute\n"
	if code != 1 || stdout != "" || stderr != want {
		t.Fatalf("grants: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

// A broker that accepts connections and never answers (suspended, or a
// process holding the socket) must not hang the admin commands or entries.
func TestVaultCommandsGiveUpOnSilentBroker(t *testing.T) {
	cfg, dir, _ := brokerTestConfig(t)
	l, err := net.Listen("unix", broker.SocketPath(dir))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var held []net.Conn
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			held = append(held, c) // never answered
		}
	}()
	old := vaultBrokerReplyTimeout
	vaultBrokerReplyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { vaultBrokerReplyTimeout = old })

	stubVaultTerminal(t, true, testVaultPass)
	stdout, stderr, code := runVaultCmd(t, cfg, "grant", "agent", "vps")
	const noReply = "engram vault: no reply from the broker; the change may or may not have been applied. Check with \"engram vault grants\".\n"
	if code != 1 || stdout != "" || stderr != noReply {
		t.Fatalf("grant: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	t.Setenv("ENGRAM_VAULT_SESSION", strings.Repeat("ab", 32))
	stdout, stderr, code = runVaultCmd(t, cfg, "entries")
	if code != 1 || stdout != "" || stderr != "engram vault: the broker did not answer\n" {
		t.Fatalf("entries: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

// Names are checked before anything is sent, and an invalid one is never
// repeated: it may be a secret pasted in the wrong place.
func TestVaultAdminRejectsInvalidNamesWithoutEchoing(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)
	const pasted = "pasted s3cret-value"
	const sessionRule = "engram vault: invalid session name (1-64 characters: letters, digits, '.', '_', '-'; must start with a letter or digit)\n"
	const entryRule = "engram vault: invalid entry name (1-64 characters: letters, digits, '.', '_', '-'; must start with a letter or digit)\n"
	cases := []struct {
		args   []string
		stderr string
	}{
		{[]string{"session", pasted}, sessionRule},
		{[]string{"grant", pasted, "vps"}, sessionRule},
		{[]string{"grant", "agent", pasted}, entryRule},
		{[]string{"revoke", "agent", pasted}, entryRule},
	}
	for _, tc := range cases {
		stub := stubVaultTerminal(t, true, testVaultPass)
		stdout, stderr, code := runVaultCmd(t, cfg, tc.args...)
		if code != 2 || stdout != "" || stderr != tc.stderr {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", tc.args, code, stdout, stderr)
		}
		if strings.Contains(stderr, "s3cret") || len(stub.prompts) != 0 {
			t.Fatalf("%v: echoed the argument or asked for the passphrase", tc.args)
		}
	}
	_, lines := readBrokerAudit(t, dir)
	if lines != 0 {
		t.Fatalf("invalid names reached the broker: %d audit lines", lines)
	}
}

func readBrokerAudit(t *testing.T, dir string) (string, int) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, broker.AuditLogName))
	if os.IsNotExist(err) {
		return "", 0
	}
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	return string(raw), strings.Count(string(raw), "\n")
}

// A relay that reads the request and drops the connection may have kept or
// delivered it, so the command must not report a plain failure.
func TestVaultAdminReportsNoReplyWhenConnectionDrops(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)
	createSessionWithCLI(t, cfg, "agent")
	swapSocket(t, dir, func(w http.ResponseWriter, r *http.Request, body []byte, real *http.Client) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	})

	stubVaultTerminal(t, true, testVaultPass)
	stdout, stderr, code := runVaultCmd(t, cfg, "grant", "agent", "vps")

	const want = "engram vault: no reply from the broker; the change may or may not have been applied. Check with \"engram vault grants\".\n"
	if code != 1 || stdout != "" || stderr != want {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}
