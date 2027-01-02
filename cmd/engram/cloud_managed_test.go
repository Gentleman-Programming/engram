package main

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
)

const managedBootstrapToken = "0123456789abcdef0123456789abcdef"

func managedCloudEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ENGRAM_CLOUD_AUTH_MODE", "managed")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")
	t.Setenv("ENGRAM_CLOUD_ADMIN", "")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "")
	t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "")
	t.Setenv("ENGRAM_JWT_SECRET", strings.Repeat("j", 32))
	t.Setenv("ENGRAM_CLOUD_TOKEN_PEPPER", strings.Repeat("p", 32))
	t.Setenv("ENGRAM_CLOUD_TOTP_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	t.Setenv("ENGRAM_CLOUD_BOOTSTRAP_TOKEN", managedBootstrapToken)
}

func TestManagedCloudAuthConfig(t *testing.T) {
	managedCloudEnv(t)
	if err := validateCloudServeAuthConfig(); err != nil {
		t.Errorf("managed without global credentials: %v", err)
	}
	for _, tc := range []struct{ name, key, value string }{
		{"global allowlist", "ENGRAM_CLOUD_ALLOWED_PROJECTS", "not-granted"},
		{"nonblank empty list", "ENGRAM_CLOUD_ALLOWED_PROJECTS", ", "},
		{"weak bootstrap", "ENGRAM_CLOUD_BOOTSTRAP_TOKEN", "x"},
		{"short bootstrap", "ENGRAM_CLOUD_BOOTSTRAP_TOKEN", managedBootstrapToken[:31]},
		{"bootstrap as signing key", "ENGRAM_CLOUD_BOOTSTRAP_TOKEN", strings.Repeat("j", 32)},
		{"bootstrap as pepper", "ENGRAM_CLOUD_BOOTSTRAP_TOKEN", strings.Repeat("p", 32)},
		{"bootstrap as raw encryption key", "ENGRAM_CLOUD_BOOTSTRAP_TOKEN", strings.Repeat("k", 32)},
		{"bootstrap as encoded encryption key", "ENGRAM_CLOUD_BOOTSTRAP_TOKEN", os.Getenv("ENGRAM_CLOUD_TOTP_KEY")},
		{"sync token", "ENGRAM_CLOUD_TOKEN", "global"},
		{"admin token", "ENGRAM_CLOUD_ADMIN", "global"},
		{"insecure", "ENGRAM_CLOUD_INSECURE_NO_AUTH", "1"},
		{"missing signing key", "ENGRAM_JWT_SECRET", ""},
		{"short signing key", "ENGRAM_JWT_SECRET", "short"},
		{"development signing key", "ENGRAM_JWT_SECRET", cloud.DefaultJWTSecret},
		{"missing pepper", "ENGRAM_CLOUD_TOKEN_PEPPER", ""},
		{"short pepper", "ENGRAM_CLOUD_TOKEN_PEPPER", "short"},
		{"shared signing key", "ENGRAM_CLOUD_TOKEN_PEPPER", strings.Repeat("j", 32)},
		{"malformed encryption key", "ENGRAM_CLOUD_TOTP_KEY", strings.Repeat("!", 32)},
		{"short encryption key", "ENGRAM_CLOUD_TOTP_KEY", "YQ=="},
		{"shared raw encryption key", "ENGRAM_JWT_SECRET", strings.Repeat("k", 32)},
		{"shared encoded encryption key", "ENGRAM_CLOUD_TOKEN_PEPPER", os.Getenv("ENGRAM_CLOUD_TOTP_KEY")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			if err := validateCloudServeAuthConfig(); err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("want error naming %s, got %v", tc.key, err)
			}
		})
	}
}

func TestCloudServeAuthMode(t *testing.T) {
	managedCloudEnv(t)
	t.Setenv("ENGRAM_CLOUD_TOKEN", "global")
	t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "project")
	if err := os.Unsetenv("ENGRAM_CLOUD_AUTH_MODE"); err != nil {
		t.Fatal(err)
	}
	if err := validateCloudServeAuthConfig(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENGRAM_CLOUD_AUTH_MODE", "legacy")
	if err := validateCloudServeAuthConfig(); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"", " ", "unknown"} {
		t.Setenv("ENGRAM_CLOUD_AUTH_MODE", mode)
		if err := validateCloudServeAuthConfig(); err == nil || !strings.Contains(err.Error(), "ENGRAM_CLOUD_AUTH_MODE") {
			t.Errorf("mode %q: %v", mode, err)
		}
	}
}

func TestManagedCloudStartupAndRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	managedCloudEnv(t)
	t.Setenv("ENGRAM_DATABASE_URL", openIsolatedCloudRuntimeSchema(t))
	t.Setenv("ENGRAM_CLOUD_STARTUP_RECEIPT_DIR", "")
	start := func(wantError string) *defaultCloudRuntime {
		t.Helper()
		rt, err := newCloudRuntime(t.Context(), cloud.ConfigFromEnv())
		if wantError != "" {
			if rt != nil || err == nil || !strings.Contains(err.Error(), wantError) {
				t.Fatalf("expected startup rejection mentioning %s, got %v", wantError, err)
			}
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		runtime := rt.(*defaultCloudRuntime)
		t.Cleanup(func() { _ = runtime.store.Close() })
		return runtime
	}
	t.Setenv("ENGRAM_CLOUD_BOOTSTRAP_TOKEN", "")
	start("ENGRAM_CLOUD_BOOTSTRAP_TOKEN")
	t.Setenv("ENGRAM_CLOUD_BOOTSTRAP_TOKEN", managedBootstrapToken)
	runtime := start("")
	request := func(path, form string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		method := "GET"
		if form != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, "https://example.test/dashboard/"+path, strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		runtime.server.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d", method, path, w.Code, want)
		}
		return w
	}
	capture := func(w *httptest.ResponseRecorder, pattern string) string {
		t.Helper()
		m := regexp.MustCompile(pattern).FindStringSubmatch(w.Body.String())
		if len(m) != 2 {
			t.Fatal("missing credential in setup response")
		}
		return m[1]
	}

	request("login", "token="+managedBootstrapToken, nil, 401)
	w := request("bootstrap", "username=alice&token="+managedBootstrapToken, nil, 200)
	setup := func(page *httptest.ResponseRecorder, password string) (string, []string) {
		t.Helper()
		seedText := capture(page, `<code>([A-Z2-7]+)</code>`)
		seed, err := base32.StdEncoding.DecodeString(seedText)
		if err != nil {
			t.Fatal(err)
		}
		// The verifier only accepts the current step. Avoid straddling a boundary.
		if left := time.Until(time.Now().Truncate(30 * time.Second).Add(30 * time.Second)); left < time.Second {
			time.Sleep(left)
		}
		mac := hmac.New(sha1.New, seed)
		mac.Write(binary.BigEndian.AppendUint64(nil, uint64(time.Now().Unix()/30)))
		h := mac.Sum(nil)
		code := (binary.BigEndian.Uint32(h[h[19]&15:]) & 0x7fffffff) % 1000000
		form := fmt.Sprintf("password=%s&code=%06d", password, code)
		result := request("setup", form, page.Result().Cookies()[0], 200)
		matches := regexp.MustCompile(`<li><code>([^<]+)</code>`).FindAllStringSubmatch(result.Body.String(), -1)
		if len(matches) < 2 {
			t.Fatal("expected backup codes for login and recovery checks")
		}
		return seedText, []string{matches[0][1], matches[1][1]}
	}
	_, backup := setup(w, "new")
	login := "username=alice&password=new&code=" + backup[0]
	session := request("login", login, nil, 303).Result().Cookies()[0]
	if len(request("login", login, nil, 401).Result().Cookies()) != 0 {
		t.Fatal("replayed backup code issued a cookie")
	}
	admin, err := runtime.store.DashboardCredentialsByUsername(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	user := "admin/users/" + admin.PrincipalID
	token := capture(request(user+"/tokens", "name=device", session, 200), `<pre class="token-reveal">([^<]+)</pre>`)
	request(user+"/grants", "project=granted", session, 303)
	loggedOut := request("login", "username=alice&password=new&code="+backup[1], nil, 303).Result().Cookies()[0]
	request(user, "", loggedOut, 200)
	request("logout", "logout=1", loggedOut, 303)
	if err := runtime.store.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ENGRAM_CLOUD_BOOTSTRAP_TOKEN", "")
	runtime = start("")
	request("bootstrap", "", nil, 404)
	request(user, "", loggedOut, 303)
	request(user, "", session, 200)

	crossSite := httptest.NewRequest("POST", "https://example.test/dashboard/admin/groups", strings.NewReader("name=Editors"))
	crossSite.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	crossSite.Header.Set("Origin", "https://other.test")
	crossSite.AddCookie(session)
	denied := httptest.NewRecorder()
	runtime.server.Handler().ServeHTTP(denied, crossSite)
	groups, err := runtime.store.ListGroups(t.Context())
	if denied.Code != 403 || err != nil || len(groups) != 0 {
		t.Fatalf("cross-site group creation: status %d, groups %d, error %v", denied.Code, len(groups), err)
	}

	request("admin/users", "username=bob&display_name=Bob&role=member", session, 303)
	users, err := runtime.store.ListHumanUsers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var detail string
	for _, u := range users {
		if u.Username == "bob" {
			detail = "admin/users/" + u.PrincipalID
		}
	}
	if detail == "" {
		t.Fatal("missing member")
	}
	const reveal = `<pre class="token-reveal">([^<]+)</pre>`
	const memberLogin = "username=bob&password="
	reset := func(password string) (string, []string) {
		t.Helper()
		temporary := capture(request(detail+"/provisional", "issue=1", session, 200), reveal)
		return setup(request("login", memberLogin+temporary, nil, 200), password)
	}
	oldSeed, oldCodes := reset("first")
	previous := request("login", memberLogin+"first&code="+oldCodes[0], nil, 303).Result().Cookies()[0]
	request("activity", "", previous, 200)
	newSeed, newCodes := reset("second")
	if oldSeed == newSeed {
		t.Fatal("reset reused the old authenticator seed")
	}
	// Re-enrollment must not revive the old session or unused backup codes.
	request("activity", "", previous, 303)
	request("login", memberLogin+"second&code="+oldCodes[1], nil, 401)
	member := request("login", memberLogin+"second&code="+newCodes[0], nil, 303).Result().Cookies()[0]
	device := capture(request("tokens", "name=laptop", member, 200), reveal)
	request(detail+"/grants", "project=granted", session, 303)
	pull := func(want int) {
		t.Helper()
		if got, _ := doBearerRequest(t, runtime.server.Handler(), "GET", "/sync/pull?project=granted", device); got != want {
			t.Fatalf("member pull: got %d want %d", got, want)
		}
	}
	pull(200)
	request(detail+"/disable", "disable=1", session, 303)
	request("activity", "", member, 303)
	pull(401)
	if err := runtime.store.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ENGRAM_JWT_SECRET", strings.Repeat("r", 32))
	t.Setenv("ENGRAM_CLOUD_BOOTSTRAP_TOKEN", managedBootstrapToken)
	runtime = start("")
	request("bootstrap", "username=bob&token="+managedBootstrapToken, nil, 401)
	request(user, "", session, 303)
	for _, tc := range []struct {
		bearer, project string
		want            int
	}{{token, "granted", 200}, {token, "not-granted", 403}, {managedBootstrapToken, "granted", 401}} {
		if got, _ := doBearerRequest(t, runtime.server.Handler(), "GET", "/sync/pull?project="+tc.project, tc.bearer); got != tc.want {
			t.Errorf("pull %s: got %d want %d", tc.project, got, tc.want)
		}
	}
	if err := runtime.store.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENGRAM_CLOUD_AUTH_MODE", "legacy")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "global")
	start("managed")
	if err := os.Unsetenv("ENGRAM_CLOUD_AUTH_MODE"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "1")
	start("managed")
}
