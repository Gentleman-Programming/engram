package main

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

func TestManagedCloudUpgrade(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	managedCloudEnv(t)
	t.Setenv("ENGRAM_DATABASE_URL", openIsolatedCloudRuntimeSchema(t))
	t.Setenv("ENGRAM_CLOUD_STARTUP_RECEIPT_DIR", "")
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const global, adminToken = "fixture-global-sync", "fixture-global-admin"
	legacy := func() {
		t.Setenv("ENGRAM_CLOUD_AUTH_MODE", "legacy")
		t.Setenv("ENGRAM_CLOUD_BOOTSTRAP_TOKEN", "")
		t.Setenv("ENGRAM_CLOUD_TOKEN", global)
		t.Setenv("ENGRAM_CLOUD_ADMIN", adminToken)
		t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "docs")
	}
	var runtime *defaultCloudRuntime
	defer func() {
		if runtime != nil {
			_ = runtime.store.Close()
		}
	}()
	start := func(wantError string) {
		t.Helper()
		if runtime != nil {
			check(runtime.store.Close())
			runtime = nil
		}
		rt, err := newCloudRuntime(ctx, cloud.ConfigFromEnv())
		if wantError != "" {
			if rt != nil || err == nil || err.Error() != wantError {
				t.Fatalf("startup: got %v, want %q", err, wantError)
			}
			return
		}
		check(err)
		runtime = rt.(*defaultCloudRuntime)
	}
	legacy()
	start("")
	admin, err := runtime.store.CreateHumanUser(ctx, cloudstore.CreateHumanUserParams{Username: "alice", DisplayName: "Alice", Role: cloudstore.PrincipalRoleAdmin})
	check(err)
	grant, err := runtime.store.CreateProjectGrant(ctx, cloudstore.CreateProjectGrantParams{PrincipalID: admin.PrincipalID, Project: "docs", GrantedByPrincipalID: admin.PrincipalID})
	check(err)
	device, err := auth.GenerateManagedToken("fixture")
	check(err)
	hasher, err := auth.NewManagedTokenHasher([]byte(cloud.ConfigFromEnv().TokenPepper))
	check(err)
	hash, err := hasher.Hash(device.Raw)
	check(err)
	_, err = runtime.store.CreatePrincipalToken(ctx, cloudstore.CreatePrincipalTokenParams{PrincipalID: admin.PrincipalID, TokenPrefix: device.Prefix, TokenHash: hash, Name: "laptop"})
	check(err)

	web := func(path, form string, session *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		method := http.MethodGet
		if form != "" {
			method = http.MethodPost
		}
		r := httptest.NewRequest(method, "https://example.test/dashboard/"+path, strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if session != nil {
			r.AddCookie(session)
		}
		w := httptest.NewRecorder()
		runtime.server.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d", method, path, w.Code, want)
		}
		return w
	}
	push := func(token, key string, want int) {
		t.Helper()
		payload := fmt.Sprintf(`{"entries":[{"project":"docs","entity":"session","entity_key":"%[1]s","op":"upsert","payload":{"id":"%[1]s","directory":"/tmp/docs"}}]}`, key)
		r := httptest.NewRequest(http.MethodPost, "/sync/mutations/push", strings.NewReader(payload))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		runtime.server.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("push %s: got %d want %d", key, w.Code, want)
		}
	}
	pull := func(token, path string, want int) string {
		t.Helper()
		got, body := doBearerRequest(t, runtime.server.Handler(), http.MethodGet, path, token)
		if got != want {
			t.Fatalf("pull %s: got %d want %d", path, got, want)
		}
		return body
	}
	verifyDevice := func(keys ...string) {
		t.Helper()
		grants, err := runtime.store.ListProjectGrants(ctx, admin.PrincipalID)
		check(err)
		if len(grants) != 1 || grants[0] != grant {
			t.Fatal("original project grant changed")
		}
		pull(device.Raw, "/sync/pull?project=other", 403)
		var result struct{ Mutations []cloudstore.StoredMutation }
		check(json.Unmarshal([]byte(pull(device.Raw, "/sync/mutations/pull", 200)), &result))
		if len(result.Mutations) != len(keys) {
			t.Fatalf("pulled %d mutations, want %d", len(result.Mutations), len(keys))
		}
		for i, m := range result.Mutations {
			var session struct{ ID string }
			check(json.Unmarshal(m.Payload, &session))
			if m.Project != "docs" || m.EntityKey != keys[i] || session.ID != keys[i] {
				t.Fatalf("mutation %d did not preserve session %s", i, keys[i])
			}
		}
	}
	push(device.Raw, "original", 200)
	check(os.Unsetenv("ENGRAM_CLOUD_AUTH_MODE"))
	for _, mode := range []string{"", "legacy"} {
		if mode != "" {
			legacy()
		}
		start("")
		web("login", "token="+adminToken, nil, 303)
		pull(global, "/sync/pull?project=docs", 200)
		verifyDevice("original")
	}
	managedCloudEnv(t)
	start("managed bootstrap unavailable: administrator already exists")
	legacy()
	start("")
	const temporary, password = "fixture-temporary", "fixture-replacement"
	verifier, err := auth.HashPassword(temporary)
	check(err)
	check(runtime.store.PrepareDashboardAdmin(ctx, admin.Username, verifier))
	managedCloudEnv(t)
	t.Setenv("ENGRAM_CLOUD_BOOTSTRAP_TOKEN", "")
	start("")
	web("bootstrap", "username=bob&token="+managedBootstrapToken, nil, 401)
	const login = "username=alice&password="
	page := web("login", login+temporary, nil, 200)
	web("login", login+temporary, nil, 401)
	setup := page.Result().Cookies()[0]
	web("activity", "", setup, 303)
	capture := func(page *httptest.ResponseRecorder, pattern string) string {
		t.Helper()
		match := regexp.MustCompile(pattern).FindStringSubmatch(page.Body.String())
		if len(match) != 2 {
			t.Fatal("missing setup credential")
		}
		return match[1]
	}
	seed, err := base32.StdEncoding.DecodeString(capture(page, `<code>([A-Z2-7]+)</code>`))
	check(err)
	code := func(step int64) string {
		mac := hmac.New(sha1.New, seed)
		mac.Write(binary.BigEndian.AppendUint64(nil, uint64(step)))
		h := mac.Sum(nil)
		return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(h[h[19]&15:])&0x7fffffff)%1000000)
	}
	if left := time.Until(time.Now().Truncate(30 * time.Second).Add(30 * time.Second)); left < time.Second {
		time.Sleep(left)
	}
	step := time.Now().Unix() / 30
	enrolled := web("setup", "password="+password+"&code="+code(step), setup, 200)
	backup := capture(enrolled, `<li><code>([^<]+)</code>`)
	web("login", login+password, nil, 401)
	session := web("login", login+password+"&code="+backup, nil, 303).Result().Cookies()[0]
	web("admin/users/"+admin.PrincipalID, "", session, 200)
	push(device.Raw, "rehearsal", 200)
	verifyDevice("original", "rehearsal")

	legacy()
	start("")
	web("login", "token="+adminToken, nil, 303)
	pull(global, "/sync/pull?project=docs", 200)
	verifyDevice("original", "rehearsal")
	managedCloudEnv(t)
	t.Setenv("ENGRAM_CLOUD_BOOTSTRAP_TOKEN", "")
	start("")
	authenticator, err := auth.NewDashboardAuthenticator(runtime.store, cloud.ConfigFromEnv().TOTPKey)
	check(err)
	// Enrollment consumes its step. Verify the next live TOTP before cutover.
	time.Sleep(time.Until(time.Unix((step+1)*30, 0)))
	proof, err := authenticator.Login(ctx, admin.Username, password, code(time.Now().Unix()/30), netip.Addr{})
	check(err)
	if proof.Active == nil || proof.Active.PrincipalID != admin.PrincipalID {
		t.Fatal("login did not bind the original administrator")
	}
	check(runtime.store.CommitDashboardMigration(ctx, proof.Active.PrincipalID, proof.Active.Generation))

	const downgrade = "dashboard enrollment completed: ENGRAM_CLOUD_AUTH_MODE=managed required"
	legacy()
	start(downgrade)
	check(os.Unsetenv("ENGRAM_CLOUD_AUTH_MODE"))
	start(downgrade)
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")
	t.Setenv("ENGRAM_CLOUD_ADMIN", "")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "1")
	start(downgrade)
	managedCloudEnv(t)
	t.Setenv("ENGRAM_CLOUD_BOOTSTRAP_TOKEN", "")
	start("")
	for _, token := range []string{global, adminToken} {
		web("login", "token="+token, nil, 401)
		pull(token, "/sync/pull?project=docs", 401)
		push(token, "denied", 401)
	}
	web("login", "token="+device.Raw, nil, 401)
	push(device.Raw, "committed", 200)
	verifyDevice("original", "rehearsal", "committed")
}
