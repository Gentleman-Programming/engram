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
	seed, err := base32.StdEncoding.DecodeString(capture(w, `<code>([A-Z2-7]+)</code>`))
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
	w = request("setup", fmt.Sprintf("password=new&code=%06d", code), w.Result().Cookies()[0], 200)
	backup := capture(w, `<li><code>([^<]+)</code>`)
	session := request("login", "username=alice&password=new&code="+backup, nil, 303).Result().Cookies()[0]
	admin, err := runtime.store.DashboardCredentialsByUsername(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	user := "admin/users/" + admin.PrincipalID
	token := capture(request(user+"/tokens", "name=device", session, 200), `<pre class="token-reveal">([^<]+)</pre>`)
	request(user+"/grants", "project=granted", session, 303)
	if err := runtime.store.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ENGRAM_CLOUD_BOOTSTRAP_TOKEN", "")
	runtime = start("")
	request("bootstrap", "", nil, 404)
	request(user, "", session, 200)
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
