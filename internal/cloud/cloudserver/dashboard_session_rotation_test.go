package cloudserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

// Like cloudRuntimeAuthenticator, use the real session codec with a separate resolver.
type dashboardTestAuth struct {
	*cloudauth.Service
	resolver principalResolver
}

func (a dashboardTestAuth) ResolveBearerToken(ctx context.Context, token string) (cloudauth.Principal, error) {
	return a.resolver.ResolveBearerToken(ctx, token)
}

func dashboardAuthWithSecret(t *testing.T, secret string, resolver principalResolver) dashboardTestAuth {
	t.Helper()
	svc, err := cloudauth.NewService(nil, secret)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetBearerToken("legacy-sync")
	svc.SetDashboardSessionTokens([]string{"legacy-admin"})
	svc.SetAllowedProjects([]string{"project-a"})
	return dashboardTestAuth{Service: svc, resolver: resolver}
}

func dashboardTestResolver(t *testing.T, principals map[string]cloudauth.Principal) dashboardTestAuth {
	t.Helper()
	return dashboardAuthWithSecret(t, strings.Repeat("x", 32), resolvingAuth{principals: principals})
}

func TestDashboardSessionRotation(t *testing.T) {
	store := newLoginAuditTestStore()
	store.hasActiveAdmin = true
	store.principals["42"] = dashboardStoredPrincipal("42", cloudstore.PrincipalRoleAdmin, true)
	resolver := resolvingAuth{principals: map[string]cloudauth.Principal{
		"managed":      dashboardManagedPrincipal("42", cloudstore.PrincipalRoleAdmin, true),
		"legacy-admin": legacyDashboardAdminAuditPrincipal(),
		"legacy-sync":  {ID: "legacy:sync", Kind: cloudauth.PrincipalKindLegacy, Role: cloudauth.RoleMember, Source: cloudauth.PrincipalSourceLegacyEnvSync, Enabled: true},
	}}
	server := func(secret string) *CloudServer {
		return New(store, dashboardAuthWithSecret(t, secret, resolver), 0, WithAdminIdentityStore(store), WithDashboardAdminToken("legacy-admin"))
	}
	secret := strings.Repeat("a", 32)
	issuer, replica, rotated := server(secret), server(secret), server(strings.Repeat("b", 32))
	for _, token := range []string{"managed", "legacy-admin", "legacy-sync"} {
		t.Run(token, func(t *testing.T) {
			cookie := managedDashboardLogin(t, issuer, token, true)
			event := lastAuditEvent(t, store)
			if event.Action != "dashboard.login" || event.Outcome != authAuditOutcomeSuccess || event.ActorSource != string(resolver.principals[token].Source) {
				t.Fatalf("unexpected audit: %+v", event)
			}
			if token == "legacy-admin" && event.Metadata["recovery"] != true {
				t.Error("resolved legacy admin login missing recovery tag")
			}
			assertNoSensitiveAuditMetadata(t, event)
			assertDashboardPrincipalHTTPStatus(t, replica, cookie, "/dashboard", http.StatusOK)
			assertDashboardPrincipalHTTPStatus(t, rotated, cookie, "/dashboard", http.StatusSeeOther)
			if token != "legacy-admin" {
				req := httptest.NewRequest(http.MethodGet, "/sync/pull?project=project-a", nil)
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				rotated.Handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("sync after rotation: %d", rec.Code)
				}
			}
		})
	}
}

type revokedDuringLogin struct{ calls int }

func (a *revokedDuringLogin) ResolveBearerToken(context.Context, string) (cloudauth.Principal, error) {
	a.calls++
	if a.calls == 1 {
		return dashboardManagedPrincipal("42", cloudstore.PrincipalRoleAdmin, true), nil
	}
	return cloudauth.Principal{}, cloudauth.ErrTokenRevoked
}

func TestDashboardSessionDeniedBeforeIssuance(t *testing.T) {
	for _, tt := range []struct {
		name string
		auth Authenticator
	}{
		{"no signer", resolvingAuth{principals: map[string]cloudauth.Principal{"egc_live_example": dashboardManagedPrincipal("42", cloudstore.PrincipalRoleAdmin, true)}}},
		{"revoked after validation", dashboardAuthWithSecret(t, strings.Repeat("x", 32), &revokedDuringLogin{})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newLoginAuditTestStore()
			srv := New(store, tt.auth, 0, WithAdminIdentityStore(store))
			rec := performDashboardLogin(t, srv, "egc_live_example")
			if rec.Code != http.StatusInternalServerError || rec.Header().Get("Set-Cookie") != "" {
				t.Errorf("expected 500 without session, got %d", rec.Code)
			}
			event := lastAuditEvent(t, store)
			if len(store.auditEvents) != 1 || event.Action != "dashboard.login" || event.Outcome != authAuditOutcomeDenied {
				t.Fatalf("unexpected audit: %+v", store.auditEvents)
			}
			assertNoSensitiveAuditMetadata(t, event)
		})
	}
}
