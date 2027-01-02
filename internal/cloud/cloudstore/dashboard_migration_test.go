package cloudstore

import (
	"errors"
	"testing"
)

func TestDashboardMigration(t *testing.T) {
	ctx := t.Context()
	cs := openIsolatedCloudStore(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reject := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrDashboardCredentials) {
			t.Fatalf("want credential rejection, got %v", err)
		}
	}
	check := func(name string, marked bool) {
		t.Helper()
		got, err := cs.PreparedDashboardAdmin(ctx)
		must(err)
		done, err := cs.DashboardBootstrapped(ctx)
		must(err)
		if got != name || done != marked {
			t.Fatalf("prepared=%q marked=%v, want %q %v", got, done, name, marked)
		}
	}
	check("", false)
	reject(cs.PrepareDashboardAdmin(ctx, "Admin", "temp"))
	admin, err := cs.CreateFirstAdminHumanUser(ctx, CreateHumanUserParams{Username: "Admin"})
	must(err)
	id := admin.PrincipalID
	token, err := cs.CreatePrincipalToken(ctx, CreatePrincipalTokenParams{PrincipalID: id, TokenPrefix: "legacy", TokenHash: "legacy-hash"})
	must(err)
	_, err = cs.CreateProjectGrant(ctx, CreateProjectGrantParams{PrincipalID: id, Project: "demo"})
	must(err)
	reject(cs.PrepareDashboardAdmin(ctx, "admin", "temp"))
	reject(cs.PrepareDashboardAdmin(ctx, "Admin", " "))
	reject(cs.CommitDashboardMigration(ctx, id, 1))
	check("", false)
	must(cs.PrepareDashboardAdmin(ctx, "Admin", "temp"))
	member, err := cs.CreateHumanUser(ctx, CreateHumanUserParams{Username: "member", Role: PrincipalRoleMember})
	must(err)
	must(cs.SetDashboardTemporaryPassword(ctx, member.PrincipalID, "member-temp", false, AuthAuditEvent{ActorSource: "dashboard", Action: "user.provision"}))
	check("Admin", false)
	c, err := cs.DashboardCredentialsByID(ctx, id)
	must(err)
	if c.State != DashboardTemporary || c.PasswordVerifier != "temp" {
		t.Fatal("temporary credential missing")
	}
	reject(cs.CommitDashboardMigration(ctx, id, c.Generation))
	audit := AuthAuditEvent{ActorSource: "dashboard", Action: "recovery.start"}
	must(cs.ConsumeDashboardTemporary(ctx, id, c.Generation, audit))
	check("Admin", false)
	setup, err := cs.DashboardCredentialsByID(ctx, id)
	must(err)
	reject(cs.CommitDashboardMigration(ctx, id, setup.Generation))
	must(cs.PrepareDashboardAdmin(ctx, "Admin", "replacement"))
	replacement, err := cs.DashboardCredentialsByID(ctx, id)
	must(err)
	if replacement.Generation <= setup.Generation || replacement.PasswordVerifier != "replacement" {
		t.Fatal("reissue did not invalidate setup")
	}
	verified := VerifiedDashboardCredentials{PasswordVerifier: "new", SealedSeed: make([]byte, 48), LastStep: 10}
	reject(cs.FinishDashboardSetup(ctx, id, setup.Generation, verified, audit))
	must(cs.ConsumeDashboardTemporary(ctx, id, replacement.Generation, audit))
	audit.Action = "recovery.finish"
	must(cs.FinishDashboardSetup(ctx, id, replacement.Generation+1, verified, audit))
	check("Admin", false)
	active, err := cs.DashboardCredentialsByID(ctx, id)
	must(err)
	audit.Action = "dashboard.login"
	must(cs.ConsumeDashboardTOTP(ctx, id, active.Generation, 11, audit))
	reject(cs.CommitDashboardMigration(ctx, "0", active.Generation))
	reject(cs.CommitDashboardMigration(ctx, id, setup.Generation))
	_, err = cs.db.ExecContext(ctx, `ALTER TABLE cloud_auth_audit_log ADD CONSTRAINT reject_cutover CHECK (action <> 'migration.commit')`)
	must(err)
	if err := cs.CommitDashboardMigration(ctx, id, active.Generation); !errors.Is(err, ErrAuthAuditInsertFailed) {
		t.Fatalf("commit audit: %v", err)
	}
	check("Admin", false)
	_, err = cs.db.ExecContext(ctx, `ALTER TABLE cloud_auth_audit_log DROP CONSTRAINT reject_cutover`)
	must(err)
	must(cs.CommitDashboardMigration(ctx, id, active.Generation))
	reject(cs.CommitDashboardMigration(ctx, id, active.Generation))
	reject(cs.PrepareDashboardAdmin(ctx, "Admin", "again"))
	check("", true)
	got, err := cs.DashboardCredentialsByID(ctx, id)
	must(err)
	if got.Generation != active.Generation || got.State != DashboardActive || got.LastStep != 11 {
		t.Fatal("cutover changed active credentials")
	}
	saved, p, err := cs.FindPrincipalTokenByHash(ctx, "legacy-hash")
	must(err)
	if saved.ID != token.ID || p.ID != id || p.Role != PrincipalRoleAdmin {
		t.Fatal("legacy token or admin changed")
	}
	grants, err := cs.ListProjectGrants(ctx, id)
	must(err)
	assertProjects(t, grants, []string{"demo"})
	users, err := cs.ListHumanUsers(ctx)
	must(err)
	other, err := cs.DashboardCredentialsByID(ctx, member.PrincipalID)
	must(err)
	if other.PasswordVerifier != "member-temp" || other.Generation != 1 {
		t.Fatal("migration changed member credentials")
	}
	if len(users) != 2 {
		t.Fatalf("got %d users", len(users))
	}
	events, err := cs.ListAuthAuditEvents(ctx, AuthAuditQuery{})
	must(err)
	counts := map[string]int{}
	for _, e := range events {
		if e.ActorSource == "console" {
			if e.TargetPrincipalID != id || e.Outcome != "success" || len(e.Metadata) != 0 || e.ReasonCode != "" {
				t.Fatal("unexpected migration audit fields")
			}
			counts[e.Action]++
		}
	}
	if len(counts) != 2 || counts["migration.prepare"] != 2 || counts["migration.commit"] != 1 {
		t.Fatalf("migration audit: %v", counts)
	}
}

func TestPrepareDashboardAdminAuditRollback(t *testing.T) {
	ctx := t.Context()
	cs := openIsolatedCloudStore(t)
	user, err := cs.CreateFirstAdminHumanUser(ctx, CreateHumanUserParams{Username: "first"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.db.ExecContext(ctx, `ALTER TABLE cloud_auth_audit_log ADD CONSTRAINT reject_prepare CHECK (action <> 'migration.prepare')`); err != nil {
		t.Fatal(err)
	}
	if err := cs.PrepareDashboardAdmin(ctx, "first", "temp"); !errors.Is(err, ErrAuthAuditInsertFailed) {
		t.Fatalf("prepare audit: %v", err)
	}
	if _, err := cs.DashboardCredentialsByID(ctx, user.PrincipalID); !errors.Is(err, ErrDashboardCredentials) {
		t.Fatalf("credential after rollback: %v", err)
	}
}

func TestPreparedDashboardAdminNamedAmongSeveral(t *testing.T) {
	ctx := t.Context()
	cs := openIsolatedCloudStore(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	first, err := cs.CreateFirstAdminHumanUser(ctx, CreateHumanUserParams{Username: "first"})
	must(err)
	second, err := cs.CreateHumanUser(ctx, CreateHumanUserParams{Username: "Second", Role: PrincipalRoleAdmin})
	must(err)
	must(cs.SetDashboardTemporaryPassword(ctx, first.PrincipalID, "existing", true, AuthAuditEvent{ActorSource: "dashboard", Action: "user.provision"}))
	if name, err := cs.PreparedDashboardAdmin(ctx); name != "" || err != nil {
		t.Fatalf("unprepared: %q, %v", name, err)
	}
	rejectFirst := func() {
		t.Helper()
		if err := cs.PrepareDashboardAdmin(ctx, "first", "overwrite"); !errors.Is(err, ErrDashboardCredentials) {
			t.Fatalf("unexpected preparation: %v", err)
		}
		got, err := cs.DashboardCredentialsByID(ctx, first.PrincipalID)
		must(err)
		if got.PasswordVerifier != "existing" || got.Generation != 1 {
			t.Fatal("overwrote unrelated credentials")
		}
	}
	rejectFirst()
	must(cs.PrepareDashboardAdmin(ctx, "Second", "temp"))
	rejectFirst()
	must(cs.PrepareDashboardAdmin(ctx, "Second", "replacement"))
	if name, err := cs.PreparedDashboardAdmin(ctx); name != "Second" || err != nil {
		t.Fatalf("prepared: %q, %v", name, err)
	}
	for _, change := range []UpdatePrincipalParams{{Role: PrincipalRoleAdmin, Enabled: false}, {Role: PrincipalRoleMember, Enabled: true}} {
		must(cs.UpdatePrincipal(ctx, second.PrincipalID, change))
		if name, err := cs.PreparedDashboardAdmin(ctx); name != "" || !errors.Is(err, ErrDashboardCredentials) {
			t.Fatalf("ineligible admin: %q, %v", name, err)
		}
		if err := cs.PrepareDashboardAdmin(ctx, "Second", "again"); !errors.Is(err, ErrDashboardCredentials) {
			t.Fatalf("ineligible reissue: %v", err)
		}
		rejectFirst()
	}
}
