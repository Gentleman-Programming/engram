package cloudstore

import (
	"errors"
	"testing"
	"time"
)

func TestDashboardSessionLogoutTransaction(t *testing.T) {
	ctx := t.Context()
	cs := openIsolatedCloudStore(t)
	user, err := cs.BootstrapDashboard(ctx, CreateHumanUserParams{Username: "alice"}, func(string) (VerifiedDashboardCredentials, error) {
		return VerifiedDashboardCredentials{PasswordVerifier: "opaque", SealedSeed: make([]byte, 48)}, nil
	}, AuthAuditEvent{ActorSource: "dashboard", Action: "bootstrap.dashboard"})
	if err != nil {
		t.Fatal(err)
	}
	id := user.PrincipalID
	digest := [32]byte{1}
	expires := time.Now().Add(time.Hour)
	if err := cs.RevokeDashboardSession(ctx, digest, expires, AuthAuditEvent{}); !errors.Is(err, ErrAuthAuditInsertFailed) {
		t.Fatalf("audit failure: %v", err)
	}
	if _, err := cs.DashboardSessionCredentials(ctx, id, digest, expires); err != nil {
		t.Fatalf("session lost after rollback: %v", err)
	}
	if _, err := cs.DashboardSessionCredentials(ctx, id, digest, time.Now().Add(-time.Hour)); !errors.Is(err, ErrDashboardCredentials) {
		t.Fatalf("expired session: %v", err)
	}
	event := AuthAuditEvent{ActorPrincipalID: id, ActorSource: "managed_web", Action: "dashboard.logout"}
	for range 2 {
		if err := cs.RevokeDashboardSession(ctx, digest, expires, event); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cs.DashboardSessionCredentials(ctx, id, digest, expires); !errors.Is(err, ErrDashboardCredentials) {
		t.Fatalf("revoked session: %v", err)
	}
	events, err := cs.ListAuthAuditEvents(ctx, AuthAuditQuery{Limit: 10})
	if err != nil || len(events) != 2 || events[0].Action != "dashboard.logout" || events[1].Action != "bootstrap.dashboard" {
		t.Fatalf("expected one logout and preserved bootstrap audit: count=%d error=%v", len(events), err)
	}
}
