package broker

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/http/httpproxy"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

const (
	// MaxHTTPRequestBody bounds the body an agent may send upstream.
	MaxHTTPRequestBody = 1 << 20
	// maxHTTPEnvelope bounds the JSON request to the broker: the body travels
	// in base64 (4/3 of its size) next to the URL and headers.
	maxHTTPEnvelope = 2 << 20
	// MaxHTTPResponseBody is where the response body stream is cut.
	MaxHTTPResponseBody = 10 << 20
	// maxDestination bounds the destination written to the audit log.
	maxDestination = 256

	redactedText = "[redacted]"

	msgHTTPMethod      = "method must be one of GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS"
	msgHTTPHostRefused = "the URL host and port are not in this entry's allowed hosts"
	msgHTTPSecret      = "this http-credential's secret cannot be sent in a header: it starts or ends with a space or tab, or holds a control character; store the entry again with a credential that has neither"
	msgHTTPTemplate    = `this http-credential has no usable header template; store it again with a --header such as "Authorization: Bearer {secret}"`
	msgHTTPHeaderCtl   = "header names and values must not contain CR, LF or NUL"
	msgAuditHTTP       = "the audit log cannot be written; the request was not sent"
)

var (
	// HTTPRootCAs, when set, replaces the system roots the broker trusts for
	// credential requests. Tests set it; nothing else does.
	HTTPRootCAs *x509.CertPool
	// HTTPDialAddress maps the "host:port" a credential request connects to.
	// Tests point it at a local server; it is the identity otherwise.
	HTTPDialAddress = func(addr string) string { return addr }
	// httpHeaderTimeout bounds the wait for the upstream's response headers.
	// Tests shorten it.
	httpHeaderTimeout = 30 * time.Second
	// httpTotalTimeout bounds a whole request, from sending it to the end of
	// the response body. Tests shorten it.
	httpTotalTimeout = 5 * time.Minute
	// httpIdleTimeout bounds the wait between two reads of the response
	// body. Tests shorten it.
	httpIdleTimeout = 60 * time.Second

	httpMethods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}

	errUnusableEntry = errors.New("unusable http-credential")
	// errProxyConfig is a proxy setting in the environment that does not
	// make a usable proxy URL. Its value is never repeated.
	errProxyConfig    = errors.New("unusable proxy setting")
	errUnusableSecret = errors.New("unusable http-credential secret")

	msgHTTPBodyTooLarge = fmt.Sprintf("the request body must be at most %d MiB", MaxHTTPRequestBody>>20)
)

// HTTPHeader is one header line of a request or response.
type HTTPHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// HTTPRequest is the body of POST /v1/http. Body is base64 in JSON.
type HTTPRequest struct {
	Entry   string       `json:"entry"`
	Method  string       `json:"method"`
	URL     string       `json:"url"`
	Headers []HTTPHeader `json:"headers,omitempty"`
	Body    []byte       `json:"body,omitempty"`
}

// HTTPFrame is one line of the POST /v1/http response stream. The first frame
// has Status and the response headers; then Body frames as the body arrives;
// the last frame has End (with Truncated if the body was cut at 10 MiB) or
// Error if the request could not be completed. An Error frame may come first
// when no response arrived.
type HTTPFrame struct {
	Status    int          `json:"status,omitempty"`
	Headers   []HTTPHeader `json:"headers,omitempty"`
	Body      []byte       `json:"body,omitempty"`
	End       bool         `json:"end,omitempty"`
	Truncated bool         `json:"truncated,omitempty"`
	Error     string       `json:"error,omitempty"`
}

// httpTarget is a request URL that passed the scheme and host rules.
type httpTarget struct {
	url  *url.URL
	host string // normalized host, without brackets
	port string // decimal port, "443" when the URL has none
}

func (b *Broker) runHTTP(w http.ResponseWriter, r *http.Request) {
	raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, maxHTTPEnvelope))
	var req HTTPRequest
	decodeErr := readErr
	if decodeErr == nil {
		decodeErr = decodeBody(raw, &req)
	}
	session, ok := b.sessionFor(r)
	rec := auditRecord{Session: session, Entry: req.Entry, Operation: opHTTP, Outcome: outcomeDenied}
	if req.Entry != "" && !vault.ValidName(req.Entry) {
		rec.Entry, rec.InvalidEntry = "", true
	}
	refuse := func(status int, msg string) {
		_ = b.audit(rec) // the request is refused whether or not the line is written
		writeError(w, status, msg)
	}
	var tooBig *http.MaxBytesError
	switch {
	case !ok:
		refuse(http.StatusUnauthorized, msgUnauthorized)
		return
	case errors.As(readErr, &tooBig) || decodeErr == nil && len(req.Body) > MaxHTTPRequestBody:
		refuse(http.StatusRequestEntityTooLarge, msgHTTPBodyTooLarge)
		return
	case decodeErr != nil:
		refuse(http.StatusBadRequest, `the request must be JSON: {"entry": "...", "method": "...", "url": "...", "headers": [{"name": "...", "value": "..."}], "body": "<base64>"}`)
		return
	}
	granted, ok := b.grantFor(session, req.Entry)
	if !ok {
		refuse(http.StatusForbidden, msgNotAvailable)
		return
	}
	info, err := b.vault.Entry(req.Entry)
	if err != nil && !errors.Is(err, vault.ErrEntryNotFound) {
		rec.Outcome = outcomeError
		refuse(http.StatusInternalServerError, msgVaultRead)
		return
	}
	if err != nil || info.Kind != vault.KindHTTPCredential || !sameTarget(granted, info) {
		refuse(http.StatusForbidden, msgNotAvailable)
		return
	}
	if !slices.Contains(httpMethods, req.Method) {
		refuse(http.StatusBadRequest, msgHTTPMethod)
		return
	}
	target, msg := parseTarget(req.URL)
	if msg != "" {
		refuse(http.StatusBadRequest, msg)
		return
	}
	rec.Destination = httpDestination(req.Method, target)
	if !hostAllowed(target, info.Metadata.AllowedHosts) {
		refuse(http.StatusForbidden, msgHTTPHostRefused)
		return
	}
	tmplName, prefix, suffix, ok := parseTemplate(info.Metadata.HeaderTemplate)
	if !ok {
		rec.Outcome = outcomeEntryInvalid
		refuse(http.StatusConflict, msgHTTPTemplate)
		return
	}
	if msg := checkCallerHeaders(req.Headers, tmplName); msg != "" {
		refuse(http.StatusBadRequest, msg)
		return
	}

	// The secret exists only while Use runs: to build the header and to
	// redact it from the response.
	started, auditFailed := false, false
	var final HTTPFrame
	var status int
	useErr := b.vault.Use(req.Entry, func(secret []byte) error {
		if !usableSecret(secret) {
			return errUnusableSecret
		}
		var body io.Reader = http.NoBody
		if len(req.Body) > 0 {
			body = bytes.NewReader(req.Body)
		}
		up, err := http.NewRequestWithContext(r.Context(), req.Method, target.url.String(), body)
		if err != nil {
			return errUnusableEntry // cannot happen for a URL that passed parseTarget
		}
		for _, h := range req.Headers {
			up.Header.Add(h.Name, h.Value)
		}
		up.Header.Set(tmplName, prefix+string(secret)+suffix)

		// As for ssh: the started line is written before anything is sent.
		rec.Outcome = outcomeStarted
		if err := b.audit(rec); err != nil {
			auditFailed = true
			return nil
		}
		started = true
		out := &frameWriter{w: w, rc: http.NewResponseController(w)}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		_ = out.rc.Flush()
		status, final = forwardHTTP(up, out, secret)
		out.write(final)
		return nil
	})
	switch {
	case auditFailed:
		writeError(w, http.StatusInternalServerError, msgAuditHTTP)
		return
	case started:
		rec.Outcome = outcomeError
		if final.End {
			rec.Outcome = "status:" + strconv.Itoa(status)
		}
		if err := b.audit(rec); err != nil {
			log.Printf("engram vault broker: audit log write failed after an http request: %v", err)
		}
		return
	case errors.Is(useErr, errUnusableSecret):
		rec.Outcome = outcomeEntryInvalid
		refuse(http.StatusConflict, msgHTTPSecret)
	case errors.Is(useErr, errUnusableEntry):
		rec.Outcome = outcomeEntryInvalid
		refuse(http.StatusConflict, msgHTTPTemplate)
	case errors.Is(useErr, vault.ErrEntryNotFound):
		rec.Outcome = outcomeDenied
		refuse(http.StatusForbidden, msgNotAvailable) // removed in the meantime
	default:
		rec.Outcome = outcomeError
		refuse(http.StatusInternalServerError, msgVaultRead)
	}
}

// parseTarget applies the URL rules: an absolute https URL without user
// information, an ASCII host, and a valid port.
func parseTarget(raw string) (httpTarget, string) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" {
		return httpTarget{}, "url must be an absolute https:// URL"
	}
	if u.Scheme != "https" {
		return httpTarget{}, "only https:// URLs are allowed"
	}
	if u.User != nil {
		return httpTarget{}, "the URL must not carry a user name or password"
	}
	host, ok := normalizeHost(u.Hostname())
	if !ok {
		return httpTarget{}, "the URL host must be an ASCII host name or IP address"
	}
	port, ok := normalizePort(u.Port(), strings.HasSuffix(u.Host, ":"))
	if !ok {
		return httpTarget{}, "the URL port must be between 1 and 65535"
	}
	t := httpTarget{host: host, port: port}
	clean := *u
	clean.Host = hostPort(host, port)
	clean.Fragment, clean.RawFragment = "", ""
	t.url = &clean
	return t, ""
}

// normalizeHost lowercases an ASCII host and removes one trailing dot. A
// non-ASCII host, or one with characters no host name or IP literal has, is
// refused.
func normalizeHost(h string) (string, bool) {
	for i := 0; i < len(h); i++ {
		if h[i] >= utf8.RuneSelf {
			return "", false
		}
	}
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	if h == "" || strings.HasSuffix(h, ".") {
		return "", false
	}
	for _, c := range h {
		allowed := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_' || c == ':'
		if !allowed {
			return "", false
		}
	}
	return h, true
}

// normalizePort returns the decimal port, "443" when there is none.
func normalizePort(p string, emptyColon bool) (string, bool) {
	if p == "" {
		return "443", !emptyColon
	}
	if strings.TrimLeft(p, "0123456789") != "" {
		return "", false
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return "", false
	}
	return strconv.Itoa(n), true
}

// hostPort is the URL host: the port is left out when it is 443.
func hostPort(host, port string) string {
	if port == "443" {
		if strings.Contains(host, ":") {
			return "[" + host + "]"
		}
		return host
	}
	return net.JoinHostPort(host, port)
}

// hostAllowed reports whether the target matches an allowed host exactly,
// after the same normalization. An allowed host without a port allows only
// port 443.
func hostAllowed(t httpTarget, allowed []string) bool {
	for _, a := range allowed {
		u, err := url.Parse("//" + a)
		if err != nil {
			continue
		}
		host, ok := normalizeHost(u.Hostname())
		if !ok {
			continue
		}
		port, ok := normalizePort(u.Port(), strings.HasSuffix(u.Host, ":"))
		if ok && host == t.host && port == t.port {
			return true
		}
	}
	return false
}

// httpDestination is "METHOD host[:port]/path" for the audit log, without
// the query string, at most maxDestination bytes.
func httpDestination(method string, t httpTarget) string {
	path := t.url.EscapedPath()
	if path == "" {
		path = "/"
	}
	d := method + " " + hostPort(t.host, t.port) + path
	if len(d) > maxDestination {
		d = d[:maxDestination] // escaped paths are ASCII
	}
	return d
}

// reservedHeader is a header the broker owns: it frames or routes the
// request, belongs to a proxy, or asks for part of a response (an echoed
// secret returned in ranges would reach the agent in pieces no single
// response contains).
func reservedHeader(name string) bool {
	switch n := strings.ToLower(name); n {
	case "host", "connection", "transfer-encoding", "content-length", "accept-encoding", "upgrade", "te", "trailer", "range", "if-range":
		return true
	default:
		return strings.HasPrefix(n, "proxy-")
	}
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		token := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", r)
		if !token {
			return false
		}
	}
	return true
}

// parseTemplate splits "Name: value with {secret}" into the header name and
// the text before and after the placeholder. The store checks templates when
// they are written; this refuses one it lets through that the broker cannot
// send, such as a header the broker owns.
func parseTemplate(t string) (name, prefix, suffix string, ok bool) {
	name, value, found := strings.Cut(t, ":")
	if !found || !validHeaderName(name) || reservedHeader(name) || strings.Count(value, vault.SecretPlaceholder) != 1 {
		return "", "", "", false
	}
	if strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 && r != '\t' || r == 0x7f }) {
		return "", "", "", false
	}
	prefix, suffix, _ = strings.Cut(strings.TrimLeft(value, " \t"), vault.SecretPlaceholder)
	return name, prefix, suffix, true
}

// usableSecret refuses a secret that cannot be a header value, and one that
// starts or ends with a space or tab: the server trims those, so an echo
// would come back without them and the exact-bytes redaction would miss it.
func usableSecret(s []byte) bool {
	if len(s) == 0 || s[0] == ' ' || s[0] == '\t' || s[len(s)-1] == ' ' || s[len(s)-1] == '\t' {
		return false
	}
	for _, c := range s {
		if c < 0x20 && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}

// checkCallerHeaders returns why the caller's headers are refused, or "".
func checkCallerHeaders(hs []HTTPHeader, tmplName string) string {
	tmpl := strings.ToLower(tmplName)
	authLike := tmpl == "authorization" || tmpl == "cookie"
	for _, h := range hs {
		if strings.ContainsAny(h.Name, "\r\n\x00") || strings.ContainsAny(h.Value, "\r\n\x00") {
			return msgHTTPHeaderCtl
		}
		if !validHeaderName(h.Name) {
			return "invalid header name"
		}
		n := strings.ToLower(h.Name)
		if n == tmpl || reservedHeader(n) || authLike && (n == "authorization" || n == "cookie") {
			return fmt.Sprintf("header %q is not allowed", h.Name)
		}
	}
	return ""
}

// newHTTPTransport is the transport for credential requests: TLS verified
// against HTTPRootCAs or the system roots, the process's proxy settings, a
// bound on the wait for response headers, and nothing the request can change.
func newHTTPTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	return &http.Transport{
		// Read on every request (http.ProxyFromEnvironment reads it once
		// per process).
		Proxy: func(r *http.Request) (*url.URL, error) {
			p, err := httpproxy.FromEnvironment().ProxyFunc()(r.URL)
			if err != nil || p != nil && !usableProxy(p) {
				return nil, errProxyConfig
			}
			return p, nil
		},
		DisableCompression: true, // forwardHTTP asks for gzip and decodes it
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, HTTPDialAddress(addr))
		},
		TLSClientConfig:        &tls.Config{RootCAs: HTTPRootCAs, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  httpHeaderTimeout,
		MaxResponseHeaderBytes: 1 << 20,
		DisableKeepAlives:      true,
	}
}

// forwardHTTP sends req, writes the status frame and the body frames with
// every occurrence of secret replaced, and returns the status and the final
// frame. It never follows a redirect: Transport.RoundTrip returns the 3xx.
//
// The whole request is bounded by httpTotalTimeout, sending the body
// included. httpIdleTimeout bounds each wait for upstream body bytes; time
// spent writing to a slow caller does not count.
func forwardHTTP(req *http.Request, out *frameWriter, secret []byte) (int, HTTPFrame) {
	errTotal := fmt.Errorf("the request did not finish within %s", httpTotalTimeout)
	errIdle := fmt.Errorf("the response body stalled for more than %s", httpIdleTimeout)
	ctx, stall := context.WithCancelCause(req.Context())
	defer stall(nil)
	ctx, stop := context.WithTimeoutCause(ctx, httpTotalTimeout, errTotal)
	defer stop()
	req = req.WithContext(ctx)
	// Error text from the transport can quote upstream bytes with escapes the
	// redaction would not match, so the caller gets a fixed message instead.
	failed := func(prefix string, err error) HTTPFrame {
		if c := context.Cause(ctx); c == errTotal || c == errIdle {
			return HTTPFrame{Error: c.Error()}
		}
		if class := failureClass(err); class != "" {
			return HTTPFrame{Error: prefix + class}
		}
		return HTTPFrame{Error: strings.TrimSuffix(prefix, ": ")}
	}
	// The broker asks for gzip and decodes it itself, so it sees every
	// Content-Encoding line the upstream sent.
	req.Header.Set("Accept-Encoding", "gzip")

	tr := newHTTPTransport()
	defer tr.CloseIdleConnections()
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return 0, failed("the request failed: ", err)
	}
	defer func() { _ = resp.Body.Close() }()
	gz, ok := encodingOf(resp.Header)
	if !ok {
		return 0, HTTPFrame{Error: "the response uses a content encoding the broker cannot inspect, so it is not passed on"}
	}
	if resp.StatusCode == http.StatusPartialContent || resp.Header.Get("Content-Range") != "" {
		return 0, HTTPFrame{Error: "a partial response (206 or Content-Range) is not passed on"}
	}
	header := resp.Header.Clone()
	header.Del("Content-Encoding")
	if gz {
		header.Del("Content-Length") // it counts the encoded bytes
	}
	out.write(HTTPFrame{Status: resp.StatusCode, Headers: responseHeaders(header, secret)})

	var raw io.Reader = resp.Body
	if gz {
		raw = &gunzipReader{r: resp.Body}
	}
	idle := time.AfterFunc(httpIdleTimeout, func() { stall(errIdle) })
	defer idle.Stop()

	red := redactor{secret: secret}
	// One byte past the limit is read to tell a cut body from one that is
	// exactly the limit. The limit applies to the decoded body.
	body := io.LimitReader(raw, MaxHTTPResponseBody+1)
	buf := make([]byte, 32<<10)
	var total int
	for {
		idle.Reset(httpIdleTimeout)
		n, err := body.Read(buf)
		idle.Stop()
		cut := total+n > MaxHTTPResponseBody
		if cut {
			n = MaxHTTPResponseBody - total
		}
		total += n
		if n > 0 {
			if chunk := red.feed(buf[:n], false); len(chunk) > 0 {
				out.write(HTTPFrame{Body: chunk})
			}
		}
		switch {
		case cut:
			if chunk := red.cut(); len(chunk) > 0 {
				out.write(HTTPFrame{Body: chunk})
			}
			return resp.StatusCode, HTTPFrame{End: true, Truncated: true}
		case errors.Is(err, io.EOF):
			// A limit that fires tears the connection down, and the transport
			// can report that as a clean end of the body. A body cut by a
			// limit is not a complete response.
			if c := context.Cause(ctx); c == errTotal || c == errIdle {
				return resp.StatusCode, HTTPFrame{Error: c.Error()}
			}
			if chunk := red.feed(nil, true); len(chunk) > 0 {
				out.write(HTTPFrame{Body: chunk})
			}
			return resp.StatusCode, HTTPFrame{End: true}
		case err != nil:
			return resp.StatusCode, failed("reading the response failed: ", err)
		}
	}
}

// encodingOf reads every Content-Encoding line and comma-separated value.
// It accepts none, identity, or one gzip (which the broker decodes); any
// other encoding, or more than one layer, would hide the body from the
// redaction.
func encodingOf(h http.Header) (gz bool, ok bool) {
	for _, line := range h.Values("Content-Encoding") {
		for _, v := range strings.Split(line, ",") {
			switch v = strings.ToLower(strings.TrimSpace(v)); {
			case v == "identity" || v == "":
			case v == "gzip" && !gz:
				gz = true
			default:
				return false, false
			}
		}
	}
	return gz, true
}

// gunzipReader decodes a gzip body, starting on the first read so that an
// empty body (a HEAD answer, a 304) is simply empty.
type gunzipReader struct {
	r  io.Reader
	zr *gzip.Reader
}

func (g *gunzipReader) Read(p []byte) (int, error) {
	if g.zr == nil {
		zr, err := gzip.NewReader(g.r)
		if err != nil {
			return 0, err // io.EOF for an empty body
		}
		zr.Multistream(false)
		g.zr = zr
	}
	return g.zr.Read(p)
}

// failureClass names what went wrong without any text from the upstream, or
// returns "" when it cannot tell.
func failureClass(err error) string {
	var certErr *tls.CertificateVerificationError
	var unknownCA x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalid x509.CertificateInvalidError
	var netErr net.Error
	var opErr *net.OpError
	var dnsErr *net.DNSError
	switch {
	case errors.Is(err, errProxyConfig):
		return "the proxy setting (HTTPS_PROXY, HTTP_PROXY or ALL_PROXY) is not valid; the request was not sent"
	case errors.As(err, &certErr) || errors.As(err, &unknownCA) || errors.As(err, &hostErr) || errors.As(err, &invalid):
		return "the server's TLS certificate did not verify"
	case errors.Is(err, context.Canceled):
		return "the request was cancelled"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout():
		return "timed out"
	case errors.As(err, &dnsErr) || errors.As(err, &opErr) && opErr.Op == "dial":
		return "could not connect to the host"
	// Before the EOF case: a gzip body cut short also reports an EOF.
	// net/http reports a bad status line or header only in its error text,
	// which is matched here and never passed on.
	case errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) || strings.Contains(err.Error(), "malformed HTTP"):
		return "the host sent a malformed response"
	case errors.As(err, &opErr) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF):
		return "the connection to the host failed"
	default:
		return "" // unclassified: the caller says only that the request failed
	}
}

// usableProxy reports a proxy URL the transport can use: http, https or
// socks5, a host and a valid port if any. A path or a query is accepted:
// the transport ignores both when it connects to a proxy.
func usableProxy(p *url.URL) bool {
	switch p.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return false
	}
	// A host ending in a bare colon is what the proxy library produces for a
	// value it could not parse (it retries with "http://" in front).
	if p.Hostname() == "" || strings.HasSuffix(p.Host, ":") || p.Opaque != "" {
		return false
	}
	_, ok := normalizePort(p.Port(), false)
	return p.Port() == "" || ok
}

// hopByHop are the response headers that describe one connection, not the
// response.
var hopByHop = []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// responseHeaders returns the response headers sorted by name, without the
// hop-by-hop ones and those whose name holds the secret in any case (names
// are canonicalized, so the exact bytes may not match), with the secret
// replaced in every value.
func responseHeaders(h http.Header, secret []byte) []HTTPHeader {
	lowSecret := strings.ToLower(string(secret))
	drop := map[string]bool{}
	for _, n := range hopByHop {
		drop[n] = true
	}
	for _, v := range h.Values("Connection") {
		for _, n := range strings.Split(v, ",") {
			drop[http.CanonicalHeaderKey(strings.TrimSpace(n))] = true
		}
	}
	out := []HTTPHeader{}
	for _, name := range slices.Sorted(maps.Keys(h)) {
		if drop[http.CanonicalHeaderKey(name)] || strings.Contains(strings.ToLower(name), lowSecret) {
			continue
		}
		for _, v := range h[name] {
			out = append(out, HTTPHeader{Name: name, Value: redactString(v, secret)})
		}
	}
	return out
}

func redactString(s string, secret []byte) string {
	return strings.ReplaceAll(s, string(secret), redactedText)
}

// redactor replaces every occurrence of secret in a stream. It holds back the
// last len(secret)-1 bytes of what it was fed, so an occurrence split across
// chunks is still found.
type redactor struct {
	secret  []byte
	pending []byte
}

// feed adds p and returns what can be passed on. With final set it also
// returns what was held back.
func (r *redactor) feed(p []byte, final bool) []byte {
	buf := append(r.pending, p...)
	var out []byte
	for {
		i := bytes.Index(buf, r.secret)
		if i < 0 {
			break
		}
		out = append(out, buf[:i]...)
		out = append(out, redactedText...)
		buf = buf[i+len(r.secret):]
	}
	keep := 0
	if !final {
		keep = min(len(r.secret)-1, len(buf))
	}
	out = append(out, buf[:len(buf)-keep]...)
	r.pending = append([]byte(nil), buf[len(buf)-keep:]...)
	return out
}

// cut returns what was held back when the stream is cut, except an ending
// that could be the start of the secret.
func (r *redactor) cut() []byte {
	p := r.pending
	for k := min(len(p), len(r.secret)-1); k > 0; k-- {
		if bytes.HasSuffix(p, r.secret[:k]) {
			p = p[:len(p)-k]
			break
		}
	}
	r.pending = nil
	return p
}
