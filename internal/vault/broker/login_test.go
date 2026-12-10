package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

const (
	webUser     = "qa-user-alpha"
	webPassword = "web-Pass-4711-secret"
)

func webLoginEntry(name, origin, path string) vault.Entry {
	return vault.Entry{Name: name, Kind: vault.KindWebLogin, Metadata: vault.Metadata{
		User: webUser, AllowedOrigin: origin, LoginPath: path,
	}, Secret: vault.NewSecret([]byte(webPassword))}
}

// newLoginEnv is a broker with the web-login "app" on the fake origin, a
// session "agent" granted the given entries, and its token.
func newLoginEnv(t *testing.T, entries ...string) (*testEnv, string) {
	t.Helper()
	e := newEnv(t)
	if err := e.vault.Put(webLoginEntry("app", fakeOrigin, "/login")); err != nil {
		t.Fatalf("seed: %v", err)
	}
	token := e.session(t, "agent")
	for _, name := range entries {
		e.grant(t, "agent", name)
	}
	return e, token
}

func (e *testEnv) login(t *testing.T, token, entry string, show bool) response {
	t.Helper()
	raw, err := json.Marshal(LoginRequest{Entry: entry, Show: show})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return e.do(t, "POST", "/v1/login", raw, bearer(token))
}

// assertNoCredentials fails if the user name or the password appears in
// the reply or the audit log.
func assertNoCredentials(t *testing.T, e *testEnv, r response) {
	t.Helper()
	audit, _ := readAudit(t, e.dir)
	var headers strings.Builder
	_ = r.header.Write(&headers)
	for _, s := range []string{webUser, webPassword} {
		if strings.Contains(r.body, s) || strings.Contains(headers.String(), s) {
			t.Fatalf("the reply contains a credential: %q", r.body)
		}
		if strings.Contains(audit, s) {
			t.Fatalf("the audit log contains a credential")
		}
	}
}

// lastAudit returns the last n audit lines without their time.
func lastAudit(t *testing.T, dir string, n int) []auditLine {
	t.Helper()
	_, lines := readAudit(t, dir)
	if len(lines) < n {
		t.Fatalf("audit log has %d lines, want at least %d", len(lines), n)
	}
	out := slices.Clone(lines[len(lines)-n:])
	for i := range out {
		out[i].Time = ""
	}
	return out
}

func TestLoginHandsBackTheSessionOnly(t *testing.T) {
	e, token := newLoginEnv(t, "app")
	run := fakeBrowser(t, "ok")

	r := e.login(t, token, "app", false)

	if r.status != http.StatusOK || r.header.Get("Content-Type") != "application/json" {
		t.Fatalf("login: %d %s", r.status, r.body)
	}
	var state StorageState
	dec := json.NewDecoder(strings.NewReader(r.body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&state); err != nil {
		t.Fatalf("the reply is not a storage state: %v\n%s", err, r.body)
	}
	want := StorageState{
		Cookies: []StorageCookie{
			{Name: "sid", Value: "session-1", Domain: "app.example.test", Path: "/", Expires: -1, HTTPOnly: true, Secure: true, SameSite: "Lax"},
			{Name: "pref", Value: "dark", Domain: ".example.test", Path: "/", Expires: 1893456000.5, Secure: true, SameSite: "Lax"},
		},
		Origins: []StorageOrigin{{Origin: fakeOrigin, LocalStorage: []StorageItem{{Name: "app-token", Value: "tok-1"}}}},
	}
	gotJSON, _ := json.Marshal(state)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("storage state = %s\nwant            %s", gotJSON, wantJSON)
	}
	if typed := run.typed(t); !slices.Equal(typed, []string{webUser, webPassword}) {
		t.Fatalf("the browser was given %d texts, want the user then the password", len(typed))
	}
	want2 := []auditLine{
		{Session: "agent", Entry: "app", Operation: "login", Destination: fakeOrigin + "/login", Outcome: "started"},
		{Session: "agent", Entry: "app", Operation: "login", Destination: fakeOrigin + "/login", Outcome: "ok"},
	}
	if got := lastAudit(t, e.dir, 2); !slices.Equal(got, want2) {
		t.Fatalf("audit = %+v", got)
	}
	assertNoCredentials(t, e, r)
	run.assertCleanedUp(t, e.dir)
}

func TestLoginLaunchesTheBrowserOverAPrivatePipe(t *testing.T) {
	e, token := newLoginEnv(t, "app")
	for _, show := range []bool{false, true} {
		run := fakeBrowser(t, "ok")
		if r := e.login(t, token, "app", show); r.status != http.StatusOK {
			t.Fatalf("show=%v: %d %s", show, r.status, r.body)
		}
		args := run.args(t)
		for _, want := range []string{"--remote-debugging-pipe", "--no-first-run", "--no-default-browser-check", "--disable-extensions",
			"--disable-sync", "--disable-background-networking", "--disable-component-update", "--no-pings"} {
			if !slices.Contains(args, want) {
				t.Errorf("show=%v: %s not passed: %q", show, want, args)
			}
		}
		if slices.Contains(args, "--headless=new") == show {
			t.Errorf("show=%v: headless flag wrong: %q", show, args)
		}
		pipes := 0
		profile := ""
		for _, a := range args {
			if strings.HasPrefix(a, "--remote-debugging-port") || strings.HasPrefix(a, "--remote-debugging-address") {
				t.Errorf("a debugging port was opened: %q", a)
			}
			if strings.HasPrefix(a, "--remote-debugging-io-pipes=") {
				pipes++
			}
			if d, ok := strings.CutPrefix(a, "--user-data-dir="); ok {
				profile = d
			}
		}
		if wantPipes := map[bool]int{true: 1, false: 0}[runtime.GOOS == "windows"]; pipes != wantPipes {
			t.Errorf("--remote-debugging-io-pipes given %d times on %s", pipes, runtime.GOOS)
		}
		if filepath.Dir(profile) != e.dir || !strings.HasPrefix(filepath.Base(profile), "login-") {
			t.Errorf("profile %q is not a fresh directory in the vault directory", profile)
		}
		if args[len(args)-1] != "about:blank" {
			t.Errorf("last argument = %q", args[len(args)-1])
		}
		run.assertCleanedUp(t, e.dir)
	}
}

func TestLoginFailuresAreFixedMessages(t *testing.T) {
	setDuration(t, &loginFormWait, 300*time.Millisecond)
	cases := []struct {
		scenario string
		status   int
		msg      string
		outcome  string
		typed    int
	}{
		{"exit", http.StatusInternalServerError, "the browser failed", "error:browser_failed", 0},
		{"other-origin", http.StatusBadGateway, "the login page is not on the allowed origin", "error:page_origin", 0},
		{"no-form", http.StatusBadGateway, "no login form was found on the login page", "error:no_form", 0},
		{"form-origin", http.StatusBadGateway, "the login form posts to another origin", "error:form_origin", 0},
		{"still-password", http.StatusBadGateway, "still on the login page after submitting: wrong credentials, a second factor or a captcha", "error:still_on_login_page", 2},
		{"left-origin", http.StatusBadGateway, "the site left the allowed origin after submitting", "error:left_origin", 2},
		{"cookie-password", http.StatusBadGateway, "the site keeps the password in its cookies or local storage, so the session is not handed over", "error:session_holds_password", 2},
		{"storage-password", http.StatusBadGateway, "the site keeps the password in its cookies or local storage, so the session is not handed over", "error:session_holds_password", 2},
	}
	for _, tc := range cases {
		t.Run(tc.scenario, func(t *testing.T) {
			e, token := newLoginEnv(t, "app")
			run := fakeBrowser(t, tc.scenario)
			r := e.login(t, token, "app", false)
			want, _ := json.Marshal(ErrorResponse{Error: tc.msg})
			if r.status != tc.status || r.body != string(want)+"\n" {
				t.Fatalf("%d %s, want %d %s", r.status, r.body, tc.status, want)
			}
			if got := lastAudit(t, e.dir, 2); got[0].Outcome != "started" || got[1].Outcome != tc.outcome || got[1].Destination != fakeOrigin+"/login" {
				t.Fatalf("audit = %+v", got)
			}
			if n := len(run.typed(t)); n != tc.typed {
				t.Fatalf("the browser was given %d texts, want %d", n, tc.typed)
			}
			assertNoCredentials(t, e, r)
			run.assertCleanedUp(t, e.dir)
		})
	}
}

func TestLoginTimeoutKillsTheBrowser(t *testing.T) {
	setDuration(t, &loginTimeout, time.Second)
	e, token := newLoginEnv(t, "app")
	run := fakeBrowser(t, "hang")
	start := time.Now()
	r := e.login(t, token, "app", false)
	if r.status != http.StatusGatewayTimeout || r.body != `{"error":"the login did not finish within 1s"}`+"\n" {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the timed-out login took %s", took)
	}
	if got := lastAudit(t, e.dir, 1); got[0].Outcome != "error:timeout" {
		t.Fatalf("audit = %+v", got)
	}
	assertNoCredentials(t, e, r)
	run.assertCleanedUp(t, e.dir)
}

// Neither a caller that goes away nor a broker that stops leaves the
// browser or its profile behind.
func TestLoginEndsWithTheCallerAndTheBroker(t *testing.T) {
	e, token := newLoginEnv(t, "app")
	run := fakeBrowser(t, "hang")

	// send starts a login and does not wait for it; its error, if any, is
	// expected: the caller or the broker goes away.
	send := func(ctx context.Context) chan struct{} {
		raw, _ := json.Marshal(LoginRequest{Entry: "app"})
		req, _ := http.NewRequestWithContext(ctx, "POST", "http://vault/v1/login", strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+token)
		done := make(chan struct{})
		go func() {
			defer close(done)
			if resp, err := e.client.Do(req); err == nil {
				resp.Body.Close()
			}
		}()
		return done
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := send(ctx)
	<-run.start
	cancel()
	<-done
	waitFor(t, func() bool {
		lines := lastAudit(t, e.dir, 1)
		return lines[0].Outcome == "error:cancelled"
	})
	run.assertCleanedUp(t, e.dir)

	done = send(context.Background())
	<-run.start
	if err := e.broker.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	run.assertCleanedUp(t, e.dir)
	<-done
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLoginWithoutABrowser(t *testing.T) {
	e, token := newLoginEnv(t, "app")
	old := browserPath
	browserPath = func() (string, bool) { return "", false }
	t.Cleanup(func() { browserPath = old })
	r := e.login(t, token, "app", false)
	want := `{"error":"no Chromium-based browser was found; install Chrome, Edge or Chromium, or set ENGRAM_VAULT_BROWSER in the broker's environment"}` + "\n"
	if r.status != http.StatusInternalServerError || r.body != want {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if got := lastAudit(t, e.dir, 1); got[0].Outcome != "error:no_browser" {
		t.Fatalf("audit = %+v", got)
	}
	if left, _ := filepath.Glob(filepath.Join(e.dir, "login-*")); len(left) > 0 {
		t.Fatalf("profile left behind: %v", left)
	}
}

func TestFindBrowserPrefersTheEnvironment(t *testing.T) {
	exe, _ := os.Executable()
	t.Setenv(BrowserEnv, exe)
	if got, ok := findBrowser(); !ok || got != exe {
		t.Fatalf("findBrowser = %q %v, want %q", got, ok, exe)
	}
	t.Setenv(BrowserEnv, filepath.Join(t.TempDir(), "no-such-browser"))
	if got, ok := findBrowser(); ok {
		t.Fatalf("a missing %s was accepted: %q", BrowserEnv, got)
	}
}

// An agent must not learn which entries exist or what kind they are: the
// login route refuses exactly as the ssh and http routes do.
func TestLoginRefusalsAreIdenticalToTheOtherRoutes(t *testing.T) {
	e, token := newLoginEnv(t, "app", "vps", "api")
	if err := e.vault.Put(webLoginEntry("other", fakeOrigin, "")); err != nil {
		t.Fatalf("seed: %v", err)
	}
	run := fakeBrowser(t, "ok")
	raw := func(path string, body any) string {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", "http://vault"+path, strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		defer resp.Body.Close()
		var sb strings.Builder
		resp.Header.Del("Date")
		_ = resp.Header.Write(&sb)
		var buf [512]byte
		n, _ := resp.Body.Read(buf[:])
		return fmt.Sprintf("%d\n%s\n%s", resp.StatusCode, sb.String(), buf[:n])
	}
	ungranted := raw("/v1/login", LoginRequest{Entry: "other"})
	for name, entry := range map[string]string{"ssh-target granted": "vps", "http-credential granted": "api", "missing": "no-such-entry", "invalid name": "../x"} {
		if got := raw("/v1/login", LoginRequest{Entry: entry}); got != ungranted {
			t.Errorf("/v1/login %s differs from ungranted:\n%s\nvs\n%s", name, got, ungranted)
		}
	}
	if !strings.HasPrefix(ungranted, "403\n") || !strings.HasSuffix(ungranted, notAvailable) {
		t.Fatalf("ungranted = %q", ungranted)
	}
	if got := raw("/v1/http", HTTPRequest{Entry: "app", Method: "GET", URL: "https://app.example.test/"}); got != ungranted {
		t.Errorf("/v1/http with a granted web-login differs:\n%s\nvs\n%s", got, ungranted)
	}
	if got := raw("/v1/ssh", SSHRequest{Entry: "app", Command: "id"}); got != ungranted {
		t.Errorf("/v1/ssh with a granted web-login differs:\n%s\nvs\n%s", got, ungranted)
	}
	if got := raw("/v1/http", HTTPRequest{Entry: "vps-port", Method: "GET", URL: "https://api.example.test/"}); got != ungranted {
		t.Errorf("/v1/http ungranted differs:\n%s\nvs\n%s", got, ungranted)
	}
	run.assertNotStarted(t)
	_, lines := readAudit(t, e.dir)
	for _, want := range []auditLine{
		{Session: "agent", Entry: "other", Operation: "login", Outcome: "denied"},
		{Session: "agent", Entry: "vps", Operation: "login", Outcome: "denied"},
		{Session: "agent", BadEntry: true, Operation: "login", Outcome: "denied"},
	} {
		found := false
		for _, l := range lines {
			l.Time = ""
			found = found || l == want
		}
		if !found {
			t.Errorf("no audit line %+v", want)
		}
	}
}

func TestLoginGrantEndsWhenTheTargetChanges(t *testing.T) {
	for name, change := range map[string]vault.Entry{
		"login path": webLoginEntry("app", fakeOrigin, "/admin/login"),
		"no path":    webLoginEntry("app", fakeOrigin, ""),
		"origin":     webLoginEntry("app", "https://other.example.test", "/login"),
	} {
		t.Run(name, func(t *testing.T) {
			e, token := newLoginEnv(t, "app")
			run := fakeBrowser(t, "ok")
			if err := e.vault.Put(change); err != nil {
				t.Fatalf("put: %v", err)
			}
			if r := e.login(t, token, "app", false); r.status != http.StatusForbidden || r.body != notAvailable {
				t.Fatalf("after the %s changed: %d %s", name, r.status, r.body)
			}
			run.assertNotStarted(t)
		})
	}
}

func TestLoginUnwritableAuditLogStartsNothing(t *testing.T) {
	e, token := newLoginEnv(t, "app")
	run := fakeBrowser(t, "ok")
	blockAudit(t, e.dir)
	r := e.login(t, token, "app", false)
	if r.status != http.StatusInternalServerError || r.body != `{"error":"the audit log cannot be written; the login was not attempted"}`+"\n" {
		t.Fatalf("unwritable audit: %d %s", r.status, r.body)
	}
	run.assertNotStarted(t)
}

func TestLoginNeedsAnHTTPSOrigin(t *testing.T) {
	e, token := newLoginEnv(t)
	if err := e.vault.Put(webLoginEntry("local", "http://127.0.0.1:8080", "")); err != nil {
		t.Fatalf("seed: %v", err)
	}
	e.grant(t, "agent", "local")
	run := fakeBrowser(t, "ok")
	r := e.login(t, token, "local", false)
	want := `{"error":"this web-login cannot be used: a login needs an https:// allowed origin; store the entry again with one"}` + "\n"
	if r.status != http.StatusConflict || r.body != want {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if got := lastAudit(t, e.dir, 1); got[0].Outcome != "entry_invalid" || got[0].Destination != "http://127.0.0.1:8080/" {
		t.Fatalf("audit = %+v", got)
	}
	run.assertNotStarted(t)
}

func TestLoginNeedsTokenAndJSON(t *testing.T) {
	e, token := newLoginEnv(t, "app")
	run := fakeBrowser(t, "ok")
	if r := e.do(t, "POST", "/v1/login", []byte(`{"entry":"app"}`), nil); r.status != http.StatusUnauthorized {
		t.Fatalf("no token: %d %s", r.status, r.body)
	}
	for _, body := range []string{`{"entry":"app","extra":1}`, `not json`, `{"entry":"app","show":"yes"}`} {
		r := e.do(t, "POST", "/v1/login", []byte(body), bearer(token))
		if r.status != http.StatusBadRequest || r.body != `{"error":"the request must be JSON: {\"entry\": \"...\", \"show\": false}"}`+"\n" {
			t.Fatalf("%s: %d %s", body, r.status, r.body)
		}
	}
	run.assertNotStarted(t)
}
