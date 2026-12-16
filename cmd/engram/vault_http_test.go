package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/Gentleman-Programming/engram/v3/internal/vault"
	"github.com/Gentleman-Programming/engram/v3/internal/vault/broker"
)

// cliUpstream is a TLS server for api.example.test that records what it
// receives. The broker reaches it through broker.HTTPDialAddress and trusts
// its certificate through broker.HTTPRootCAs; nothing uses the network.
type cliUpstream struct {
	mu     sync.Mutex
	method string
	uri    string
	header http.Header
	body   []byte
	count  int
}

func startCLIUpstream(t *testing.T, handler http.HandlerFunc) *cliUpstream {
	t.Helper()
	// Keep the machine's proxy settings out of the test.
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "api.example.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true, DNSNames: []string{"api.example.test"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("certificate: %v", err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	u := &cliUpstream{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.method, u.uri, u.header, u.body = r.Method, r.RequestURI, r.Header.Clone(), body
		u.count++
		u.mu.Unlock()
		handler(w, r)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	oldCAs, oldDial := broker.HTTPRootCAs, broker.HTTPDialAddress
	broker.HTTPRootCAs = pool
	broker.HTTPDialAddress = func(addr string) string {
		if addr == "api.example.test:443" {
			return srv.Listener.Addr().String()
		}
		return "127.0.0.1:1"
	}
	t.Cleanup(func() { broker.HTTPRootCAs, broker.HTTPDialAddress = oldCAs, oldDial })
	return u
}

func (u *cliUpstream) requests() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.count
}

// httpCLIEnv is a running broker with the entry "test-api" for
// api.example.test, and the agent's session granted the given entries.
func httpCLIEnv(t *testing.T, entries ...string) store.Config {
	t.Helper()
	cfg, dir, v := brokerTestConfig(t)
	if err := v.Put(vault.Entry{Name: "test-api", Kind: vault.KindHTTPCredential, Metadata: vault.Metadata{
		AllowedHosts: []string{"api.example.test"}, HeaderTemplate: "Authorization: Bearer {secret}",
	}, Secret: vault.NewSecret([]byte(vaultAPISecret))}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	startTestBroker(t, dir, v)
	agentSession(t, cfg, entries...)
	stubVaultTerminal(t, false)
	return cfg
}

// withStdin makes the command read content from its standard input.
func withStdin(t *testing.T, content []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("stdin file: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open stdin: %v", err)
	}
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = old; _ = f.Close() })
}

func TestVaultHTTPWritesBodyToStdoutAndStatusToStderr(t *testing.T) {
	cfg := httpCLIEnv(t, "test-api")
	up := startCLIUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Seen", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("no such item; you sent " + r.Header.Get("Authorization")))
	})
	withStdin(t, []byte(`{"name":"x"}`))

	stdout, stderr, code := runVaultCmd(t, cfg, "http", "test-api", "--method", "post", "--header", "X-Trace: 7", "--header", "Content-Type: application/json", "--data-stdin", "https://api.example.test/v1/items?q=1")

	if code != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if stdout != "no such item; you sent Bearer [redacted]" {
		t.Fatalf("stdout = %q", stdout)
	}
	if !strings.HasPrefix(stderr, "HTTP 404\n") || !strings.Contains(stderr, "X-Seen: Bearer [redacted]\n") || !strings.Contains(stderr, "Content-Length: ") {
		t.Fatalf("stderr = %q", stderr)
	}
	if strings.Contains(stdout+stderr, vaultAPISecret) {
		t.Fatalf("the secret reached the agent's output")
	}
	if up.method != "POST" || up.uri != "/v1/items?q=1" || string(up.body) != `{"name":"x"}` ||
		up.header.Get("Authorization") != "Bearer "+vaultAPISecret || up.header.Get("X-Trace") != "7" || up.header.Get("Content-Type") != "application/json" {
		t.Fatalf("upstream got %s %s %q %v", up.method, up.uri, up.body, up.header)
	}

	// GET is the default method; no body is sent without --data-stdin.
	stdout, _, code = runVaultCmd(t, cfg, "http", "test-api", "https://api.example.test/")
	if code != 0 || up.method != "GET" || len(up.body) != 0 || !strings.HasPrefix(stdout, "no such item") {
		t.Fatalf("default GET: exit=%d method=%s body=%q", code, up.method, up.body)
	}
}

func TestVaultHTTPRefusalsAndFailures(t *testing.T) {
	cfg := httpCLIEnv(t, "test-api", "vps")
	up := startCLIUpstream(t, func(w http.ResponseWriter, r *http.Request) {})

	cases := []struct {
		args   []string
		stderr string
	}{
		{[]string{"http", "api", "https://api.example.com/"}, "engram vault: entry is not available to this session\n"},
		{[]string{"http", "vps", "https://api.example.test/"}, "engram vault: entry is not available to this session\n"},
		{[]string{"http", "test-api", "http://api.example.test/"}, "engram vault: only https:// URLs are allowed\n"},
		{[]string{"http", "test-api", "https://evil.example.test/"}, "engram vault: the URL host and port are not in this entry's allowed hosts\n"},
		{[]string{"http", "test-api", "--header", "Authorization: Basic x", "https://api.example.test/"}, "engram vault: header \"Authorization\" is not allowed\n"},
		{[]string{"http", "test-api", "--method", "TRACE", "https://api.example.test/"}, "engram vault: method must be one of GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS\n"},
	}
	for _, tc := range cases {
		stdout, stderr, code := runVaultCmd(t, cfg, tc.args...)
		if code != 1 || stdout != "" || stderr != tc.stderr {
			t.Errorf("%v: exit=%d stdout=%q stderr=%q", tc.args, code, stdout, stderr)
		}
	}

	withStdin(t, make([]byte, 1<<20+1))
	stdout, stderr, code := runVaultCmd(t, cfg, "http", "test-api", "--data-stdin", "--method", "POST", "https://api.example.test/")
	if code != 1 || stdout != "" || stderr != "engram vault: the request body on standard input must be at most 1 MiB\n" {
		t.Fatalf("oversized stdin: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if n := up.requests(); n != 0 {
		t.Fatalf("a refused request reached the upstream %d times", n)
	}

	// A request that fails after the broker accepted it: the reason is on
	// stderr and the exit code is not zero.
	broker.HTTPRootCAs = nil
	stdout, stderr, code = runVaultCmd(t, cfg, "http", "test-api", "https://api.example.test/")
	if code != 1 || stdout != "" || !strings.HasPrefix(stderr, "engram vault: the request failed: ") || !strings.Contains(stderr, "certificate") {
		t.Fatalf("failed request: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestVaultHTTPUsageAndToken(t *testing.T) {
	cfg := httpCLIEnv(t, "test-api")
	for _, args := range [][]string{{"http", "test-api", "--method", "", "https://api.example.test/"}, {"http", "test-api", "--method=", "https://api.example.test/"}} {
		stdout, stderr, code := runVaultCmd(t, cfg, args...)
		if code != 2 || stdout != "" || stderr != "engram vault: --method needs a value\n" {
			t.Errorf("%q: exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
	const usage = "engram vault: usage: engram vault http <entry> [--method M] [--header \"Name: value\"]... [--data-stdin] <url>\n"
	for _, args := range [][]string{{"http"}, {"http", "test-api"}, {"http", "test-api", "https://a/", "extra"}, {"http", "--method"}} {
		stdout, stderr, code := runVaultCmd(t, cfg, args...)
		if code != 2 || stdout != "" || (stderr != usage && !strings.HasPrefix(stderr, "engram vault: --method needs a value")) {
			t.Errorf("%v: exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
	stdout, stderr, code := runVaultCmd(t, cfg, "http", "test-api", "--header", "no colon here", "https://api.example.test/")
	if code != 2 || stdout != "" || stderr != "engram vault: --header must be \"Name: value\"\n" {
		t.Fatalf("bad header: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	t.Setenv("ENGRAM_VAULT_SESSION", "")
	stdout, stderr, code = runVaultCmd(t, cfg, "http", "test-api", "https://api.example.test/")
	if code != 2 || stdout != "" || !strings.Contains(stderr, "ENGRAM_VAULT_SESSION is not set") {
		t.Fatalf("no token: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	usageText, _, _ := runVaultCmd(t, cfg, "--help")
	for _, want := range []string{"  http <entry> [--method M] [--header \"Name: value\"]... [--data-stdin] <url>", "engram vault http github-api https://api.github.com/user"} {
		if !strings.Contains(usageText, want) {
			t.Fatalf("vault usage lacks %q", want)
		}
	}
	main, _ := captureOutput(t, printUsage)
	if !strings.Contains(main, "entries, ssh <entry> -- <command...>, http <entry> <url>") {
		t.Fatalf("engram usage lacks the http command")
	}
}

func TestVaultHTTPCutResponseExitsNonZero(t *testing.T) {
	cfg := httpCLIEnv(t, "test-api")
	startCLIUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", broker.MaxHTTPResponseBody+10)))
	})
	stdout, stderr, code := runVaultCmd(t, cfg, "http", "test-api", "https://api.example.test/")
	if code != 1 || len(stdout) != broker.MaxHTTPResponseBody || !strings.HasPrefix(stderr, "HTTP 200\n") || !strings.HasSuffix(stderr, "engram vault: the response body was cut at 10 MiB\n") {
		t.Fatalf("exit=%d stdout=%d bytes stderr=%q", code, len(stdout), stderr)
	}
}

func TestVaultHTTPBrokerClosingEarlyFails(t *testing.T) {
	cfg, dir, _ := brokerTestConfig(t)
	// Something on the broker socket that sends a status frame and hangs up.
	l, err := net.Listen("unix", broker.SocketPath(dir))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		_ = http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte(`{"status":200}` + "\n" + `{"body":"YWJj"}` + "\n"))
		}))
	}()
	t.Setenv("ENGRAM_VAULT_SESSION", strings.Repeat("ab", 32))
	stubVaultTerminal(t, false)
	stdout, stderr, code := runVaultCmd(t, cfg, "http", "test-api", "https://api.example.test/")
	if code != 1 || stdout != "abc" || stderr != "HTTP 200\nengram vault: the broker closed the connection before the response ended\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}
