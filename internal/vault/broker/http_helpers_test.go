package broker

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

// testCert is a self-signed certificate for the host names the HTTP tests
// use. They are under .test, which never resolves on a real network; the
// broker reaches the test servers through HTTPDialAddress.
var testCert = sync.OnceValues(func() (tls.Certificate, *x509.CertPool) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "engram vault test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"api.example.test", "alt.example.test", "other.example.test"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}, pool
})

// upstream is a TLS test server that records every request it receives.
type upstream struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []recordedRequest
}

type recordedRequest struct {
	method, host, uri string
	header            http.Header
	body              []byte
}

func newUpstream(t *testing.T, handler http.HandlerFunc) *upstream {
	t.Helper()
	cert, _ := testCert()
	u := &upstream{}
	u.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.reqs = append(u.reqs, recordedRequest{method: r.Method, host: r.Host, uri: r.RequestURI, header: r.Header.Clone(), body: body})
		u.mu.Unlock()
		if handler != nil {
			handler(w, r)
		}
	}))
	u.srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	u.srv.StartTLS()
	t.Cleanup(u.srv.Close)
	return u
}

// httptestServer starts h over TLS with cert.
func httptestServer(h http.Handler, cert tls.Certificate) *httptest.Server {
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	return srv
}

func (u *upstream) requests() []recordedRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]recordedRequest(nil), u.reqs...)
}

func (u *upstream) addr() string { return u.srv.Listener.Addr().String() }

// routeHTTP makes the broker trust the test certificate and connect to the
// given servers for the given "host:port" addresses. Any other address goes
// to a port where nothing listens.
func routeHTTP(t *testing.T, routes map[string]*upstream) {
	t.Helper()
	clearProxyEnv(t)
	_, pool := testCert()
	oldCAs, oldDial := HTTPRootCAs, HTTPDialAddress
	HTTPRootCAs = pool
	HTTPDialAddress = func(addr string) string {
		if u, ok := routes[addr]; ok {
			return u.addr()
		}
		return "127.0.0.1:1"
	}
	t.Cleanup(func() { HTTPRootCAs, HTTPDialAddress = oldCAs, oldDial })
}

// clearProxyEnv keeps the machine's proxy settings out of the tests.
func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
}

// putHTTPEntries adds the http-credential entries the HTTP tests use.
func putHTTPEntries(t *testing.T, v *vault.Vault) {
	t.Helper()
	for _, e := range []vault.Entry{
		{Name: "web-api", Kind: vault.KindHTTPCredential, Metadata: vault.Metadata{
			AllowedHosts:   []string{"api.example.test", "alt.example.test:8443", "127.0.0.1"},
			HeaderTemplate: "X-Api-Key: {secret}",
		}, Secret: vault.NewSecret([]byte(apiSecret))},
		{Name: "auth-api", Kind: vault.KindHTTPCredential, Metadata: vault.Metadata{
			AllowedHosts:   []string{"api.example.test"},
			HeaderTemplate: "Authorization: Bearer {secret}",
		}, Secret: vault.NewSecret([]byte(apiSecret))},
	} {
		if err := v.Put(e); err != nil {
			t.Fatalf("seed %s: %v", e.Name, err)
		}
	}
}

// newHTTPEnv is a broker with the HTTP entries, a session "agent" granted
// the given entries, and its token.
func newHTTPEnv(t *testing.T, entries ...string) (*testEnv, string) {
	t.Helper()
	e := newEnv(t)
	putHTTPEntries(t, e.vault)
	token := e.session(t, "agent")
	for _, name := range entries {
		e.grant(t, "agent", name)
	}
	return e, token
}

func (e *testEnv) http(t *testing.T, token string, req HTTPRequest) response {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return e.do(t, "POST", "/v1/http", raw, bearer(token))
}

// httpResult is the decoded body of a successful /v1/http response.
type httpResult struct {
	status    int
	headers   []HTTPHeader
	body      string
	end       bool
	truncated bool
	err       string
	frames    int
}

func (h httpResult) header(name string) []string {
	var out []string
	for _, x := range h.headers {
		if strings.EqualFold(x.Name, name) {
			out = append(out, x.Value)
		}
	}
	return out
}

func decodeHTTPStream(t *testing.T, body string) httpResult {
	t.Helper()
	var out httpResult
	var b strings.Builder
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var f HTTPFrame
		dec := json.NewDecoder(strings.NewReader(sc.Text()))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&f); err != nil {
			t.Fatalf("frame %.200q is not an HTTP frame: %v", sc.Text(), err)
		}
		if out.end || out.err != "" {
			t.Fatalf("frame after the final frame: %.200q", sc.Text())
		}
		if out.frames == 0 && f.Status == 0 && f.Error == "" {
			t.Fatalf("first frame has no status: %.200q", sc.Text())
		}
		out.frames++
		if f.Status != 0 {
			out.status, out.headers = f.Status, f.Headers
		}
		b.Write(f.Body)
		out.end, out.truncated, out.err = f.End, f.Truncated, f.Error
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read frames: %v", err)
	}
	out.body = b.String()
	return out
}
