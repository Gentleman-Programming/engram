package broker

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

// assertNoSecret fails if the secret appears anywhere the agent or the audit
// log could see it: the raw response, its decoded frames, or the audit log.
func assertNoSecret(t *testing.T, e *testEnv, r response) {
	t.Helper()
	if strings.Contains(r.body, apiSecret) {
		t.Fatalf("response body contains the secret")
	}
	for _, line := range strings.Split(r.body, "\n") {
		var f HTTPFrame
		if json.Unmarshal([]byte(line), &f) != nil {
			continue
		}
		raw := string(f.Body) + f.Error
		for _, h := range f.Headers {
			raw += h.Name + h.Value
		}
		if strings.Contains(raw, apiSecret) {
			t.Fatalf("a frame carries the secret: %q", line)
		}
	}
	for name, vals := range r.header {
		if strings.Contains(name+strings.Join(vals, ""), apiSecret) {
			t.Fatalf("a response header carries the secret")
		}
	}
	if raw, _ := readAudit(t, e.dir); strings.Contains(raw, apiSecret) {
		t.Fatalf("the audit log contains the secret")
	}
}

func TestHTTPSendsCredentialAndRedactsItFromTheResponse(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	half := len(apiSecret) / 2
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Echo", "key="+r.Header.Get("X-Api-Key"))
		w.Header().Set("Keep-Alive", "timeout=5")
		w.Header().Set("Proxy-Authenticate", "Basic")
		w.Header().Add("Set-Cookie", "a=1")
		w.WriteHeader(http.StatusCreated)
		// The secret split across writes, then once more at the very end.
		for _, part := range []string{"before " + apiSecret[:half], apiSecret[half:] + " middle ", apiSecret[:3], apiSecret[3:]} {
			_, _ = w.Write([]byte(part))
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	r := e.http(t, token, HTTPRequest{
		Entry: "web-api", Method: "POST", URL: "https://api.example.test/v1/items?q=secret-query#frag",
		Headers: []HTTPHeader{{Name: "X-Trace", Value: "7"}, {Name: "Authorization", Value: "Basic caller"}},
		Body:    []byte(`{"name":"x"}`),
	})

	if r.status != http.StatusOK || r.header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("status %d %q: %s", r.status, r.header.Get("Content-Type"), r.body)
	}
	got := decodeHTTPStream(t, r.body)
	if got.status != http.StatusCreated || !got.end || got.err != "" || got.truncated {
		t.Fatalf("result = %+v", got)
	}
	if want := "before [redacted] middle [redacted]"; got.body != want {
		t.Fatalf("body = %q, want %q", got.body, want)
	}
	if v := got.header("X-Echo"); len(v) != 1 || v[0] != "key=[redacted]" {
		t.Fatalf("X-Echo = %q", v)
	}
	if v := got.header("Set-Cookie"); len(v) != 1 || v[0] != "a=1" {
		t.Fatalf("Set-Cookie = %q, want it kept", v)
	}
	for _, hop := range []string{"Keep-Alive", "Proxy-Authenticate", "Connection", "Transfer-Encoding"} {
		if v := got.header(hop); v != nil {
			t.Fatalf("hop-by-hop header %s = %q was returned", hop, v)
		}
	}
	assertNoSecret(t, e, r)

	reqs := up.requests()
	if len(reqs) != 1 {
		t.Fatalf("upstream got %d requests", len(reqs))
	}
	u := reqs[0]
	if u.method != "POST" || u.host != "api.example.test" || u.uri != "/v1/items?q=secret-query" || string(u.body) != `{"name":"x"}` {
		t.Fatalf("upstream got %+v", u)
	}
	if u.header.Get("X-Api-Key") != apiSecret || u.header.Get("X-Trace") != "7" || u.header.Get("Authorization") != "Basic caller" {
		t.Fatalf("upstream headers = %v", u.header)
	}

	_, lines := readAudit(t, e.dir)
	n := len(lines)
	want := []auditLine{
		{Session: "agent", Entry: "web-api", Operation: "http", Destination: "POST api.example.test/v1/items", Outcome: "started"},
		{Session: "agent", Entry: "web-api", Operation: "http", Destination: "POST api.example.test/v1/items", Outcome: "status:201"},
	}
	for i, l := range lines[n-2:] {
		l.Time = ""
		if l != want[i] {
			t.Fatalf("audit line %d = %+v\nwant %+v", i, l, want[i])
		}
	}
}

func TestHTTPURLRules(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	up := newUpstream(t, nil)
	alt := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{
		"api.example.test:443":  up,
		"api.example.test:8443": up,
		"alt.example.test:8443": alt,
		"alt.example.test:443":  alt,
		"127.0.0.1:443":         up,
		"127.0.0.2:443":         up,
		"evil.example.test:443": up,
	})

	refused := []struct {
		url    string
		status int
	}{
		{"https://evil.example.test/", 403},
		{"https://api.example.test.evil.test/", 403},
		{"https://xapi.example.test/", 403},
		{"https://example.test/", 403},
		{"https://api.example.test:8443/", 403},
		{"https://alt.example.test/", 403},
		{"https://alt.example.test:443/", 403},
		{"https://127.0.0.2/", 403},
		{"https://[::1]/", 403},
		{"https://api.example.test../", 400},
		{"https://аpi.example.test/", 400},
		{"https://xn--pi-7ka.example.test/", 403},
		{"http://api.example.test/", 400},
		{"ftp://api.example.test/", 400},
		{"https://user:pw@api.example.test/", 400},
		{"https://user@api.example.test/", 400},
		{"https://api.example.test:0/", 400},
		{"https://api.example.test:99999/", 400},
		{"/relative", 400},
		{"", 400},
	}
	for _, tc := range refused {
		r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: tc.url})
		if r.status != tc.status {
			t.Errorf("%q: status %d, want %d (%s)", tc.url, r.status, tc.status, r.body)
		}
		assertNoSecret(t, e, r)
	}
	if n := len(up.requests()) + len(alt.requests()); n != 0 {
		t.Fatalf("refused URLs reached an upstream %d times", n)
	}
	_, lines := readAudit(t, e.dir)
	for _, l := range lines[len(lines)-len(refused):] {
		if l.Operation != "http" || l.Outcome != "denied" || l.Entry != "web-api" {
			t.Fatalf("refusal audit line = %+v", l)
		}
	}

	allowed := []struct {
		url  string
		to   *upstream
		host string
	}{
		{"https://api.example.test/a", up, "api.example.test"},
		{"https://API.Example.TEST/a", up, "api.example.test"},
		{"https://api.example.test./a", up, "api.example.test"},
		{"https://api.example.test:443/a", up, "api.example.test"},
		{"https://alt.example.test:8443/a", alt, "alt.example.test:8443"},
		{"https://127.0.0.1/a", up, "127.0.0.1"},
	}
	for _, tc := range allowed {
		before := len(tc.to.requests())
		r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: tc.url})
		got := decodeHTTPStream(t, r.body)
		if r.status != 200 || got.status != 200 || !got.end {
			t.Fatalf("%q: %d %+v", tc.url, r.status, got)
		}
		reqs := tc.to.requests()
		if len(reqs) != before+1 || reqs[len(reqs)-1].host != tc.host || reqs[len(reqs)-1].header.Get("X-Api-Key") != apiSecret {
			t.Fatalf("%q: upstream requests = %+v", tc.url, reqs)
		}
	}
}

func TestHTTPCallerHeadersAreChecked(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api", "auth-api")
	up := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	cases := []struct {
		entry string
		h     HTTPHeader
		want  string
	}{
		{"web-api", HTTPHeader{Name: "X-Api-Key", Value: "mine"}, `header "X-Api-Key" is not allowed`},
		{"web-api", HTTPHeader{Name: "x-api-key", Value: "mine"}, `header "x-api-key" is not allowed`},
		{"web-api", HTTPHeader{Name: "Host", Value: "evil.example.test"}, `header "Host" is not allowed`},
		{"web-api", HTTPHeader{Name: "Proxy-Authorization", Value: "x"}, `header "Proxy-Authorization" is not allowed`},
		{"web-api", HTTPHeader{Name: "Proxy-Anything", Value: "x"}, `header "Proxy-Anything" is not allowed`},
		{"web-api", HTTPHeader{Name: "Connection", Value: "close"}, `header "Connection" is not allowed`},
		{"web-api", HTTPHeader{Name: "Transfer-Encoding", Value: "chunked"}, `header "Transfer-Encoding" is not allowed`},
		{"web-api", HTTPHeader{Name: "Content-Length", Value: "1"}, `header "Content-Length" is not allowed`},
		{"web-api", HTTPHeader{Name: "Accept-Encoding", Value: "br"}, `header "Accept-Encoding" is not allowed`},
		{"web-api", HTTPHeader{Name: "Upgrade", Value: "websocket"}, `header "Upgrade" is not allowed`},
		{"web-api", HTTPHeader{Name: "TE", Value: "trailers"}, `header "TE" is not allowed`},
		{"web-api", HTTPHeader{Name: "Trailer", Value: "X"}, `header "Trailer" is not allowed`},
		{"auth-api", HTTPHeader{Name: "Authorization", Value: "Basic x"}, `header "Authorization" is not allowed`},
		{"auth-api", HTTPHeader{Name: "Cookie", Value: "s=1"}, `header "Cookie" is not allowed`},
		{"web-api", HTTPHeader{Name: "X-A", Value: "a\r\nX-Api-Key: b"}, "header names and values must not contain CR, LF or NUL"},
		{"web-api", HTTPHeader{Name: "X-A", Value: "a\nb"}, "header names and values must not contain CR, LF or NUL"},
		{"web-api", HTTPHeader{Name: "X-A", Value: "a\x00b"}, "header names and values must not contain CR, LF or NUL"},
		{"web-api", HTTPHeader{Name: "X-A\r\nX-B", Value: "a"}, "header names and values must not contain CR, LF or NUL"},
		{"web-api", HTTPHeader{Name: "Bad Name", Value: "a"}, "invalid header name"},
		{"web-api", HTTPHeader{Name: "", Value: "a"}, "invalid header name"},
	}
	for _, tc := range cases {
		r := e.http(t, token, HTTPRequest{Entry: tc.entry, Method: "GET", URL: "https://api.example.test/", Headers: []HTTPHeader{tc.h}})
		want, _ := json.Marshal(ErrorResponse{Error: tc.want})
		if r.status != http.StatusBadRequest || r.body != string(want)+"\n" {
			t.Errorf("%s %q: %d %q, want 400 %s", tc.entry, tc.h.Name, r.status, r.body, want)
		}
	}
	if n := len(up.requests()); n != 0 {
		t.Fatalf("refused headers reached the upstream %d times", n)
	}
	_, lines := readAudit(t, e.dir)
	for _, l := range lines[len(lines)-len(cases):] {
		if l.Operation != "http" || l.Outcome != "denied" {
			t.Fatalf("refusal audit line = %+v", l)
		}
	}

	// Cookie is the caller's to send when the template does not set
	// Authorization or Cookie.
	r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/", Headers: []HTTPHeader{{Name: "Cookie", Value: "s=1"}, {Name: "X-Multi", Value: "1"}, {Name: "X-Multi", Value: "2"}}})
	if got := decodeHTTPStream(t, r.body); got.status != 200 {
		t.Fatalf("allowed headers: %d %+v", r.status, got)
	}
	reqs := up.requests()
	if len(reqs) != 1 || reqs[0].header.Get("Cookie") != "s=1" || !slices.Equal(reqs[0].header.Values("X-Multi"), []string{"1", "2"}) {
		t.Fatalf("upstream requests = %+v", reqs)
	}
}

func TestHTTPMethodAllowlist(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	up := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	for _, m := range []string{"CONNECT", "TRACE", "get", "", "PROPFIND", "GET X"} {
		r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: m, URL: "https://api.example.test/"})
		if r.status != http.StatusBadRequest || !strings.Contains(r.body, "method must be one of GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS") {
			t.Errorf("method %q: %d %s", m, r.status, r.body)
		}
	}
	if n := len(up.requests()); n != 0 {
		t.Fatalf("refused methods reached the upstream %d times", n)
	}
	allowed := []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}
	for _, m := range allowed {
		r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: m, URL: "https://api.example.test/"})
		if got := decodeHTTPStream(t, r.body); got.status != 200 || !got.end {
			t.Errorf("method %s: %+v", m, got)
		}
	}
	var got []string
	for _, r := range up.requests() {
		got = append(got, r.method)
	}
	if !slices.Equal(got, allowed) {
		t.Fatalf("upstream methods = %q, want %q", got, allowed)
	}
}

func TestHTTPRedirectIsReturnedNotFollowed(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	other := newUpstream(t, nil)
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/away" {
			http.Redirect(w, r, "https://other.example.test/steal", http.StatusFound)
			return
		}
		http.Redirect(w, r, "/next", http.StatusTemporaryRedirect)
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up, "other.example.test:443": other})

	for path, want := range map[string]struct {
		status   int
		location string
	}{
		"/away": {302, "https://other.example.test/steal"},
		"/here": {307, "/next"},
	} {
		r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test" + path})
		got := decodeHTTPStream(t, r.body)
		if got.status != want.status || !got.end || !slices.Equal(got.header("Location"), []string{want.location}) {
			t.Fatalf("%s: %+v", path, got)
		}
		_, lines := readAudit(t, e.dir)
		if last := lines[len(lines)-1]; last.Outcome != fmt.Sprintf("status:%d", want.status) {
			t.Fatalf("%s: audit = %+v", path, last)
		}
	}
	if n := len(other.requests()); n != 0 {
		t.Fatalf("the redirect to another host was followed %d times", n)
	}
	if n := len(up.requests()); n != 2 {
		t.Fatalf("the allowed host got %d requests, want 2 (no redirect followed)", n)
	}
}

func TestHTTPRequestBodyLimit(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	up := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "POST", URL: "https://api.example.test/", Body: make([]byte, 1<<20+1)})
	if r.status != http.StatusRequestEntityTooLarge || r.body != `{"error":"the request body must be at most 1 MiB"}`+"\n" {
		t.Fatalf("oversized body: %d %s", r.status, r.body)
	}
	// An envelope too large to read at all gets the same answer.
	huge := `{"entry":"web-api","method":"POST","url":"https://api.example.test/","body":"` + strings.Repeat("A", 3<<20) + `"}`
	r2 := e.do(t, "POST", "/v1/http", []byte(huge), bearer(token))
	if r2.status != http.StatusRequestEntityTooLarge || r2.body != r.body {
		t.Fatalf("oversized envelope: %d %s", r2.status, r2.body)
	}
	if n := len(up.requests()); n != 0 {
		t.Fatalf("an oversized body reached the upstream %d times", n)
	}
	_, lines := readAudit(t, e.dir)
	if last := lines[len(lines)-1]; last.Operation != "http" || last.Outcome != "denied" {
		t.Fatalf("audit = %+v", last)
	}

	r = e.http(t, token, HTTPRequest{Entry: "web-api", Method: "POST", URL: "https://api.example.test/", Body: make([]byte, 1<<20)})
	if got := decodeHTTPStream(t, r.body); got.status != 200 {
		t.Fatalf("1 MiB body: %d %+v", r.status, got)
	}
	if reqs := up.requests(); len(reqs) != 1 || len(reqs[0].body) != 1<<20 {
		t.Fatalf("upstream did not get the 1 MiB body")
	}
}

func TestHTTPResponseIsCutAtTheLimit(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 10<<20+100)))
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/big"})
	got := decodeHTTPStream(t, r.body)
	if got.status != 200 || !got.end || !got.truncated || len(got.body) != 10<<20 || got.err != "" {
		t.Fatalf("status=%d end=%v truncated=%v len=%d err=%q", got.status, got.end, got.truncated, len(got.body), got.err)
	}
	_, lines := readAudit(t, e.dir)
	if last := lines[len(lines)-1]; last.Outcome != "status:200" {
		t.Fatalf("audit = %+v", last)
	}

	// A secret that straddles the limit: its start is not passed on.
	up2 := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("y", 10<<20-5) + apiSecret))
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up2})
	r = e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/big"})
	got = decodeHTTPStream(t, r.body)
	if !got.truncated || got.body != strings.Repeat("y", 10<<20-5) {
		t.Fatalf("straddling secret: truncated=%v len=%d tail=%q", got.truncated, len(got.body), got.body[max(0, len(got.body)-10):])
	}
}

func TestHTTPSlowUpstreamHeadersTimeOut(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	old := httpHeaderTimeout
	httpHeaderTimeout = 200 * time.Millisecond
	t.Cleanup(func() { httpHeaderTimeout = old })
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	start := time.Now()
	r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/slow"})
	got := decodeHTTPStream(t, r.body)
	if r.status != 200 || got.err != "the request failed: timed out" || got.status != 0 {
		t.Fatalf("slow upstream: %d %+v", r.status, got)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("the header timeout did not apply")
	}
	assertNoSecret(t, e, r)
	_, lines := readAudit(t, e.dir)
	if last := lines[len(lines)-1]; last.Outcome != "error" || last.Destination != "GET api.example.test/slow" {
		t.Fatalf("audit = %+v", last)
	}
}

// An agent must not learn which entries exist or what kind they are, on
// either route.
func TestHTTPWrongKindRefusalsAreIdentical(t *testing.T) {
	e, token := newHTTPEnv(t, "vps", "web-api")
	record := fakeSSH(t, 0)
	up := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	raw := func(path string, body any) string {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", "http://vault"+path, strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		var sb strings.Builder
		resp.Header.Del("Date")
		_ = resp.Header.Write(&sb)
		var buf [512]byte
		n, _ := resp.Body.Read(buf[:])
		return fmt.Sprintf("%d\n%s\n%s", resp.StatusCode, sb.String(), buf[:n])
	}
	httpReq := func(entry string) HTTPRequest {
		return HTTPRequest{Entry: entry, Method: "GET", URL: "https://api.example.test/"}
	}
	ungrantedHTTP := raw("/v1/http", httpReq("auth-api"))
	for name, entry := range map[string]string{"ssh-target granted": "vps", "missing": "no-such-entry", "ungranted ssh-target": "vps-port"} {
		if got := raw("/v1/http", httpReq(entry)); got != ungrantedHTTP {
			t.Errorf("/v1/http %s differs from ungranted:\n%s\nvs\n%s", name, got, ungrantedHTTP)
		}
	}
	if !strings.HasPrefix(ungrantedHTTP, "403\n") || !strings.HasSuffix(ungrantedHTTP, notAvailable) {
		t.Fatalf("ungranted = %q", ungrantedHTTP)
	}
	ungrantedSSH := raw("/v1/ssh", SSHRequest{Entry: "vps-port", Command: "id"})
	if got := raw("/v1/ssh", SSHRequest{Entry: "web-api", Command: "id"}); got != ungrantedSSH {
		t.Errorf("/v1/ssh with a granted http-credential differs from ungranted:\n%s\nvs\n%s", got, ungrantedSSH)
	}
	if ungrantedSSH != ungrantedHTTP {
		t.Errorf("the two routes refuse differently:\n%s\nvs\n%s", ungrantedSSH, ungrantedHTTP)
	}
	assertNotStarted(t, record)
	if n := len(up.requests()); n != 0 {
		t.Fatalf("a refused request reached the upstream")
	}
	_, lines := readAudit(t, e.dir)
	want := auditLine{Session: "agent", Entry: "auth-api", Operation: "http", Outcome: "denied"}
	found := false
	for _, l := range lines {
		l.Time = ""
		found = found || l == want
	}
	if !found {
		t.Fatalf("the ungranted refusal is not audited as %+v", want)
	}
}

func TestHTTPGrantEndsWhenTheAllowedHostsChange(t *testing.T) {
	e, token := newHTTPEnv(t, "auth-api")
	up := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up, "other.example.test:443": up})

	widened := vault.Entry{Name: "auth-api", Kind: vault.KindHTTPCredential, Metadata: vault.Metadata{
		AllowedHosts: []string{"api.example.test", "other.example.test"}, HeaderTemplate: "Authorization: Bearer {secret}",
	}, Secret: vault.NewSecret([]byte(apiSecret))}
	if err := e.vault.Put(widened); err != nil {
		t.Fatalf("put: %v", err)
	}
	for _, url := range []string{"https://api.example.test/", "https://other.example.test/"} {
		r := e.http(t, token, HTTPRequest{Entry: "auth-api", Method: "GET", URL: url})
		if r.status != http.StatusForbidden || r.body != notAvailable {
			t.Fatalf("%s after the allowlist changed: %d %s", url, r.status, r.body)
		}
	}
	if n := len(up.requests()); n != 0 {
		t.Fatalf("the upstream got %d requests", n)
	}
}

func TestHTTPCallerDisconnectCancelsTheUpstreamRequest(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	arrived, cancelled := make(chan struct{}), make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(20 * time.Second):
		}
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	ctx, cancel := context.WithCancel(context.Background())
	raw, _ := json.Marshal(HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/wait"})
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://vault/v1/http", strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("http: %v", err)
	}
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatalf("the request did not reach the upstream")
	}
	cancel()
	_ = resp.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(10 * time.Second):
		t.Fatalf("the upstream request was not cancelled when the caller went away")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, lines := readAudit(t, e.dir)
		last := lines[len(lines)-1]
		if last.Operation == "http" && last.Outcome == "error" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("last audit line = %+v, want an http error", last)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHTTPEntryWithoutUsableTemplateIsRefused(t *testing.T) {
	e, token := newHTTPEnv(t)
	// The store accepts this template; the broker refuses to send it, because
	// the header would control how the request is framed or routed.
	for i, tmpl := range []string{"Connection: {secret}", "Host: {secret}", "Proxy-Authorization: Basic {secret}"} {
		name := fmt.Sprintf("bad-%d", i)
		if err := e.vault.Put(vault.Entry{Name: name, Kind: vault.KindHTTPCredential, Metadata: vault.Metadata{
			AllowedHosts: []string{"api.example.test"}, HeaderTemplate: tmpl,
		}, Secret: vault.NewSecret([]byte(apiSecret))}); err != nil {
			t.Fatalf("put %q: %v", tmpl, err)
		}
		e.grant(t, "agent", name)
	}
	up := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	for i := range 3 {
		name := fmt.Sprintf("bad-%d", i)
		r := e.http(t, token, HTTPRequest{Entry: name, Method: "GET", URL: "https://api.example.test/"})
		want := `{"error":"this http-credential has no usable header template; store it again with a --header such as \"Authorization: Bearer {secret}\""}` + "\n"
		if r.status != http.StatusConflict || r.body != want {
			t.Fatalf("%s: %d %s", name, r.status, r.body)
		}
		assertNoSecret(t, e, r)
		_, lines := readAudit(t, e.dir)
		last := lines[len(lines)-1]
		last.Time = ""
		if want := (auditLine{Session: "agent", Entry: name, Operation: "http", Destination: "GET api.example.test/", Outcome: "entry_invalid"}); last != want {
			t.Fatalf("audit = %+v, want %+v", last, want)
		}
	}
	if n := len(up.requests()); n != 0 {
		t.Fatalf("the upstream got %d requests", n)
	}
}

// A body the broker cannot read in clear could carry the credential past the
// redaction, so it is not passed on.
func TestHTTPEncodedResponseIsNotPassedOn(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "br")
		_, _ = w.Write([]byte("compressed " + apiSecret))
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/"})
	got := decodeHTTPStream(t, r.body)
	if got.err == "" || got.body != "" || got.status != 0 {
		t.Fatalf("encoded response: %+v", got)
	}
	assertNoSecret(t, e, r)
	_, lines := readAudit(t, e.dir)
	if last := lines[len(lines)-1]; last.Outcome != "error" {
		t.Fatalf("audit = %+v", last)
	}
}

// TLS verification is always on: a server the trusted roots do not vouch for
// is refused before anything is sent.
func TestHTTPVerifiesTheServerCertificate(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	up := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})
	HTTPRootCAs = nil // the system roots do not know the test certificate

	r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/"})
	got := decodeHTTPStream(t, r.body)
	if got.err == "" || !strings.Contains(got.err, "certificate") {
		t.Fatalf("untrusted certificate: %+v", got)
	}
	if n := len(up.requests()); n != 0 {
		t.Fatalf("a request was sent to an unverified server")
	}
}

func TestHTTPNeedsTokenAndJSON(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	body, _ := json.Marshal(HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/"})
	if r := e.do(t, "POST", "/v1/http", body, bearer(strings.Repeat("ab", 32))); r.status != http.StatusUnauthorized {
		t.Fatalf("unknown token: %d %s", r.status, r.body)
	}
	if r := e.do(t, "POST", "/v1/http", []byte(`{"entry":"web-api","extra":1}`), bearer(token)); r.status != http.StatusBadRequest {
		t.Fatalf("unknown field: %d %s", r.status, r.body)
	}
}

// Regression: the shared frame writer still writes the ssh stream byte for
// byte as before.
func TestSSHWireFormatIsUnchanged(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	fakeSSH(t, 4)

	r := e.ssh(t, token, "vps", "uptime")

	var lines []string
	sc := bufio.NewScanner(strings.NewReader(r.body))
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	b64 := base64.StdEncoding.EncodeToString
	want := []string{
		`{"stdout":"` + b64([]byte("out:uptime\n")) + `"}`,
		`{"stderr":"` + b64([]byte("err:uptime\n")) + `"}`,
	}
	if len(lines) != 3 || lines[2] != `{"exit":4}` || !slices.Equal(slices.Sorted(slices.Values(lines[:2])), slices.Sorted(slices.Values(want))) {
		t.Fatalf("ssh stream = %q", r.body)
	}
	if !strings.HasSuffix(r.body, "\n") || r.header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("ssh stream framing changed: %q %q", r.body, r.header.Get("Content-Type"))
	}
}

func TestHTTPRangeRequestsAndPartialResponsesAreRefused(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	forceRange := false
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if forceRange {
			r.Header.Set("Range", "bytes=0-10")
		}
		if r.URL.Path == "/content-range" {
			w.Header().Set("Content-Range", "bytes 0-10/40")
			_, _ = w.Write([]byte("data:" + r.Header.Get("X-Api-Key")))
			return
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader("data:"+r.Header.Get("X-Api-Key")+":end"))
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	for _, h := range []HTTPHeader{{Name: "Range", Value: "bytes=0-10"}, {Name: "range", Value: "bytes=11-25"}, {Name: "If-Range", Value: `"x"`}} {
		r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/", Headers: []HTTPHeader{h}})
		want, _ := json.Marshal(ErrorResponse{Error: fmt.Sprintf("header %q is not allowed", h.Name)})
		if r.status != http.StatusBadRequest || r.body != string(want)+"\n" {
			t.Fatalf("%s: %d %s", h.Name, r.status, r.body)
		}
	}
	if n := len(up.requests()); n != 0 {
		t.Fatalf("a range request reached the upstream %d times", n)
	}

	forceRange = true // an upstream that answers 206 on its own
	for _, path := range []string{"/", "/content-range"} {
		r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test" + path})
		got := decodeHTTPStream(t, r.body)
		if got.err != "a partial response (206 or Content-Range) is not passed on" || got.body != "" || got.status != 0 {
			t.Fatalf("%s: %+v", path, got)
		}
		assertNoSecret(t, e, r)
		_, lines := readAudit(t, e.dir)
		if last := lines[len(lines)-1]; last.Outcome != "error" {
			t.Fatalf("%s: audit = %+v", path, last)
		}
	}
}

func setDuration(t *testing.T, p *time.Duration, d time.Duration) {
	t.Helper()
	old := *p
	*p = d
	t.Cleanup(func() { *p = old })
}

func TestHTTPTimeLimits(t *testing.T) {
	cases := []struct {
		name    string
		body    []byte
		handler http.HandlerFunc
		want    string
		status  int
	}{
		{"idle body", nil, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("a"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}, "the response body stalled for more than 200ms", 200},
		{"drip past the total", nil, func(w http.ResponseWriter, r *http.Request) {
			for {
				if _, err := w.Write([]byte("b")); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		}, "the request did not finish within 600ms", 200},
		{"request body never read", make([]byte, 1<<20), func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}, "the request did not finish within 600ms", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, token := newHTTPEnv(t, "web-api")
			setDuration(t, &httpIdleTimeout, 200*time.Millisecond)
			setDuration(t, &httpTotalTimeout, 600*time.Millisecond)
			release := make(chan struct{})
			up := httptestUpstreamNoRead(t, tc.handler, release)
			routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

			start := time.Now()
			r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "POST", URL: "https://api.example.test/", Body: tc.body})
			close(release)
			got := decodeHTTPStream(t, r.body)
			if got.err != tc.want || got.status != tc.status {
				t.Fatalf("result = status %d err %q, want %d %q", got.status, got.err, tc.status, tc.want)
			}
			if time.Since(start) > 5*time.Second {
				t.Fatalf("the limit did not apply")
			}
			_, lines := readAudit(t, e.dir)
			if last := lines[len(lines)-1]; last.Outcome != "error" {
				t.Fatalf("audit = %+v", last)
			}
		})
	}
}

// httptestUpstreamNoRead is an upstream whose handler does not read the
// request body first, so a stalled upstream can be simulated.
func httptestUpstreamNoRead(t *testing.T, h http.HandlerFunc, release chan struct{}) *upstream {
	t.Helper()
	cert, _ := testCert()
	u := &upstream{}
	u.srv = httptestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			select {
			case <-release:
				cancel()
			case <-ctx.Done():
			}
		}()
		h(w, r.WithContext(ctx))
	}), cert)
	t.Cleanup(u.srv.Close)
	return u
}

func TestHTTPSecretWithSurroundingWhitespaceIsUnusable(t *testing.T) {
	e, token := newHTTPEnv(t)
	up := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})
	for i, secret := range []string{" " + apiSecret, apiSecret + " ", "\t" + apiSecret} {
		name := fmt.Sprintf("ws-%d", i)
		if err := e.vault.Put(vault.Entry{Name: name, Kind: vault.KindHTTPCredential, Metadata: vault.Metadata{
			AllowedHosts: []string{"api.example.test"}, HeaderTemplate: "X-Api-Key: {secret}",
		}, Secret: vault.NewSecret([]byte(secret))}); err != nil {
			t.Fatalf("put: %v", err)
		}
		e.grant(t, "agent", name)
		r := e.http(t, token, HTTPRequest{Entry: name, Method: "GET", URL: "https://api.example.test/"})
		want := `{"error":"this http-credential's secret cannot be sent in a header: it starts or ends with a space or tab, or holds a control character; store the entry again with a credential that has neither"}` + "\n"
		if r.status != http.StatusConflict || r.body != want {
			t.Fatalf("%q: %d %s", secret, r.status, r.body)
		}
		_, lines := readAudit(t, e.dir)
		if last := lines[len(lines)-1]; last.Outcome != "entry_invalid" || last.Entry != name {
			t.Fatalf("%q: audit = %+v", secret, last)
		}
	}
	if n := len(up.requests()); n != 0 {
		t.Fatalf("the upstream got %d requests", n)
	}
}

func TestHTTPResponseHeaderNamedAfterTheSecretIsDropped(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header()[r.Header.Get("X-Api-Key")] = []string{"x"}
		w.Header()["X-"+r.Header.Get("X-Api-Key")+"-Tail"] = []string{"y"}
		w.Header().Set("X-Kept", "z")
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/"})
	got := decodeHTTPStream(t, r.body)
	if got.status != 200 || !slices.Equal(got.header("X-Kept"), []string{"z"}) {
		t.Fatalf("result = %+v", got)
	}
	for _, h := range got.headers {
		if strings.Contains(strings.ToLower(h.Name), strings.ToLower(apiSecret)) {
			t.Fatalf("header %q carries the secret in its name", h.Name)
		}
	}
	if strings.Contains(strings.ToLower(r.body), strings.ToLower(apiSecret)) {
		t.Fatalf("the response carries the secret in some case")
	}
}

func TestHTTPUnwritableAuditLogSendsNothing(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	up := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})
	blockAudit(t, e.dir)

	r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test/"})
	if r.status != http.StatusInternalServerError || r.body != `{"error":"the audit log cannot be written; the request was not sent"}`+"\n" {
		t.Fatalf("unwritable audit: %d %s", r.status, r.body)
	}
	if n := len(up.requests()); n != 0 {
		t.Fatalf("the request was sent %d times without an audit line", n)
	}
}

// Transport errors can quote upstream bytes with escapes the redaction
// would not match, so none of their text reaches the caller.
func TestHTTPTransportErrorIsAFixedMessage(t *testing.T) {
	e, token := newHTTPEnv(t)
	const odd = `odd"secret\value-0123456789`
	if err := e.vault.Put(vault.Entry{Name: "odd-api", Kind: vault.KindHTTPCredential, Metadata: vault.Metadata{
		AllowedHosts: []string{"api.example.test"}, HeaderTemplate: "X-Api-Key: {secret}",
	}, Secret: vault.NewSecret([]byte(odd))}); err != nil {
		t.Fatalf("put: %v", err)
	}
	e.grant(t, "agent", "odd-api")
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 " + r.Header.Get("X-Api-Key") + " OK\r\n\r\n")
		_ = buf.Flush()
	})
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	r := e.http(t, token, HTTPRequest{Entry: "odd-api", Method: "GET", URL: "https://api.example.test/"})
	got := decodeHTTPStream(t, r.body)
	if got.err != "the request failed: the host sent a malformed response" {
		t.Fatalf("result = %+v", got)
	}
	if len(up.requests()) != 1 || up.requests()[0].header.Get("X-Api-Key") != odd {
		t.Fatalf("the upstream did not get the credential")
	}
	raw, _ := readAudit(t, e.dir)
	for _, part := range []string{"secret", "0123456789"} {
		if strings.Contains(r.body, part) || strings.Contains(raw, part) {
			t.Fatalf("part %q of the secret reached the caller or the audit log", part)
		}
	}
}

func TestHTTPAuditDestinationIsCut(t *testing.T) {
	e, token := newHTTPEnv(t, "web-api")
	up := newUpstream(t, nil)
	routeHTTP(t, map[string]*upstream{"api.example.test:443": up})

	path := "/" + strings.Repeat("p", 1000)
	r := e.http(t, token, HTTPRequest{Entry: "web-api", Method: "GET", URL: "https://api.example.test" + path + "?q=1"})
	if got := decodeHTTPStream(t, r.body); got.status != 200 {
		t.Fatalf("result = %+v", got)
	}
	_, lines := readAudit(t, e.dir)
	want := ("GET api.example.test" + path)[:256]
	if last := lines[len(lines)-1]; last.Destination != want {
		t.Fatalf("destination = %d bytes %.40q..., want the first 256 bytes", len(last.Destination), last.Destination)
	}
}
