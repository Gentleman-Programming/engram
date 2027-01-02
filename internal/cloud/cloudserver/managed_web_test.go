package cloudserver

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/dashboard"
)

type webStore struct {
	cloudauth.DashboardLoginStore
	c                    cloudstore.DashboardCredentials
	marker               bool
	prior                []cloudstore.Principal
	events               []cloudstore.AuthAuditEvent
	revoked              map[[32]byte]bool
	lookupErr, revokeErr error
}

func (s *webStore) DashboardSessionCredentials(ctx context.Context, id string, digest [32]byte, expires time.Time) (cloudstore.DashboardCredentials, error) {
	if s.lookupErr != nil {
		return cloudstore.DashboardCredentials{}, s.lookupErr
	}
	if s.revoked[digest] || !expires.After(time.Now()) {
		return cloudstore.DashboardCredentials{}, cloudstore.ErrDashboardCredentials
	}
	return s.DashboardCredentialsByID(ctx, id)
}
func (s *webStore) RevokeDashboardSession(ctx context.Context, digest [32]byte, expires time.Time, e cloudstore.AuthAuditEvent) error {
	if s.revokeErr != nil {
		return s.revokeErr
	}
	if s.revoked == nil {
		s.revoked = make(map[[32]byte]bool)
	}
	s.revoked[digest] = true
	return s.InsertAuthAuditEvent(ctx, e)
}

func (s *webStore) ListPrincipals(context.Context) ([]cloudstore.Principal, error) {
	return s.prior, nil
}
func (s *webStore) DashboardBootstrapped(context.Context) (bool, error) { return s.marker, nil }
func (s *webStore) InsertAuthAuditEvent(_ context.Context, e cloudstore.AuthAuditEvent) error {
	s.events = append(s.events, e)
	return nil
}
func (s *webStore) DashboardCredentialsByUsername(context.Context, string) (cloudstore.DashboardCredentials, error) {
	return s.c, nil
}
func (s *webStore) DashboardCredentialsByID(context.Context, string) (cloudstore.DashboardCredentials, error) {
	return s.c, nil
}
func (s *webStore) ConsumeDashboardTemporary(context.Context, string, int64, cloudstore.AuthAuditEvent) error {
	s.c.State = cloudstore.DashboardSetup
	s.c.Generation++
	return nil
}
func (s *webStore) ConsumeDashboardBackup(_ context.Context, _ string, _ int64, digest string, _ cloudstore.AuthAuditEvent) error {
	if digest != cloudauth.BackupCodeDigest("backup-code") {
		return cloudstore.ErrDashboardCredentials
	}
	return nil
}
func (s *webStore) FinishDashboardSetup(_ context.Context, id string, gen int64, v cloudstore.VerifiedDashboardCredentials, _ cloudstore.AuthAuditEvent) error {
	if id != s.c.PrincipalID || gen != s.c.Generation || len(v.BackupDigests) != 10 {
		return cloudstore.ErrDashboardCredentials
	}
	s.c.State = cloudstore.DashboardActive
	s.c.Generation++
	s.c.PasswordVerifier = v.PasswordVerifier
	return nil
}
func (s *webStore) BootstrapDashboard(_ context.Context, p cloudstore.CreateHumanUserParams, bind func(string) (cloudstore.VerifiedDashboardCredentials, error), _ cloudstore.AuthAuditEvent) (cloudstore.HumanUser, error) {
	v, err := bind("42")
	s.marker = err == nil && p.Username == "alice" && len(v.SealedSeed) > 0
	return cloudstore.HumanUser{}, err
}

func webServer(t *testing.T, db *webStore, secret string) *CloudServer {
	t.Helper()
	store := &dashboardPrincipalHTTPStore{managedDashboardPrincipalStore: newManagedDashboardPrincipalStore(dashboardStoredPrincipal("42", "admin", true))}
	resolver := resolvingAuth{principals: map[string]cloudauth.Principal{
		"device":       dashboardManagedPrincipal("42", "admin", true),
		"legacy-admin": legacyDashboardAdminAuditPrincipal(),
		"legacy-sync":  {Source: cloudauth.PrincipalSourceLegacyEnvSync},
	}}
	auth := dashboardAuthWithSecret(t, strings.Repeat(secret, 32), resolver)
	s := New(store, auth, 0,
		WithAdminIdentityStore(newAdminTestStore()),
		WithDashboardAdminToken("legacy-admin"),
		WithPrincipalProjectAuthorizer(&dashboardPrincipalGrantAuthorizer{grants: map[string][]string{"42": {"project-a"}}}),
		webOption(db),
	)
	s.dashboardScope = func(_ context.Context, projects []string) (dashboard.DashboardStore, error) {
		return store.scoped(projects), nil
	}
	return s
}

func webOption(db *webStore) Option {
	return WithManagedDashboard(db, []byte(strings.Repeat("k", 32)), "initial")
}

func webPost(t *testing.T, s *CloudServer, path, body string, c *http.Cookie, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", "https://example.com/dashboard/"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c != nil {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s: status=%d cache=%q", path, w.Code, w.Header().Get("Cache-Control"))
	}
	return w
}

func TestManagedLogout(t *testing.T) {
	db := &webStore{c: cloudstore.DashboardCredentials{PrincipalID: "42", Username: "alice", Role: "admin", Generation: 1, State: cloudstore.DashboardActive}}
	s, replica := webServer(t, db, "x"), webServer(t, db, "x")
	issue := func() *http.Cookie {
		w := httptest.NewRecorder()
		s.managed.issue(w, httptest.NewRequest("GET", "/dashboard", nil), webSession{DashboardBinding: cloudauth.DashboardBinding{PrincipalID: "42", Generation: 1}}, activeDomain, time.Hour)
		return w.Result().Cookies()[0]
	}
	active, other := issue(), issue()
	r := httptest.NewRequest("POST", "/dashboard/logout", nil)
	r.Header.Set("Origin", "https://other.invalid")
	r.AddCookie(active)
	denied := httptest.NewRecorder()
	s.Handler().ServeHTTP(denied, r)
	if denied.Code != 403 || len(db.events) != 0 {
		t.Fatal("cross-site logout")
	}
	assertDashboardPrincipalHTTPStatus(t, replica, active, "/dashboard", 200)
	w := webPost(t, s, "logout", "", active, 303)
	if w.Header().Get("Location") != "/dashboard/login" || w.Result().Cookies()[0].MaxAge >= 0 {
		t.Fatal("logout did not clear cookie and redirect")
	}
	for _, server := range []*CloudServer{s, replica} {
		assertDashboardPrincipalHTTPStatus(t, server, active, "/dashboard", 303)
		assertDashboardPrincipalHTTPStatus(t, server, other, "/dashboard", 200)
	}
	webPost(t, replica, "logout", "", active, 303)
	sealed, err := base64.RawURLEncoding.DecodeString(active.Value)
	if err != nil || !db.revoked[sha256.Sum256(sealed)] || len(db.events) != 1 {
		t.Fatal("expected one sealed-session revocation and one audit event")
	}
}

func TestManagedLogoutUnavailable(t *testing.T) {
	db := &webStore{c: cloudstore.DashboardCredentials{PrincipalID: "42", Username: "alice", Role: "admin", Generation: 1, State: cloudstore.DashboardActive}}
	s := webServer(t, db, "x")
	w := httptest.NewRecorder()
	s.managed.issue(w, httptest.NewRequest("GET", "/dashboard", nil), webSession{DashboardBinding: cloudauth.DashboardBinding{PrincipalID: "42", Generation: 1}}, activeDomain, time.Hour)
	active := w.Result().Cookies()[0]
	for _, failure := range []string{"lookup", "revoke"} {
		t.Run(failure, func(t *testing.T) {
			if failure == "lookup" {
				db.lookupErr = context.Canceled
				assertDashboardPrincipalHTTPStatus(t, s, active, "/dashboard", 303)
			} else {
				db.revokeErr = context.Canceled
			}
			defer func() { db.lookupErr, db.revokeErr = nil, nil }()
			result := webPost(t, s, "logout", "", active, 503)
			if result.Body.String() != "logout unavailable\n" || len(result.Result().Cookies()) != 0 || len(db.events) != 0 || len(db.revoked) != 0 {
				t.Fatal("failed logout must be retryable without recording success")
			}
		})
	}
	assertDashboardPrincipalHTTPStatus(t, s, active, "/dashboard", 200)
}

func TestManagedWebIsolation(t *testing.T) {
	db := &webStore{}
	s := webServer(t, db, "x")
	legacy := New(s.store, s.auth, 0, WithDashboardAdminToken("legacy-admin"))
	for _, token := range []string{"legacy-admin", "device"} {
		cookie := managedDashboardLogin(t, legacy, token, true)
		assertDashboardPrincipalHTTPStatus(t, s, cookie, "/dashboard", 303)
		webPost(t, s, "login", "token="+token, nil, 401)
	}
	for _, tc := range []struct {
		method, path, token string
		status              int
	}{
		{"GET", "/admin/users", "device", 404},
		{"GET", "/sync/pull?project=project-a", "legacy-sync", 401},
		{"POST", "/sync/push", "legacy-sync", 401},
		{"GET", "/sync/pull?project=project-a", "device", 200},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s: %d", tc.path, w.Code)
		}
	}
	for _, path := range []string{"login", "bootstrap"} {
		page := performDashboardRequest(s, "GET", "/dashboard/"+path, nil)
		if page.Code != 200 || !strings.Contains(page.Body.String(), `name="username"`) || page.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("missing managed %s page", path)
		}
	}
	webPost(t, s, "bootstrap?token=initial", "username=alice", nil, 401)
	bad := New(s.store, s.auth, 0, WithPrincipalProjectAuthorizer(s.principalProject), WithManagedDashboard(db, nil, "initial"))
	webPost(t, bad, "login", "token=legacy-admin", nil, 503)
	webPost(t, s, "login", strings.Repeat("a", 17000), nil, 413)
	r := httptest.NewRequest("POST", "/dashboard/bootstrap", nil)
	r.Header.Set("Origin", "https://other.invalid")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("cross-site: %d", w.Code)
	}
	if got := performDashboardRequest(New(nil, nil, 0, webOption(db)), "GET", "/dashboard", nil); got.Code != 503 {
		t.Fatalf("no signing key: %d", got.Code)
	}
}

func webFinishForm(t *testing.T, key string) string {
	t.Helper()
	seed, err := base32.StdEncoding.DecodeString(key)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha1.New, seed)
	mac.Write(binary.BigEndian.AppendUint64(nil, uint64(time.Now().Unix()/30)))
	h := mac.Sum(nil)
	code := (binary.BigEndian.Uint32(h[h[19]&15:]) & 0x7fffffff) % 1000000
	return fmt.Sprintf("password=new&code=%06d", code)
}

func TestManagedWebEnrollment(t *testing.T) {
	for _, flow := range []string{"bootstrap", "login"} {
		t.Run(flow, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				verifier, err := cloudauth.HashPassword("temp")
				if err != nil {
					t.Fatal(err)
				}
				db := &webStore{c: cloudstore.DashboardCredentials{PrincipalID: "42", Username: "alice", Role: "admin", Generation: 1, State: cloudstore.DashboardTemporary, PasswordVerifier: verifier}}
				s := webServer(t, db, "x")
				body := "username=alice&password=temp"
				if flow == "bootstrap" {
					body = "username=alice&token=initial"
					db.prior = []cloudstore.Principal{{Role: "admin", Enabled: false}}
					webPost(t, s, flow, body, nil, 401)
					db.prior = nil
				}
				w := webPost(t, s, flow, body, nil, 200)
				cookie := w.Result().Cookies()[0]
				match := regexp.MustCompile(`<code>([A-Z2-7]+)</code>`).FindStringSubmatch(w.Body.String())
				if len(match) != 2 || !strings.Contains(w.Body.String(), "data:image/png;base64,") || !cookie.HttpOnly || !cookie.Secure || cookie.MaxAge > 900 || strings.Contains(cookie.Value, match[1]) {
					t.Fatal("unsafe enrollment")
				}
				assertDashboardPrincipalHTTPStatus(t, s, cookie, "/dashboard", 303)
				rotated := webServer(t, db, "y")
				webPost(t, s, "setup", "password=new&code=invalid", cookie, 401)
				if flow == "login" {
					webPost(t, s, flow, body, nil, 401)
				}
				if flow == "bootstrap" {
					// A second enrollment after the first expires must use its own seed.
					time.Sleep(10 * time.Minute)
					w = webPost(t, s, flow, body, nil, 200)
					webPost(t, s, "setup", webFinishForm(t, match[1]), cookie, 401)
					cookie = w.Result().Cookies()[0]
					match = regexp.MustCompile(`<code>([A-Z2-7]+)</code>`).FindStringSubmatch(w.Body.String())
				}
				finish := webFinishForm(t, match[1])
				webPost(t, rotated, "setup", finish, cookie, 401)

				w = webPost(t, s, "setup", finish, cookie, 200)
				if strings.Count(w.Body.String(), "<code>") != 10 || w.Result().Cookies()[0].MaxAge >= 0 {
					t.Fatal("missing codes or setup cookie not cleared")
				}
				webPost(t, s, "setup", finish, cookie, 401)
				if flow == "bootstrap" {
					if !db.marker {
						t.Fatal("bootstrap not persisted")
					}
					webPost(t, s, flow, body, nil, 401)
					return
				}
				w = webPost(t, s, "login", "username=alice&password=new&code=backup-code", nil, 303)
				active := w.Result().Cookies()[0]
				assertDashboardPrincipalHTTPStatus(t, rotated, active, "/dashboard", 303)
				replica := webServer(t, db, "x")
				assertDashboardPrincipalHTTPBody(t, replica, active, "/dashboard/activity", false, "allowed observation", "private observation")
				webPost(t, s, "admin/users", "username=bob", active, 303)
				db.c.Role = "member"
				webPost(t, s, "admin/users", "username=mallory", active, 403)
				db.c.PrincipalID = "43"
				assertDashboardPrincipalHTTPStatus(t, s, active, "/dashboard", 303)
				db.c.PrincipalID = "42"
				db.c.Generation++
				assertDashboardPrincipalHTTPStatus(t, s, active, "/dashboard", 303)
				db.c.Generation--
				webPost(t, s, "logout", "", active, 303)
				if e := db.events[len(db.events)-1]; e.Action != "dashboard.logout" || e.ActorPrincipalID != "42" || e.Metadata["ip"] != "192.0.2.1" {
					t.Fatal("logout audit")
				}
			})
		})
	}
}
