package broker

import (
	"bytes"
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

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

const (
	// maxHTTPRequestBody bounds the body an agent may send upstream.
	maxHTTPRequestBody = 1 << 20
	// maxHTTPEnvelope bounds the JSON request to the broker: the body travels
	// in base64 (4/3 of its size) next to the URL and headers.
	maxHTTPEnvelope = 2 << 20
	// maxHTTPResponseBody is where the response body stream is cut.
	maxHTTPResponseBody = 10 << 20
	// maxDestination bounds the destination written to the audit log.
	maxDestination = 256

	redactedText = "[redacted]"

	msgHTTPBodyTooLarge = "the request body must be at most 1 MiB"
	msgHTTPMethod       = "method must be one of GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS"
	msgHTTPHostRefused  = "the URL host and port are not in this entry's allowed hosts"
	msgHTTPTemplate     = `this http-credential has no usable header template; store it again with a --header such as "Authorization: Bearer {secret}"`
	msgHTTPHeaderCtl    = "header names and values must not contain CR, LF or NUL"
	msgAuditHTTP        = "the audit log cannot be written; the request was not sent"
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
	case errors.As(readErr, &tooBig) || decodeErr == nil && len(req.Body) > maxHTTPRequestBody:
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
			return errUnusableEntry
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
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_' || c == ':') {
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
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", r)) {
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
		Proxy: http.ProxyFromEnvironment,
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
// included, and the wait between two body reads by httpIdleTimeout.
func forwardHTTP(req *http.Request, out *frameWriter, secret []byte) (int, HTTPFrame) {
	errTotal := fmt.Errorf("the request did not finish within %s", httpTotalTimeout)
	errIdle := fmt.Errorf("the response body stalled for more than %s", httpIdleTimeout)
	ctx, stall := context.WithCancelCause(req.Context())
	defer stall(nil)
	ctx, stop := context.WithTimeoutCause(ctx, httpTotalTimeout, errTotal)
	defer stop()
	req = req.WithContext(ctx)
	failed := func(prefix string, err error) HTTPFrame {
		if c := context.Cause(ctx); c == errTotal || c == errIdle {
			return HTTPFrame{Error: c.Error()}
		}
		return HTTPFrame{Error: redactString(prefix+err.Error(), secret)}
	}

	tr := newHTTPTransport()
	defer tr.CloseIdleConnections()
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return 0, failed("the request failed: ", err)
	}
	defer resp.Body.Close()
	// The transport asks for gzip and decodes it itself. Any other encoding
	// would hide the credential from the redaction.
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
		return 0, HTTPFrame{Error: "the response uses a content encoding the broker cannot inspect, so it is not passed on"}
	}
	if resp.StatusCode == http.StatusPartialContent || resp.Header.Get("Content-Range") != "" {
		return 0, HTTPFrame{Error: "a partial response (206 or Content-Range) is not passed on"}
	}
	out.write(HTTPFrame{Status: resp.StatusCode, Headers: responseHeaders(resp.Header, secret)})

	idle := time.AfterFunc(httpIdleTimeout, func() { stall(errIdle) })
	defer idle.Stop()

	red := redactor{secret: secret}
	// One byte past the limit is read to tell a cut body from one that is
	// exactly the limit.
	body := io.LimitReader(resp.Body, maxHTTPResponseBody+1)
	buf := make([]byte, 32<<10)
	var total int
	for {
		n, err := body.Read(buf)
		idle.Reset(httpIdleTimeout)
		cut := total+n > maxHTTPResponseBody
		if cut {
			n = maxHTTPResponseBody - total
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
			if chunk := red.feed(nil, true); len(chunk) > 0 {
				out.write(HTTPFrame{Body: chunk})
			}
			return resp.StatusCode, HTTPFrame{End: true}
		case err != nil:
			return resp.StatusCode, failed("reading the response failed: ", err)
		}
	}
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
