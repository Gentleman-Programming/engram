package cloudserver

import (
	"errors"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

func TestDashboardTokensLegacy(t *testing.T) {
	s := webServer(t, &webStore{}, "x")
	legacy := New(s.store, s.auth, 0, WithDashboardAdminToken("legacy-admin"))
	cookie := managedDashboardLogin(t, legacy, "legacy-admin", true)
	home := performDashboardRequest(legacy, "GET", "/dashboard/", cookie)
	if home.Code != 200 || strings.Contains(home.Body.String(), `/dashboard/tokens`) {
		t.Fatalf("unexpected legacy navigation: %d", home.Code)
	}
	if got := performDashboardRequest(legacy, "POST", "/dashboard/tokens", cookie); got.Code != 405 {
		t.Fatalf("legacy issuance status = %d", got.Code)
	}
}

func TestDashboardTokens(t *testing.T) {
	t.Setenv("ENGRAM_TIMEZONE", "UTC")
	for _, role := range []string{"member", "admin"} {
		t.Run(role, func(t *testing.T) {
			db := &webStore{c: cloudstore.DashboardCredentials{PrincipalID: "42", Username: "alice", Role: role, State: cloudstore.DashboardActive, Generation: 1}}
			s := webServer(t, db, "x")
			h, err := cloudauth.NewManagedTokenHasher([]byte(strings.Repeat("p", 32)))
			if err != nil {
				t.Fatal(err)
			}
			s.managedHasher = h
			store := s.adminIdentity.(*adminTestStore)
			store.tokens = []cloudstore.PrincipalToken{{ID: "99", PrincipalID: "43", Name: "other device"}}
			w := httptest.NewRecorder()
			s.managed.issue(w, httptest.NewRequest("GET", "/dashboard", nil), webSession{DashboardBinding: cloudauth.DashboardBinding{PrincipalID: "42", Generation: 1}}, activeDomain, time.Hour)
			c := w.Result().Cookies()[0]
			home := performDashboardRequest(s, "GET", "/dashboard/", c)
			if home.Code != 200 || !strings.Contains(home.Body.String(), `href="/dashboard/tokens"`) {
				t.Errorf("missing managed link: %d", home.Code)
			}
			webPost(t, s, "tokens", "name=desktop", nil, 303)
			webPost(t, s, "tokens?name=desktop", "name=+", c, 400)
			webPost(t, s, "tokens/99/revoke", "principal_id=43", c, 404)
			if store.createTokenCalls != 0 || store.revokeTokenCalls != 0 || len(store.auditEvents) != 0 || store.tokens[0].RevokedAt != nil {
				t.Fatal("rejected mutation changed state")
			}
			store.auditErr = errors.New("audit unavailable")
			if strings.Contains(webPost(t, s, "tokens", "name=laptop", c, 500).Body.String(), "egc_live_") || len(store.tokens) != 1 {
				t.Fatal("failed issuance leaked or saved token")
			}
			store.auditErr = nil
			body := webPost(t, s, "tokens", "name=+laptop+&principal_id=43", c, 200).Body.String()
			reveal := regexp.MustCompile(`<pre class="token-reveal">(egc_live_[^<]+)</pre>`).FindStringSubmatch(body)
			if len(reveal) != 2 || strings.Count(body, reveal[1]) != 1 {
				t.Fatal("expected exactly one reveal")
			}
			if len(store.tokens) != 2 || store.tokens[1].PrincipalID != "42" || store.tokens[1].CreatedByPrincipalID != "42" || store.tokens[1].Name != "laptop" || len(store.auditEvents) != 1 || store.auditEvents[0].Action != "token.create" {
				t.Fatal("wrong owner or creation audit")
			}
			used := time.Date(2026, 1, 1, 12, 30, 0, 0, time.UTC)
			store.tokens[1].LastUsedAt = &used
			check := func(state string) {
				t.Helper()
				page := performDashboardRequest(s, "GET", "/dashboard/tokens", c)
				html := page.Body.String()
				if page.Code != 200 || strings.Contains(html, "other device") || strings.Contains(html, reveal[1]) {
					t.Fatalf("unsafe or failed listing: %d", page.Code)
				}
				for _, want := range []string{"laptop", state, "01 Jan 2026 12:30"} {
					if !strings.Contains(html, want) {
						t.Errorf("missing %q in listing", want)
					}
				}
				if strings.Contains(html, "/tok-42/revoke") != (state == "Active") {
					t.Errorf("incorrect revoke control for %s token", state)
				}
			}
			check("Active")
			revoked := webPost(t, s, "tokens/tok-42/revoke", "principal_id=43", c, 303)
			if revoked.Header().Get("Location") != "/dashboard/tokens" || store.tokens[1].RevokedAt == nil || len(store.auditEvents) != 2 || store.auditEvents[1].Metadata["id"] != "tok-42" || store.auditEvents[1].Action != "token.revoke" {
				t.Fatal("wrong revocation or audit")
			}
			check("Revoked")
			db.c.Generation++
			webPost(t, s, "tokens", "name=desktop", c, 303)
			if len(store.tokens) != 2 || len(store.auditEvents) != 2 {
				t.Fatal("stale session created a token")
			}
		})
	}
}
