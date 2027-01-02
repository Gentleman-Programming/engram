package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudserver"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

func TestCloudGroupRuntimeProjectAccess(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg := cloud.Config{DSN: openIsolatedCloudRuntimeSchema(t), AuthMode: cloud.AuthManaged, JWTSecret: strings.Repeat("j", 32), TokenPepper: strings.Repeat("p", 32), TOTPKey: []byte(strings.Repeat("k", 32))}
	cs, err := cloudstore.New(cfg)
	check(err)
	defer func() { _ = cs.Close() }()
	admin, err := cs.CreateHumanUser(ctx, cloudstore.CreateHumanUserParams{Username: "admin", DisplayName: "Administrator", Role: cloudstore.PrincipalRoleAdmin})
	check(err)
	user, err := cs.CreateHumanUser(ctx, cloudstore.CreateHumanUserParams{Username: "alice", DisplayName: "Alice", Role: cloudstore.PrincipalRoleMember})
	check(err)
	group, err := cs.CreateGroup(ctx, admin.PrincipalID, "Backend", "")
	check(err)
	check(cs.AddGroupMember(ctx, admin.PrincipalID, group, user.PrincipalID))
	check(cs.GrantGroupProject(ctx, admin.PrincipalID, group, "docs"))
	token, err := auth.GenerateManagedToken("test")
	check(err)
	handler := func(cfg cloud.Config) http.Handler {
		a, h, err := buildRuntimeAuthenticator(cfg, cs, nil, "", false)
		check(err)
		return cloudserver.New(cs, a, 0, cloudRuntimeServerOptions(cfg, cs, nil, a, h, cs)...).Handler()
	}
	hasher, err := auth.NewManagedTokenHasher([]byte(cfg.TokenPepper))
	check(err)
	hash, err := hasher.Hash(token.Raw)
	check(err)
	_, err = cs.CreatePrincipalToken(ctx, cloudstore.CreatePrincipalTokenParams{PrincipalID: user.PrincipalID, TokenPrefix: token.Prefix, TokenHash: hash})
	check(err)
	managed := handler(cfg)
	cfg.AuthMode = cloud.AuthLegacy
	legacy := handler(cfg)
	assertSync := func(h http.Handler, want int) {
		t.Helper()
		code, body := doBearerRequest(t, h, http.MethodGet, "/sync/pull?project=docs", token.Raw)
		if code != want {
			t.Fatalf("pull %d want %d: %s", code, want, body)
		}
		payload := `{"created_by":"alice","entries":[{"project":"docs","entity":"session","entity_key":"session-1","op":"upsert","payload":{"id":"session-1","directory":"/tmp/session-1"}}]}`
		req := httptest.NewRequest(http.MethodPost, "/sync/mutations/push", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+token.Raw)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("push %d want %d: %s", rec.Code, want, rec.Body.String())
		}
	}
	dashboard := cloudPrincipalProjectAuthorizer{store: cloudEffectiveGrantStore{store: cs}}
	principal := auth.Principal{ID: user.PrincipalID, Source: auth.PrincipalSourceManagedWeb, Enabled: true}
	projects, err := dashboard.EnrolledProjectsForPrincipal(ctx, principal)
	check(err)
	if len(projects) != 1 || projects[0] != "docs" {
		t.Fatalf("dashboard enrollment: %v", projects)
	}
	assertSync(legacy, http.StatusForbidden)
	assertSync(managed, http.StatusOK)
	check(cs.DeleteGroup(ctx, admin.PrincipalID, group))
	assertSync(managed, http.StatusForbidden)
	projects, err = dashboard.EnrolledProjectsForPrincipal(ctx, principal)
	check(err)
	if projects == nil || len(projects) != 0 {
		t.Fatalf("dashboard enrollment after group deletion: %#v", projects)
	}
	manifest, err := cs.ReadManifest(ctx, "docs")
	check(err)
	if len(manifest.Chunks) != 1 {
		t.Fatalf("chunks after group deletion: %d", len(manifest.Chunks))
	}
}
