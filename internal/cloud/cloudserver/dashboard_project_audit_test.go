package cloudserver_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudserver"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

type auditProjects struct{}

func (auditProjects) EnrolledProjectsForPrincipal(context.Context, cloudauth.Principal) ([]string, error) {
	return []string{"api"}, nil
}
func (auditProjects) AuthorizeProjectForPrincipal(context.Context, cloudauth.Principal, string) error {
	return nil
}

func TestManagedProjectAudit(t *testing.T) {
	cs, cfg := opaqueCloud(t)
	ctx := t.Context()
	verifier, err := cloudauth.HashPassword("fixture")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := cs.BootstrapDashboard(ctx, cloudstore.CreateHumanUserParams{Username: "alice"}, func(string) (cloudstore.VerifiedDashboardCredentials, error) {
		return cloudstore.VerifiedDashboardCredentials{PasswordVerifier: verifier, SealedSeed: make([]byte, 48), BackupDigests: []string{cloudauth.BackupCodeDigest("backup-code")}}, nil
	}, cloudstore.AuthAuditEvent{ActorSource: "managed_web", Action: "dashboard.bootstrap"})
	if err != nil {
		t.Fatal(err)
	}
	auth, err := cloudauth.NewService(nil, strings.Repeat("x", 32))
	if err != nil {
		t.Fatal(err)
	}
	h := cloudserver.New(cs, auth, 0, cloudserver.WithPrincipalProjectAuthorizer(auditProjects{}), cloudserver.WithManagedDashboard(cs, make([]byte, 32), "")).Handler()
	var cookie *http.Cookie
	post := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", "https://example.com/dashboard/"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.RemoteAddr = "[2001:db8::1]:1234"
		r.Header.Set("X-Forwarded-For", "192.0.2.1")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	login := post("login", "username=alice&password=fixture&code=backup-code")
	if login.Code != 303 {
		t.Fatalf("login: %d", login.Code)
	}
	cookie = login.Result().Cookies()[0]
	events := func() []cloudstore.AuthAuditEvent {
		t.Helper()
		rows, err := cs.ListAuthAuditEvents(ctx, cloudstore.AuthAuditQuery{})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	baseline := len(events())
	if err := cs.SetProjectSyncEnabled("legacy", false, "operator", "maintenance"); err != nil {
		t.Fatal(err)
	}
	if len(events()) != baseline {
		t.Fatal("legacy control generated an auth audit event")
	}
	const path = "admin/projects/api/sync"
	for i, tc := range []struct {
		body, action string
		enabled      bool
	}{
		{"enabled=false&reason=private", "project.sync_disabled", false},
		{"enabled=true", "project.sync_enabled", true},
	} {
		w := post(path, tc.body)
		if w.Code != 303 || w.Header().Get("Location") != "/dashboard/admin/projects" {
			t.Fatalf("toggle: %d %s", w.Code, w.Body)
		}
		control, err := cs.GetProjectSyncControl("api")
		if err != nil || control == nil || control.SyncEnabled != tc.enabled || control.UpdatedBy == nil || *control.UpdatedBy != "alice" {
			t.Fatalf("control=%+v err=%v", control, err)
		}
		if tc.enabled && control.PausedReason != nil || !tc.enabled && (control.PausedReason == nil || *control.PausedReason != "private") {
			t.Error("unexpected pause reason")
		}
		rows := events()
		if len(rows) != baseline+i+1 {
			t.Errorf("%s: got %d new events", tc.action, len(rows)-baseline)
			continue
		}
		e := rows[0]
		want := map[string]any{"ip": "2001:db8::1", "previous": !tc.enabled, "new": tc.enabled}
		if e.ActorSource != "managed_web" || e.ActorPrincipalID != admin.PrincipalID || e.Project != "api" || e.Action != tc.action || e.Outcome != "success" || e.ReasonCode != "" || !reflect.DeepEqual(e.Metadata, want) {
			t.Errorf("unexpected audit: %+v", e)
		}
	}
	view, err := cs.DashboardStoreForProjects([]string{"legacy"})
	if err != nil {
		t.Fatal(err)
	}
	if err := view.SetManagedProjectSyncEnabled(ctx, "api", false, "alice", "", admin.PrincipalID, "192.0.2.2"); !errors.Is(err, cloudstore.ErrDashboardProjectForbidden) {
		t.Fatalf("out-of-scope control: %v", err)
	}
	if enabled, err := cs.IsProjectSyncEnabled("api"); err != nil || !enabled || len(events()) != baseline+2 {
		t.Fatalf("scope rejection changed control or audit: enabled=%t err=%v", enabled, err)
	}
	if err := view.SetManagedProjectSyncEnabled(ctx, "legacy", true, "alice", "", admin.PrincipalID, "192.0.2.2"); err != nil {
		t.Fatal(err)
	}
	if rows := events(); len(rows) != baseline+3 || rows[0].Project != "legacy" || rows[0].Metadata["ip"] != "192.0.2.2" || rows[0].ActorPrincipalID != admin.PrincipalID {
		t.Fatal("scoped store did not forward audit attribution")
	}

	db, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.Exec(`ALTER TABLE cloud_auth_audit_log ADD CONSTRAINT reject_project_audit CHECK (action <> 'project.sync_disabled') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	before, err := cs.GetProjectSyncControl("api")
	if err != nil {
		t.Fatal(err)
	}
	prior := events()
	w := post(path, "enabled=false&reason=private")
	if w.Code != 500 || w.Body.String() != "store error\n" {
		t.Errorf("audit failure: %d %q", w.Code, w.Body)
	}
	after, err := cs.GetProjectSyncControl("api")
	if err != nil || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(events(), prior) {
		t.Errorf("audit failure changed state: %+v err=%v", after, err)
	}
}
