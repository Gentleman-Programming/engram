package cloudstore

import (
	"errors"
	"strings"
	"testing"
)

func TestDashboardCredentials(t *testing.T) {
	ctx := t.Context()
	cs := openIsolatedCloudStore(t)
	audit := AuthAuditEvent{ActorSource: "dashboard", Action: "bootstrap.dashboard", Outcome: "success"}
	params := CreateHumanUserParams{Username: " admin "}
	digest := strings.Repeat("a", 64)
	verified := VerifiedDashboardCredentials{PasswordVerifier: "opaque", SealedSeed: make([]byte, 48), LastStep: 10, BackupDigests: []string{digest}}
	var bound string
	bind := func(id string) (VerifiedDashboardCredentials, error) {
		bound = id
		return verified, nil
	}
	if _, err := cs.BootstrapDashboard(ctx, params, bind, AuthAuditEvent{}); !errors.Is(err, ErrAuthAuditInsertFailed) {
		t.Fatalf("bootstrap audit: %v", err)
	}
	if done, err := cs.DashboardBootstrapped(ctx); err != nil || done {
		t.Fatalf("marker after rollback: %v, %v", done, err)
	}
	user, err := cs.BootstrapDashboard(ctx, params, bind, audit)
	if err != nil || user.PrincipalID != bound || user.Role != PrincipalRoleAdmin {
		t.Fatalf("bootstrap: %+v, %v", user, err)
	}
	id := user.PrincipalID
	if done, err := cs.DashboardBootstrapped(ctx); err != nil || !done {
		t.Fatalf("marker: %v, %v", done, err)
	}
	c, err := cs.DashboardCredentialsByUsername(ctx, "admin")
	if err != nil || c.PrincipalID != id || c.PasswordVerifier != "opaque" || len(c.SealedSeed) != 48 || c.LastStep != 10 || c.State != DashboardActive {
		t.Fatalf("initial credentials: %v", err)
	}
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
	once := func(use func() error) {
		t.Helper()
		results := make(chan error, 2)
		for range 2 {
			go func() { results <- use() }()
		}
		a, b := <-results, <-results
		if a != nil {
			a, b = b, a
		}
		must(a)
		reject(b)
	}
	audit.Action = "dashboard.login"
	gen := c.Generation
	reject(cs.ConsumeDashboardTOTP(ctx, id, gen, 10, audit))
	once(func() error { return cs.ConsumeDashboardTOTP(ctx, id, gen, 11, audit) })
	reject(cs.ConsumeDashboardBackup(ctx, id, gen, strings.Repeat("b", 64), audit))
	once(func() error { return cs.ConsumeDashboardBackup(ctx, id, gen, digest, audit) })
	other, err := cs.CreateHumanUser(ctx, CreateHumanUserParams{Username: "other", Role: PrincipalRoleMember})
	must(err)
	audit = AuthAuditEvent{ActorSource: "console", Action: "recovery.issue", Outcome: "success"}
	reject(cs.SetDashboardTemporaryPassword(ctx, other.PrincipalID, "temp", true, audit))
	must(cs.SetDashboardTemporaryPassword(ctx, id, "temp", true, audit))
	read := func(state string, previous int64) DashboardCredentials {
		t.Helper()
		got, err := cs.DashboardCredentialsByID(ctx, id)
		if err != nil || got.State != state || got.Generation <= previous {
			t.Fatalf("want %s after %d: %s %d, %v", state, previous, got.State, got.Generation, err)
		}
		return got
	}
	temp := read(DashboardTemporary, gen)
	if temp.PasswordVerifier != "temp" || len(temp.SealedSeed) != 0 {
		t.Fatal("reset did not replace credentials")
	}
	audit.ActorSource, audit.Action = "dashboard", "recovery.start"
	reject(cs.ConsumeDashboardTemporary(ctx, other.PrincipalID, temp.Generation, audit))
	if err := cs.ConsumeDashboardTemporary(ctx, id, temp.Generation, AuthAuditEvent{}); !errors.Is(err, ErrAuthAuditInsertFailed) {
		t.Fatalf("consumption audit: %v", err)
	}
	once(func() error { return cs.ConsumeDashboardTemporary(ctx, id, temp.Generation, audit) })
	setup := read(DashboardSetup, temp.Generation)
	must(cs.SetDashboardTemporaryPassword(ctx, id, "replacement", true, AuthAuditEvent{ActorSource: "console", Action: "recovery.issue", Outcome: "success"}))
	reject(cs.FinishDashboardSetup(ctx, id, setup.Generation, verified, audit))
	temp = read(DashboardTemporary, setup.Generation)
	must(cs.ConsumeDashboardTemporary(ctx, id, temp.Generation, audit))
	setup = read(DashboardSetup, temp.Generation)
	audit.Action = "recovery.finish"
	verified.PasswordVerifier = "new"
	verified.SealedSeed = make([]byte, 47)
	reject(cs.FinishDashboardSetup(ctx, id, setup.Generation, verified, audit))
	verified.SealedSeed = make([]byte, 48)
	once(func() error { return cs.FinishDashboardSetup(ctx, id, setup.Generation, verified, audit) })
	active := read(DashboardActive, setup.Generation)
	if active.PasswordVerifier != "new" {
		t.Fatal("new password missing")
	}
	reject(cs.ConsumeDashboardTOTP(ctx, id, gen, 12, audit))
	reject(cs.ConsumeDashboardBackup(ctx, id, gen, digest, audit))
	events, err := cs.ListAuthAuditEvents(ctx, AuthAuditQuery{})
	must(err)
	if len(events) != 8 {
		t.Fatalf("want 8 committed changes, got %d", len(events))
	}
	for _, event := range events {
		if event.TargetPrincipalID != id || len(event.Metadata) != 0 {
			t.Fatal("unexpected audit target or metadata")
		}
	}
	audit.Action = "user.provision"
	must(cs.SetDashboardTemporaryPassword(ctx, other.PrincipalID, "member-verifier", false, audit))
	member, err := cs.DashboardCredentialsByUsername(ctx, "other")
	must(err)
	if member.State != DashboardTemporary || member.PasswordVerifier != "member-verifier" {
		t.Fatal("member not provisioned")
	}
	reject(cs.ConsumeDashboardTOTP(ctx, other.PrincipalID, member.Generation, 12, audit))
	reject(cs.FinishDashboardSetup(ctx, other.PrincipalID, member.Generation, verified, audit))
	must(cs.UpdatePrincipal(ctx, other.PrincipalID, UpdatePrincipalParams{Role: PrincipalRoleAdmin, Enabled: true}))
	must(cs.SetHumanUserEnabled(ctx, id, false))
	_, err = cs.DashboardCredentialsByID(ctx, id)
	reject(err)
	reject(cs.ConsumeDashboardTOTP(ctx, id, active.Generation, 12, audit))
	must(cs.SetHumanUserEnabled(ctx, id, true))
	read(DashboardActive, active.Generation)
	_, err = cs.BootstrapDashboard(ctx, CreateHumanUserParams{Username: "second"}, bind, audit)
	if !errors.Is(err, ErrAdminAlreadyExists) {
		t.Fatalf("repeat bootstrap: %v", err)
	}
}
