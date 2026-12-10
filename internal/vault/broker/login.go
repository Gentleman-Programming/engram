package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

// LoginRequest is the body of POST /v1/login. Show opens a visible browser
// window instead of a headless one.
type LoginRequest struct {
	Entry string `json:"entry"`
	Show  bool   `json:"show,omitempty"`
}

// StorageState is the answer to a successful POST /v1/login: the session in
// the shape Playwright calls storage state.
type StorageState struct {
	Cookies []StorageCookie `json:"cookies"`
	Origins []StorageOrigin `json:"origins"`
}

// StorageCookie is one cookie of the session. Expires is -1 for a session
// cookie.
type StorageCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires"`
	HTTPOnly bool    `json:"httpOnly"`
	Secure   bool    `json:"secure"`
	SameSite string  `json:"sameSite"`
}

// StorageOrigin holds the localStorage of one origin.
type StorageOrigin struct {
	Origin       string        `json:"origin"`
	LocalStorage []StorageItem `json:"localStorage"`
}

// StorageItem is one localStorage entry.
type StorageItem struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

const (
	opLogin = "login"

	msgLoginJSON  = `the request must be JSON: {"entry": "...", "show": false}`
	msgLoginEntry = "this web-login cannot be used: a login needs an https:// allowed origin; store the entry again with one"
	msgAuditLogin = "the audit log cannot be written; the login was not attempted"
)

var (
	// loginTimeout bounds a whole login, from starting the browser to reading
	// the session. Tests shorten it.
	loginTimeout = 60 * time.Second
	// loginFormWait bounds the wait for a login form to appear after the page
	// loaded: pages built by scripts add it after the load event. Tests
	// shorten it.
	loginFormWait = 5 * time.Second
	// loginPoll is the interval between two looks at the page.
	loginPoll = 100 * time.Millisecond
	// loginAllowLoopbackHTTP lets a login use an http://127.0.0.1:<port>
	// origin. Tests set it; nothing else does.
	loginAllowLoopbackHTTP = false

	errLoginTimeout = errors.New("login timed out")
)

// loginFailure is a failed login: a fixed message per class, never text from
// the page or the browser, and never the user name or the password.
type loginFailure struct {
	class  string
	status int
	msg    string
}

var (
	failNoBrowser       = loginFailure{"no_browser", http.StatusInternalServerError, "no Chromium-based browser was found; install Chrome, Edge or Chromium, or set " + BrowserEnv + " in the broker's environment"}
	failBrowser         = loginFailure{"browser_failed", http.StatusInternalServerError, "the browser failed"}
	failPageLoad        = loginFailure{"page_not_loaded", http.StatusBadGateway, "the login page could not be loaded"}
	failPageOrigin      = loginFailure{"page_origin", http.StatusBadGateway, "the login page is not on the allowed origin"}
	failNoForm          = loginFailure{"no_form", http.StatusBadGateway, "no login form was found on the login page"}
	failFormOrigin      = loginFailure{"form_origin", http.StatusBadGateway, "the login form posts to another origin"}
	failStillOnLogin    = loginFailure{"still_on_login_page", http.StatusBadGateway, "still on the login page after submitting: wrong credentials, a second factor or a captcha"}
	failLeftOrigin      = loginFailure{"left_origin", http.StatusBadGateway, "the site left the allowed origin after submitting"}
	failSessionPassword = loginFailure{"session_holds_password", http.StatusBadGateway, "the site keeps the password in its cookies or local storage, so the session is not handed over"}
	failCancelled       = loginFailure{"cancelled", http.StatusServiceUnavailable, "the login was stopped"}
)

func failTimeout() *loginFailure {
	return &loginFailure{"timeout", http.StatusGatewayTimeout, fmt.Sprintf("the login did not finish within %s", loginTimeout)}
}

func (b *Broker) runLogin(w http.ResponseWriter, r *http.Request) {
	body, readErr := readBody(w, r)
	var req LoginRequest
	decodeErr := readErr
	if decodeErr == nil {
		decodeErr = decodeBody(body, &req)
	}
	session, ok := b.sessionFor(r)
	rec := auditRecord{Session: session, Entry: req.Entry, Operation: opLogin, Outcome: outcomeDenied}
	if req.Entry != "" && !vault.ValidName(req.Entry) {
		rec.Entry, rec.InvalidEntry = "", true
	}
	refuse := func(status int, msg string) {
		_ = b.audit(rec) // the request is refused whether or not the line is written
		writeError(w, status, msg)
	}
	switch {
	case !ok:
		refuse(http.StatusUnauthorized, msgUnauthorized)
		return
	case decodeErr != nil:
		refuse(http.StatusBadRequest, msgLoginJSON)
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
	if err != nil || info.Kind != vault.KindWebLogin || !sameTarget(granted, info) {
		refuse(http.StatusForbidden, msgNotAvailable)
		return
	}
	origin, path := info.Metadata.AllowedOrigin, info.Metadata.LoginPath
	if path == "" {
		path = "/"
	}
	rec.Destination = origin + path
	if len(rec.Destination) > maxDestination {
		rec.Destination = rec.Destination[:maxDestination] // origins and paths are ASCII
	}
	if !loginOriginAllowed(origin) || info.Metadata.User == "" || !info.HasSecret {
		rec.Outcome = outcomeEntryInvalid
		refuse(http.StatusConflict, msgLoginEntry)
		return
	}

	// The login ends when the caller goes away, the broker closes or the
	// time limit passes.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(b.stopping, cancel)()

	// One login at a time: each one runs a browser.
	select {
	case b.loginSlot <- struct{}{}:
		defer func() { <-b.loginSlot }()
	case <-ctx.Done():
		rec.Outcome = outcomeError + ":" + failCancelled.class
		refuse(failCancelled.status, failCancelled.msg)
		return
	}

	started, auditFailed := false, false
	var state *StorageState
	var fail *loginFailure
	useErr := b.vault.Use(req.Entry, func(password []byte) error {
		if len(password) == 0 {
			return errUnusableSecret
		}
		// As for ssh and http: the started line is written before the
		// browser starts; without it nothing starts.
		rec.Outcome = outcomeStarted
		if err := b.audit(rec); err != nil {
			auditFailed = true
			return nil
		}
		started = true
		state, fail = browserLogin(ctx, b.dir, origin, path, info.Metadata.User, password, req.Show)
		return nil
	})
	switch {
	case auditFailed:
		writeError(w, http.StatusInternalServerError, msgAuditLogin)
	case started:
		rec.Outcome = outcomeOK
		if fail != nil {
			rec.Outcome = outcomeError + ":" + fail.class
		}
		if err := b.audit(rec); err != nil {
			log.Printf("engram vault broker: audit log write failed after a login: %v", err)
		}
		if fail != nil {
			writeError(w, fail.status, fail.msg)
			return
		}
		writeJSON(w, http.StatusOK, state)
	case errors.Is(useErr, errUnusableSecret):
		rec.Outcome = outcomeEntryInvalid
		refuse(http.StatusConflict, msgLoginEntry)
	case errors.Is(useErr, vault.ErrEntryNotFound):
		refuse(http.StatusForbidden, msgNotAvailable) // removed in the meantime
	default:
		rec.Outcome = outcomeError
		refuse(http.StatusInternalServerError, msgVaultRead)
	}
}

// loginOriginAllowed accepts an https origin, and http://127.0.0.1:<port>
// only when the tests allow it.
func loginOriginAllowed(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return u.Scheme == "https" || loginAllowLoopbackHTTP && u.Scheme == "http" && u.Hostname() == "127.0.0.1" && u.Port() != ""
}

// browserLogin runs one login in a browser of its own, with a throwaway
// profile in the vault directory, and returns the session. Whatever happens,
// the browser is closed or killed, waited for, and its profile removed
// before it returns.
func browserLogin(ctx context.Context, dir, origin, path, user string, password []byte, show bool) (*StorageState, *loginFailure) {
	exe, ok := browserPath()
	if !ok {
		return nil, &failNoBrowser
	}
	profile, err := os.MkdirTemp(dir, "login-") // owner-only, like the vault directory
	if err != nil {
		return nil, &failBrowser
	}
	defer removeProfile(profile)
	ctx, cancel := context.WithTimeoutCause(ctx, loginTimeout, errLoginTimeout)
	defer cancel()
	br, err := launchBrowser(exe, profile, show)
	if err != nil {
		return nil, &failBrowser
	}
	defer br.shutdown()

	type outcome struct {
		state *StorageState
		fail  *loginFailure
	}
	done := make(chan outcome, 1)
	go func() {
		s, f := loginFlow(ctx, br.cdp, origin, path, user, password)
		done <- outcome{s, f}
	}()
	var res outcome
	select {
	case res = <-done:
	case <-ctx.Done():
		br.kill() // unblocks a browser that stopped reading its pipe
		res = <-done
	}
	if res.fail != nil && res.fail.class == failBrowser.class && ctx.Err() != nil {
		if errors.Is(context.Cause(ctx), errLoginTimeout) {
			return nil, failTimeout()
		}
		return nil, &failCancelled
	}
	return res.state, res.fail
}

// The scripts the broker evaluates in the page. Each starts with a tag that
// names it. None returns page text to the broker beyond the state it needs:
// the document's readiness, origin and URL, and whether a password field is
// visible. The form scripts run in an isolated world, where the page's own
// scripts cannot replace the functions they call.
const (
	tagProbe    = "/*engram:probe*/"
	tagFindForm = "/*engram:find-form*/"
	tagField    = "/*engram:field*/"
	tagCheck    = "/*engram:check*/"
	tagSubmit   = "/*engram:submit*/"
	tagStorage  = "/*engram:storage*/"

	jsVisible = `const visible = (e) => {
  if (e.disabled || e.readOnly) return false;
  const r = e.getBoundingClientRect();
  if (r.width <= 0 || r.height <= 0) return false;
  const s = getComputedStyle(e);
  return s.visibility !== "hidden" && s.display !== "none";
};
const passwords = () => Array.from(document.querySelectorAll('input[type="password"]')).filter(visible);
`
	// jsActionOrigin is the origin the form posts to. getAttribute is
	// called through the prototype: an input named "action" or
	// "getAttribute" replaces those properties on the form.
	jsActionOrigin = `const actionOrigin = (form) => {
  try {
    const a = Element.prototype.getAttribute.call(form, "action");
    return new URL(a || location.href, document.baseURI).origin;
  } catch (err) {
    return "";
  }
};
`
	jsProbe = tagProbe + `(() => {
` + jsVisible + `return [document.readyState, location.origin, location.href, String(performance.timeOrigin), passwords().length > 0];
})()`
	jsFindForm = tagFindForm + `((origin) => {
` + jsVisible + jsActionOrigin + `if (location.origin !== origin) return "origin";
const pw = passwords()[0];
if (!pw || !pw.form) return "noform";
const form = pw.form;
const inputs = Array.from(document.querySelectorAll("input")).filter((e) => e.form === form);
const user = inputs.slice(0, inputs.indexOf(pw)).reverse().find((e) => (e.type === "text" || e.type === "email") && visible(e));
if (!user) return "noform";
if (actionOrigin(form) !== origin) return "formorigin";
globalThis.__engramLogin = { user: user, pw: pw, form: form };
return "ok";
})(%s)`
	jsField = tagField + `globalThis.__engramLogin.%s`
	jsCheck = tagCheck + `((origin, name) => {
if (location.origin !== origin) return "origin";
const f = globalThis.__engramLogin;
const e = f && f[name];
if (!e || !document.contains(e) || document.activeElement !== e) return "focus";
try { e.select(); } catch (err) { e.value = ""; }
return "ok";
})(%s, %s)`
	jsSubmit = tagSubmit + `((origin) => {
` + jsActionOrigin + `if (location.origin !== origin) return "origin";
const f = globalThis.__engramLogin;
if (!f || !document.contains(f.form)) return "noform";
if (actionOrigin(f.form) !== origin) return "formorigin";
HTMLFormElement.prototype.requestSubmit.call(f.form);
return "ok";
})(%s)`
	jsStorage = tagStorage + `(() => {
const out = [];
for (let i = 0; i < localStorage.length; i++) {
  const k = localStorage.key(i);
  out.push([k, localStorage.getItem(k)]);
}
return out;
})()`
)

// loginPage is the attached page of the login.
type loginPage struct {
	c       *cdpConn
	session string
	frame   string
}

func (p *loginPage) call(ctx context.Context, method string, params, result any) error {
	return p.c.call(ctx, method, p.session, params, result)
}

type remoteObject struct {
	Value    json.RawMessage `json:"value"`
	ObjectID string          `json:"objectId"`
}

var errScript = errors.New("a login script failed in the page")

// eval evaluates expr in the given isolated world, or in the page's own
// world when world is 0.
func (p *loginPage) eval(ctx context.Context, world int, expr string, byValue bool) (remoteObject, error) {
	params := map[string]any{"expression": expr, "returnByValue": byValue}
	if world != 0 {
		params["contextId"] = world
	}
	var reply struct {
		Result    remoteObject    `json:"result"`
		Exception json.RawMessage `json:"exceptionDetails"`
	}
	if err := p.call(ctx, "Runtime.evaluate", params, &reply); err != nil {
		return remoteObject{}, err
	}
	if len(reply.Exception) > 0 {
		return remoteObject{}, errScript
	}
	return reply.Result, nil
}

func (p *loginPage) evalValue(ctx context.Context, world int, expr string, out any) error {
	obj, err := p.eval(ctx, world, expr, true)
	if err != nil {
		return err
	}
	if json.Unmarshal(obj.Value, out) != nil {
		return errScript
	}
	return nil
}

// world creates an isolated world in the page's current document.
func (p *loginPage) world(ctx context.Context) (int, error) {
	var reply struct {
		ID int `json:"executionContextId"`
	}
	err := p.call(ctx, "Page.createIsolatedWorld", map[string]any{"frameId": p.frame, "worldName": "engram-vault-login"}, &reply)
	if err == nil && reply.ID == 0 {
		err = errScript
	}
	return reply.ID, err
}

type pageState struct {
	ready, origin, href, doc string
	password                 bool
}

func (p *loginPage) probe(ctx context.Context) (pageState, error) {
	var v []any
	if err := p.evalValue(ctx, 0, jsProbe, &v); err != nil {
		return pageState{}, err
	}
	if len(v) != 5 {
		return pageState{}, errScript
	}
	var st pageState
	var ok [5]bool
	st.ready, ok[0] = v[0].(string)
	st.origin, ok[1] = v[1].(string)
	st.href, ok[2] = v[2].(string)
	st.doc, ok[3] = v[3].(string)
	st.password, ok[4] = v[4].(bool)
	if slices.Contains(ok[:], false) {
		return pageState{}, errScript
	}
	return st, nil
}

// browserDown reports an error that ends the login: the browser is gone or
// the context ended. Other errors (a script failing while the page
// navigates) are worth another look.
func browserDown(ctx context.Context, err error) bool {
	return errors.Is(err, errBrowserGone) || ctx.Err() != nil
}

// sleep waits for loginPoll; it returns false when ctx ends first.
func sleep(ctx context.Context) bool {
	t := time.NewTimer(loginPoll)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// loginFlow drives the page: open the login page, check its origin, find
// the form, type the user and the password, submit, wait for the result and
// read the session. See docs/VAULT-DESIGN.md, "Web login".
func loginFlow(ctx context.Context, c *cdpConn, origin, path, user string, password []byte) (*StorageState, *loginFailure) {
	var target struct {
		TargetID string `json:"targetId"`
	}
	if err := c.call(ctx, "Target.createTarget", "", map[string]any{"url": "about:blank"}, &target); err != nil {
		return nil, &failBrowser
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.call(ctx, "Target.attachToTarget", "", map[string]any{"targetId": target.TargetID, "flatten": true}, &attached); err != nil {
		return nil, &failBrowser
	}
	p := &loginPage{c: c, session: attached.SessionID}
	// Focus emulation lets a headed window that is not in front take input.
	if err := p.call(ctx, "Page.bringToFront", nil, nil); err != nil {
		return nil, &failBrowser
	}
	if err := p.call(ctx, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true}, nil); err != nil {
		return nil, &failBrowser
	}
	var nav struct {
		FrameID   string `json:"frameId"`
		ErrorText string `json:"errorText"`
	}
	if err := p.call(ctx, "Page.navigate", map[string]any{"url": origin + path}, &nav); err != nil {
		return nil, &failBrowser
	}
	if nav.ErrorText != "" {
		return nil, &failPageLoad
	}
	p.frame = nav.FrameID

	// Wait for the document to load: poll, since one load event is not
	// reliable. A redirect to another origin is refused before anything is
	// typed.
	var before pageState
	for {
		st, err := p.probe(ctx)
		if err == nil && st.ready == "complete" && st.href != "about:blank" {
			before = st
			break
		}
		if err != nil && browserDown(ctx, err) || !sleep(ctx) {
			return nil, &failBrowser
		}
	}
	if before.origin != origin {
		return nil, &failPageOrigin
	}

	world, fail := p.findForm(ctx, origin)
	if fail != nil {
		return nil, fail
	}
	for _, field := range []struct {
		name string
		text []byte
	}{{"user", []byte(user)}, {"pw", password}} {
		obj, err := p.eval(ctx, world, fmt.Sprintf(jsField, field.name), false)
		if err != nil || obj.ObjectID == "" {
			return nil, failAfter(ctx, err, &failNoForm)
		}
		if err := p.call(ctx, "DOM.focus", map[string]any{"objectId": obj.ObjectID}, nil); err != nil {
			return nil, failAfter(ctx, err, &failNoForm)
		}
		var code string
		if err := p.evalValue(ctx, world, fmt.Sprintf(jsCheck, jsString(origin), jsString(field.name)), &code); err != nil {
			return nil, failAfter(ctx, err, &failNoForm)
		}
		if f := formCode(code); f != nil {
			return nil, f
		}
		if err := p.call(ctx, "Input.insertText", map[string]any{"text": string(field.text)}, nil); err != nil {
			return nil, &failBrowser
		}
	}
	var code string
	if err := p.evalValue(ctx, world, fmt.Sprintf(jsSubmit, jsString(origin)), &code); err != nil {
		return nil, failAfter(ctx, err, &failNoForm)
	}
	if f := formCode(code); f != nil {
		return nil, f
	}

	after, fail := p.waitAfterSubmit(ctx, origin, before)
	if fail != nil {
		return nil, fail
	}
	return p.readSession(ctx, origin, path, after.href, password)
}

// findForm waits up to loginFormWait for a login form and returns the
// isolated world that holds references to its fields.
func (p *loginPage) findForm(ctx context.Context, origin string) (int, *loginFailure) {
	deadline := time.Now().Add(loginFormWait)
	world := 0
	for {
		var err error
		if world == 0 {
			world, err = p.world(ctx)
		}
		var code string
		if err == nil {
			err = p.evalValue(ctx, world, fmt.Sprintf(jsFindForm, jsString(origin)), &code)
		}
		switch {
		case err != nil && browserDown(ctx, err):
			return 0, &failBrowser
		case err != nil:
			world = 0 // the document changed; look again in the new one
		case code == "ok":
			return world, nil
		case code != "noform":
			return 0, formCode(code)
		}
		if time.Now().After(deadline) {
			return 0, &failNoForm
		}
		if !sleep(ctx) {
			return 0, &failBrowser
		}
	}
}

// waitAfterSubmit polls until the page shows the result of the submission:
// a new document, or the same one without a visible password field, on the
// allowed origin.
func (p *loginPage) waitAfterSubmit(ctx context.Context, origin string, before pageState) (pageState, *loginFailure) {
	var last pageState
	for {
		if !sleep(ctx) {
			if last.password && last.origin == origin && errors.Is(context.Cause(ctx), errLoginTimeout) {
				return pageState{}, &failStillOnLogin
			}
			return pageState{}, &failBrowser
		}
		st, err := p.probe(ctx)
		if err != nil {
			if browserDown(ctx, err) {
				return pageState{}, &failBrowser
			}
			continue // the page is navigating
		}
		if st.ready != "complete" {
			continue
		}
		last = st
		switch {
		case st.origin != origin:
			return pageState{}, &failLeftOrigin
		case st.doc != before.doc && st.password:
			return pageState{}, &failStillOnLogin
		case st.doc != before.doc || !st.password:
			return st, nil
		}
	}
}

// readSession reads the cookies the browser would send to the allowed
// origin and that origin's localStorage, and refuses them if they hold the
// password.
func (p *loginPage) readSession(ctx context.Context, origin, path, href string, password []byte) (*StorageState, *loginFailure) {
	urls := []string{origin + "/"}
	for _, u := range []string{origin + path, href} {
		if !slices.Contains(urls, u) {
			urls = append(urls, u)
		}
	}
	var got struct {
		Cookies []struct {
			Name     string  `json:"name"`
			Value    string  `json:"value"`
			Domain   string  `json:"domain"`
			Path     string  `json:"path"`
			Expires  float64 `json:"expires"`
			HTTPOnly bool    `json:"httpOnly"`
			Secure   bool    `json:"secure"`
			SameSite string  `json:"sameSite"`
		} `json:"cookies"`
	}
	if err := p.call(ctx, "Network.getCookies", map[string]any{"urls": urls}, &got); err != nil {
		return nil, &failBrowser
	}
	world, err := p.world(ctx)
	if err != nil {
		return nil, &failBrowser
	}
	var items [][]string
	if err := p.evalValue(ctx, world, jsStorage, &items); err != nil {
		return nil, &failBrowser
	}

	u, _ := url.Parse(origin)
	host := strings.ToLower(u.Hostname())
	leaks := passwordForms(password)
	state := &StorageState{Cookies: []StorageCookie{}, Origins: []StorageOrigin{{Origin: origin, LocalStorage: []StorageItem{}}}}
	for _, c := range got.Cookies {
		d := strings.TrimPrefix(strings.ToLower(c.Domain), ".")
		if d != host && !strings.HasSuffix(host, "."+d) {
			continue
		}
		if holdsAny(leaks, c.Name, c.Value) {
			return nil, &failSessionPassword
		}
		sameSite := c.SameSite
		if sameSite == "" {
			sameSite = "Lax" // the browser's default for a cookie without SameSite
		}
		state.Cookies = append(state.Cookies, StorageCookie{Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path,
			Expires: c.Expires, HTTPOnly: c.HTTPOnly, Secure: c.Secure, SameSite: sameSite})
	}
	for _, it := range items {
		if len(it) != 2 {
			return nil, &failBrowser
		}
		if holdsAny(leaks, it[0], it[1]) {
			return nil, &failSessionPassword
		}
		state.Origins[0].LocalStorage = append(state.Origins[0].LocalStorage, StorageItem{Name: it[0], Value: it[1]})
	}
	return state, nil
}

// passwordForms are the forms in which a site commonly stores a value it
// was given: as typed, and percent-encoded.
func passwordForms(password []byte) []string {
	pw := string(password)
	out := []string{pw}
	for _, f := range []string{url.QueryEscape(pw), url.PathEscape(pw)} {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

func holdsAny(forms []string, values ...string) bool {
	for _, v := range values {
		for _, f := range forms {
			if strings.Contains(v, f) {
				return true
			}
		}
	}
	return false
}

// formCode maps the answer of a form script to its failure, nil for "ok".
func formCode(code string) *loginFailure {
	switch code {
	case "ok":
		return nil
	case "origin":
		return &failPageOrigin
	case "formorigin":
		return &failFormOrigin
	default:
		return &failNoForm
	}
}

// failAfter is the failure for an error in a step: the browser's, if it is
// down, else alt.
func failAfter(ctx context.Context, err error, alt *loginFailure) *loginFailure {
	if err != nil && browserDown(ctx, err) {
		return &failBrowser
	}
	return alt
}

// jsString is s as a JavaScript string literal.
func jsString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}
