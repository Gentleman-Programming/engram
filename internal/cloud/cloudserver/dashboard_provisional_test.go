package cloudserver

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

type provisionalStore struct {
	*adminTestStore
	calls        int
	id, verifier string
	adminOnly    bool
	audit        cloudstore.AuthAuditEvent
}

func (s *provisionalStore) SetDashboardTemporaryPassword(_ context.Context, id, verifier string, adminOnly bool, audit cloudstore.AuthAuditEvent) error {
	s.calls++
	if s.auditErr != nil {
		return s.auditErr
	}
	s.id, s.verifier, s.adminOnly, s.audit = id, verifier, adminOnly, audit
	return nil
}

func provisionalServer(t *testing.T) (*CloudServer, *webStore, *provisionalStore, *http.Cookie) {
	t.Helper()
	hash, err := cloudauth.HashPassword("admin-password")
	if err != nil {
		t.Fatal(err)
	}
	db := &webStore{c: cloudstore.DashboardCredentials{PrincipalID: "42", Username: "alice", Role: "admin", Generation: 1, State: cloudstore.DashboardActive, PasswordVerifier: hash}}
	s := webServer(t, db, "x")
	store := &provisionalStore{adminTestStore: newAdminTestStore()}
	store.users = []cloudstore.HumanUser{{PrincipalID: "42", Username: "alice", Enabled: true}, {PrincipalID: "43", Username: "bob", Enabled: true}, {PrincipalID: "44", Username: "disabled"}}
	s.adminIdentity = store
	w := webPost(t, s, "login", "username=alice&password=admin-password&code=backup-code", nil, 303)
	return s, db, store, w.Result().Cookies()[0]
}

func TestDashboardProvisionalAccess(t *testing.T) {
	s, db, store, cookie := provisionalServer(t)
	const detail = "/dashboard/admin/users/43"
	page := performDashboardRequest(s, "GET", detail, cookie)
	if page.Code != 200 || !strings.Contains(page.Body.String(), `method="post" action="`+detail+`/provisional"`) {
		t.Fatal("missing provisional form")
	}
	var password string
	for i := 1; i <= 2; i++ {
		w := webPost(t, s, "admin/users/43/provisional", "principal_id=42&password=chosen", cookie, 200)
		match := regexp.MustCompile(`<pre class="token-reveal">([A-Z2-7]{26,})</pre>`).FindStringSubmatch(w.Body.String())
		if len(match) != 2 || match[1] == password || strings.Count(w.Body.String(), match[1]) != 1 || dashboardRedirect(w) != "" || strings.Contains(fmt.Sprint(w.Header()), match[1]) {
			t.Fatal("expected a fresh password only in the response body")
		}
		password = match[1]
		a := store.audit
		if store.calls != i || store.id != "43" || store.adminOnly || !cloudauth.VerifyPassword(password, store.verifier) || strings.Contains(w.Body.String(), store.verifier) || a.ActorPrincipalID != "42" || a.ActorSource != string(cloudauth.PrincipalSourceManagedWeb) || a.Action != "recovery.issue" || a.TargetPrincipalID != "43" || a.Outcome != "success" || len(a.Metadata) != 1 || a.Metadata["ip"] != "192.0.2.1" {
			t.Fatal("incorrect provisional password or audit")
		}
		page = performDashboardRequest(s, "GET", detail, cookie)
		if page.Code != 200 || strings.Contains(page.Body.String(), password) || strings.Contains(page.Body.String(), store.verifier) {
			t.Fatal("credential redisplayed")
		}
	}
	db.c = cloudstore.DashboardCredentials{PrincipalID: "43", Username: "bob", Role: "member", Generation: 1, State: cloudstore.DashboardTemporary, PasswordVerifier: store.verifier}
	form := "username=bob&password=" + password
	setup := webPost(t, s, "login", form, nil, 200).Result().Cookies()[0]
	assertDashboardPrincipalHTTPStatus(t, s, setup, "/dashboard", 303)
	webPost(t, s, "login", form, nil, 401)
}

func TestDashboardProvisionalRestrictions(t *testing.T) {
	s, db, store, cookie := provisionalServer(t)
	const path = "admin/users/43/provisional"
	for _, tc := range []struct {
		id     string
		status int
	}{{"42", 403}, {"44", 409}, {"45", 404}} {
		page := performDashboardRequest(s, "GET", "/dashboard/admin/users/"+tc.id, cookie)
		if strings.Contains(page.Body.String(), "/provisional") {
			t.Error("unexpected provisional form")
		}
		webPost(t, s, "admin/users/"+tc.id+"/provisional", "", cookie, tc.status)
	}
	webPost(t, s, path, "", nil, 303)
	legacy, _, device := dashboardAdminUsersTestServer(t)
	webPost(t, s, path, "", device, 303)
	if w := performDashboardForm(legacy, "POST", "/dashboard/"+path, "", device, false); w.Code < 400 {
		t.Error("legacy accepted provisional access")
	}
	db.c.Role = "member"
	webPost(t, s, path, "", cookie, 403)
	if store.calls != 0 {
		t.Fatal("unauthorized write")
	}
	db.c.Role = "admin"
	store.auditErr = cloudstore.ErrAuthAuditInsertFailed
	w := webPost(t, s, path, "", cookie, 500)
	if store.calls != 1 || store.verifier != "" || w.Body.String() != "could not issue temporary password\n" {
		t.Fatal("failed issuance did not fail closed")
	}
}
