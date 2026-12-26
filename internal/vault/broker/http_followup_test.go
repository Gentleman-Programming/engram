package broker

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	_, _ = zw.Write([]byte(s))
	_ = zw.Close()
	return b.Bytes()
}

func TestHTTPContentEncodingIsCheckedOnEveryLine(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		body := []byte("plain " + r.Header.Get("X-Api-Key"))
		switch r.URL.Path {
		case "/gzip":
			w.Header().Set("Content-Encoding", "gzip")
			body = gzipped(t, string(body))
		case "/identity":
			w.Header().Set("Content-Encoding", "identity")
		case "/two-lines":
			w.Header()["Content-Encoding"] = []string{"identity", "br"}
		case "/list":
			w.Header().Set("Content-Encoding", "gzip, br")
			body = gzipped(t, string(body))
		case "/gzip-then-br":
			w.Header()["Content-Encoding"] = []string{"gzip", "br"}
			body = gzipped(t, string(body))
		case "/double-gzip":
			w.Header().Set("Content-Encoding", "gzip, gzip")
			body = gzipped(t, string(gzipped(t, string(body))))
		}
		_, _ = w.Write(body)
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	for _, path := range []string{"/gzip", "/identity", "/"} {
		r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test" + path})
		got := decodeHTTPStream(t, r.body)
		if got.status != 200 || !got.end || got.body != "plain [redacted]" || got.header("Content-Encoding") != nil {
			t.Fatalf("%s: %+v", path, got)
		}
		assertNoSecret(t, e, r)
	}
	if h := up.requests()[0].header.Get("Accept-Encoding"); h != "gzip" {
		t.Fatalf("Accept-Encoding sent = %q, want gzip", h)
	}
	for _, path := range []string{"/two-lines", "/list", "/gzip-then-br", "/double-gzip"} {
		r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test" + path})
		got := decodeHTTPStream(t, r.body)
		if got.err != "the response uses a content encoding the broker cannot inspect, so it is not passed on" || got.body != "" || got.status != 0 {
			t.Fatalf("%s: %+v", path, got)
		}
		assertNoSecret(t, e, r)
	}
	// A HEAD answer that declares gzip has no body to decode.
	r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "HEAD", URL: "https://api.example.test/gzip"})
	if got := decodeHTTPStream(t, r.body); got.status != 200 || !got.end || got.err != "" {
		t.Fatalf("HEAD gzip: %+v", got)
	}
}

// The idle limit measures the wait for upstream bytes, not a caller that
// reads slowly.
func TestHTTPSlowCallerIsNotAStalledUpstream(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	setDuration(t, &httpIdleTimeout, 300*time.Millisecond)
	const size = 8 << 20
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), size))
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	raw, _ := json.Marshal(HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/"})
	req, _ := http.NewRequest("POST", "http://vault/v1/http", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("http: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	br := bufio.NewReader(resp.Body)
	var body strings.Builder
	for i := 0; ; i++ {
		if i == 1 || i == 2 {
			time.Sleep(time.Second) // the broker blocks writing to this caller
		}
		line, err := br.ReadBytes('\n')
		if err != nil {
			t.Fatalf("frame %d: %v (body so far %d bytes)", i, err, body.Len())
		}
		var f HTTPFrame
		if err := json.Unmarshal(line, &f); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if f.Error != "" {
			t.Fatalf("error frame after %d bytes: %s", body.Len(), f.Error)
		}
		body.Write(f.Body)
		if f.End {
			break
		}
	}
	if body.Len() != size {
		t.Fatalf("body = %d bytes, want %d", body.Len(), size)
	}
}

// A long request does not hold the vault: Use releases its lock before the
// request runs.
func TestHTTPInFlightRequestDoesNotBlockTheVault(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	arrived, release := make(chan struct{}), make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-release
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	done := make(chan response, 1)
	go func() {
		done <- e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/"})
	}()
	<-arrived
	ok := make(chan struct{})
	go func() {
		if r := e.admin(t, e.vault, "POST", "/v1/admin/grants", GrantRequest{Session: "agent", Entry: "auth-api"}); r.status != http.StatusOK {
			t.Errorf("grant during a request: %d %s", r.status, r.body)
		}
		if r := e.do(t, "GET", "/v1/entries", nil, bearer(token)); r.status != http.StatusOK || !strings.Contains(r.body, `"auth-api"`) {
			t.Errorf("entries during a request: %d %s", r.status, r.body)
		}
		if _, err := e.vault.List(); err != nil {
			t.Errorf("list during a request: %v", err)
		}
		close(ok)
	}()
	select {
	case <-ok:
	case <-time.After(10 * time.Second):
		t.Fatalf("vault operations waited for the HTTP request")
	}
	close(release)
	if got := decodeHTTPStream(t, (<-done).body); got.status != 200 || !got.end {
		t.Fatalf("request = %+v", got)
	}
}

// connectProxy is a local HTTPS proxy: it answers CONNECT and tunnels to the
// upstream, recording every byte the broker sends through it.
type connectProxy struct {
	l    net.Listener
	mu   sync.Mutex
	seen bytes.Buffer
}

func startConnectProxy(t *testing.T, target string) *connectProxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	p := &connectProxy{l: l}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go p.serve(c, target)
		}
	}()
	return p
}

func (p *connectProxy) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen.Write(b)
}

func (p *connectProxy) String() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen.String()
}

func (p *connectProxy) serve(c net.Conn, target string) {
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(io.TeeReader(c, p))
	req, err := http.ReadRequest(br)
	if err != nil || req.Method != http.MethodConnect {
		return
	}
	up, err := net.Dial("tcp", target)
	if err != nil {
		return
	}
	defer func() { _ = up.Close() }()
	_, _ = c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
	go func() { _, _ = io.Copy(c, up) }()
	_, _ = io.Copy(up, br)
}

func TestHTTPGoesThroughTheProxyWithConnect(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	up := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})
	proxy := startConnectProxy(t, up.addr())
	proxyAddr := proxy.l.Addr().String()
	HTTPDialAddress = func(addr string) string {
		if addr == proxyAddr {
			return addr
		}
		return "127.0.0.1:1"
	}
	t.Setenv("HTTPS_PROXY", "http://"+proxyAddr)

	r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/through"})
	if got := decodeHTTPStream(t, r.body); got.status != 200 || !got.end {
		t.Fatalf("through the proxy: %d %+v", r.status, got)
	}
	if reqs := up.requests(); len(reqs) != 1 || reqs[0].header.Get("X-Api-Key") != apiSecret {
		t.Fatalf("upstream requests = %+v", reqs)
	}
	seen := proxy.String()
	if !strings.HasPrefix(seen, "CONNECT api.example.test:443 HTTP/1.1\r\n") {
		t.Fatalf("the proxy did not get a CONNECT: %.80q", seen)
	}
	if strings.Contains(seen, apiSecret) || strings.Contains(seen, "/through") {
		t.Fatalf("the proxy saw the request in clear")
	}
}

// frameWriter keeps both wire formats: checked through a recorder.
func TestFramesAreWrittenAsBefore(t *testing.T) {
	rec := &flushRecorder{}
	out := &frameWriter{w: rec, rc: http.NewResponseController(rec)}
	code := 3
	out.write(Frame{Stdout: []byte("a")})
	out.write(Frame{Exit: &code})
	out.write(HTTPFrame{Status: 200, Headers: []HTTPHeader{{Name: "A", Value: "b"}}})
	out.write(HTTPFrame{Body: []byte("c")})
	out.write(HTTPFrame{End: true, Truncated: true})
	want := `{"stdout":"YQ=="}` + "\n" + `{"exit":3}` + "\n" +
		`{"status":200,"headers":[{"name":"A","value":"b"}]}` + "\n" + `{"body":"Yw=="}` + "\n" + `{"end":true,"truncated":true}` + "\n"
	if rec.String() != want {
		t.Fatalf("frames = %q\nwant     %q", rec.String(), want)
	}
	if rec.flushes != 5 {
		t.Fatalf("flushes = %d, want one per frame", rec.flushes)
	}
}

type flushRecorder struct {
	bytes.Buffer
	flushes int
}

func (f *flushRecorder) Header() http.Header { return http.Header{} }
func (f *flushRecorder) WriteHeader(int)     {}
func (f *flushRecorder) Flush()              { f.flushes++ }

// A malformed proxy setting is named as such, without its value; the
// request never leaves.
func TestHTTPMalformedProxySettingIsNamed(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	up := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})
	t.Setenv("HTTPS_PROXY", "http://[proxy-bad-value")
	r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/"})
	got := decodeHTTPStream(t, r.body)
	if got.err != "the request failed: the proxy setting (HTTPS_PROXY, HTTP_PROXY or ALL_PROXY) is not valid; the request was not sent" {
		t.Fatalf("frame = %+v", got)
	}
	if strings.Contains(r.body, "proxy-bad-value") || len(up.requests()) != 0 {
		t.Fatalf("the value was echoed or the request was sent: %q", r.body)
	}
}

func TestHTTPUnknownTransportErrorIsNeutral(t *testing.T) {
	if got := failureClass(errors.New("something nobody classified")); got != "" {
		t.Fatalf("failureClass = %q, want none", got)
	}
	if got := failureClass(gzip.ErrChecksum); got != "the host sent a malformed response" {
		t.Fatalf("gzip: %q", got)
	}
}

// A proxy URL with a path or a query worked before the proxy check existed:
// net/http ignores both when it connects to a proxy.
func TestUsableProxyKeepsURLsTheTransportAccepts(t *testing.T) {
	for raw, want := range map[string]bool{
		"http://proxy.example.test:3128":         true,
		"http://proxy.example.test:3128/":        true,
		"http://proxy.example.test:3128/squid":   true,
		"http://proxy.example.test:3128/?zone=a": true,
		"http://user:pw@proxy.example.test:3128": true,
		"socks5://proxy.example.test:1080":       true,
		"ftp://proxy.example.test":               false,
		"http://:3128":                           false,
		"http://proxy.example.test:99999":        false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if got := usableProxy(u); got != want {
			t.Errorf("usableProxy(%q) = %v, want %v", raw, got, want)
		}
	}
}

// JavaScript's escape writes a character outside the BMP as two %u
// surrogate escapes; they decode to the one character.
func TestPercentDecodeJoinsSurrogatePairs(t *testing.T) {
	for in, want := range map[string]string{
		"pw%uD83D%uDE00x": "pw\U0001F600x",
		"%uD83Dx":         "\uFFFDx",
		"%u00E9":          "\u00e9",
	} {
		if got := percentDecode(in, false, true); got != want {
			t.Errorf("percentDecode(%q) = %q, want %q", in, got, want)
		}
	}
}
