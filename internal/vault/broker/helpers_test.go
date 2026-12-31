package broker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

const (
	testPass      = "correct horse battery staple"
	apiSecret     = "api-secret-value-0123456789"
	keySecret     = "ssh-key-secret-value-987654"
	notAvailable  = `{"error":"entry is not available to this session"}` + "\n"
	storedKeyBody = `{"error":"ssh targets with a stored key are not supported yet"}` + "\n"
)

// shortTempDir returns a directory with a short path: Unix socket paths are
// limited to about 100 bytes, and t.TempDir() can be longer.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ev")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// testEnv is a vault with a few entries and a broker serving it.
type testEnv struct {
	dir    string
	vault  *vault.Vault
	broker *Broker
	client *http.Client
}

func newVault(t *testing.T) (string, *vault.Vault) {
	t.Helper()
	dir := filepath.Join(shortTempDir(t), "v")
	v, err := vault.Create(dir, testPass)
	if err != nil {
		t.Fatalf("create vault: %v", err)
	}
	for _, e := range []vault.Entry{
		{Name: "vps", Kind: vault.KindSSHTarget, Metadata: vault.Metadata{Host: "100.64.0.1", User: "deploy"}},
		{Name: "vps-port", Kind: vault.KindSSHTarget, Metadata: vault.Metadata{Host: "db.example.com", Port: 2222, User: "admin"}},
		{Name: "keyed", Kind: vault.KindSSHTarget, Metadata: vault.Metadata{Host: "k.example.com", User: "root"}, Secret: vault.NewSecret([]byte(keySecret))},
		{Name: "api", Kind: vault.KindHTTPCredential, Metadata: vault.Metadata{AllowedHosts: []string{"api.example.com"}, HeaderTemplate: "Authorization: Bearer {secret}"}, Secret: vault.NewSecret([]byte(apiSecret))},
	} {
		if err := v.Put(e); err != nil {
			t.Fatalf("seed %s: %v", e.Name, err)
		}
	}
	return dir, v
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	dir, v := newVault(t)
	b, err := Start(dir, v)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return &testEnv{dir: dir, vault: v, broker: b, client: socketClient(SocketPath(dir))}
}

func socketClient(path string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}
}

type response struct {
	status int
	body   string
	header http.Header
}

func (e *testEnv) do(t *testing.T, method, path string, body []byte, header map[string]string) response {
	t.Helper()
	req, err := http.NewRequest(method, "http://vault"+path, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return response{status: resp.StatusCode, body: string(raw), header: resp.Header}
}

func newNonce(t *testing.T) []byte {
	t.Helper()
	n := make([]byte, NonceSize)
	if _, err := rand.Read(n); err != nil {
		t.Fatalf("nonce: %v", err)
	}
	return n
}

func proofHeader(nonce []byte, ts int64, proof []byte) map[string]string {
	return map[string]string{ProofHeader: ProofHeaderValue(nonce, ts, proof)}
}

// signed returns the header of a valid administrative request from v.
func signed(v *vault.Vault, nonce []byte, ts int64, method, path string, body []byte) map[string]string {
	return proofHeader(nonce, ts, v.RequestProof(nonce, ts, method, path, body))
}

func encode(t *testing.T, body any) []byte {
	t.Helper()
	if body == nil {
		return nil
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encode body: %v", err)
	}
	return raw
}

// admin sends an administrative request with a valid proof from v, and
// checks that the response carries a valid response proof.
func (e *testEnv) admin(t *testing.T, v *vault.Vault, method, path string, body any) response {
	t.Helper()
	raw := encode(t, body)
	n := newNonce(t)
	r := e.do(t, method, path, raw, signed(v, n, now().UnixNano(), method, path, raw))
	assertResponseProof(t, v, n, r)
	return r
}

func assertResponseProof(t *testing.T, v *vault.Vault, nonce []byte, r response) {
	t.Helper()
	proof, err := hex.DecodeString(r.header.Get(ResponseProofHeader))
	if err != nil || !v.VerifyResponseProof(nonce, r.status, []byte(r.body), proof) {
		t.Fatalf("response %d %q has no valid response proof (%q)", r.status, r.body, r.header.Get(ResponseProofHeader))
	}
}

func assertNoResponseProof(t *testing.T, name string, r response) {
	t.Helper()
	if _, ok := r.header[http.CanonicalHeaderKey(ResponseProofHeader)]; ok {
		t.Errorf("%s: unauthenticated request got a response proof", name)
	}
}

// setClock makes the broker see the given time until the test ends.
func setClock(t *testing.T, at time.Time) {
	t.Helper()
	old := now
	now = func() time.Time { return at }
	t.Cleanup(func() { now = old })
}

func (e *testEnv) session(t *testing.T, name string) string {
	t.Helper()
	r := e.admin(t, e.vault, "POST", "/v1/admin/sessions", SessionRequest{Name: name})
	if r.status != http.StatusCreated {
		t.Fatalf("create session %s: %d %s", name, r.status, r.body)
	}
	var s SessionResponse
	if err := json.Unmarshal([]byte(r.body), &s); err != nil {
		t.Fatalf("parse session: %v", err)
	}
	if s.Name != name || len(s.Token) != 64 {
		t.Fatalf("session response = %+v", s)
	}
	return s.Token
}

func (e *testEnv) grant(t *testing.T, session, entry string) {
	t.Helper()
	r := e.admin(t, e.vault, "POST", "/v1/admin/grants", GrantRequest{Session: session, Entry: entry})
	if r.status != http.StatusOK {
		t.Fatalf("grant %s to %s: %d %s", entry, session, r.status, r.body)
	}
}

func (e *testEnv) grants(t *testing.T) GrantsResponse {
	t.Helper()
	r := e.admin(t, e.vault, "GET", "/v1/admin/grants", nil)
	if r.status != http.StatusOK {
		t.Fatalf("list grants: %d %s", r.status, r.body)
	}
	var g GrantsResponse
	if err := json.Unmarshal([]byte(r.body), &g); err != nil {
		t.Fatalf("parse grants: %v", err)
	}
	return g
}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

func (e *testEnv) ssh(t *testing.T, token, entry, command string) response {
	t.Helper()
	raw, _ := json.Marshal(SSHRequest{Entry: entry, Command: command})
	return e.do(t, "POST", "/v1/ssh", raw, bearer(token))
}

// streamResult is the decoded body of a successful /v1/ssh response.
type streamResult struct {
	stdout, stderr string
	exit           *int
	err            string
	frames         int
}

func decodeStream(t *testing.T, body string) streamResult {
	t.Helper()
	var out streamResult
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		var f Frame
		if err := json.Unmarshal(sc.Bytes(), &f); err != nil {
			t.Fatalf("frame %q is not JSON: %v", sc.Text(), err)
		}
		if out.exit != nil || out.err != "" {
			t.Fatalf("frame after the final frame: %q", sc.Text())
		}
		out.frames++
		out.stdout += string(f.Stdout)
		out.stderr += string(f.Stderr)
		out.exit = f.Exit
		out.err = f.Error
	}
	return out
}

type auditLine struct {
	Time        string `json:"time"`
	Session     string `json:"session"`
	Entry       string `json:"entry"`
	Operation   string `json:"operation"`
	Destination string `json:"destination"`
	Command     string `json:"command"`
	Truncated   bool   `json:"command_truncated"`
	BadEntry    bool   `json:"entry_invalid"`
	Outcome     string `json:"outcome"`
}

func readAudit(t *testing.T, dir string) (string, []auditLine) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, AuditLogName))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	var lines []auditLine
	for _, l := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		if l == "" {
			continue
		}
		var a auditLine
		dec := json.NewDecoder(strings.NewReader(l))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&a); err != nil {
			t.Fatalf("audit line %q: %v", l, err)
		}
		lines = append(lines, a)
	}
	return string(raw), lines
}

// usedNonces reports how many nonces the broker remembers.
func (b *Broker) usedNonces() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.used)
}
