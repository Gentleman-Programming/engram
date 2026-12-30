package cloudstore

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestQueryAuthAudit(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	cs := openIsolatedCloudStore(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	admin, err := cs.CreateHumanUser(ctx, CreateHumanUserParams{Username: "admin", DisplayName: "Admin", Role: PrincipalRoleAdmin})
	check(err)
	member, err := cs.CreateHumanUser(ctx, CreateHumanUserParams{Username: "alice", DisplayName: "Alice", Role: PrincipalRoleMember})
	check(err)
	actor, target := admin.PrincipalID, member.PrincipalID
	group, err := cs.CreateGroup(ctx, actor, "Backend", "")
	check(err)
	check(cs.AddGroupMember(ctx, actor, group, target))
	check(cs.GrantGroupProject(ctx, actor, group, "alpha"))
	check(cs.InsertAuthAuditEvent(ctx, AuthAuditEvent{ActorSource: "managed_web", ActorPrincipalID: target, TargetPrincipalID: target, Action: "token.revoke", Outcome: "success", Metadata: map[string]any{"id": "42"}}))
	check(cs.InsertAuthAuditEvent(ctx, AuthAuditEvent{ActorSource: "unauthenticated", Action: "dashboard.login", Outcome: "denied", ReasonCode: "invalid", Metadata: map[string]any{"ip": "192.0.2.1"}}))
	check(cs.InsertAuditEntry(ctx, AuditEntry{Contributor: "alice", Project: "alpha", Action: AuditActionChunkPush, Outcome: AuditOutcomeRejectedProjectPaused}))

	// Force a tie and make the last inserted row the oldest.
	from := time.Date(2026, 1, 2, 1, 0, 0, 0, time.FixedZone("UTC+1", 3600))
	to := from.Add(time.Hour)
	_, err = cs.db.ExecContext(ctx, `UPDATE cloud_auth_audit_log SET occurred_at = CASE action
		WHEN 'dashboard.login' THEN $1::timestamptz - interval '1 second'
		WHEN 'token.revoke' THEN $2::timestamptz ELSE $1 END`, from, to)
	check(err)

	for _, tt := range []struct {
		name                 string
		filter               AuthAuditFilter
		limit, offset, total int
		actions              []string
	}{
		{"auth only", AuthAuditFilter{}, 10, 0, 5, []string{"token.revoke", "group.project.grant", "group.member.add", "group.create", "dashboard.login"}},
		{"half open", AuthAuditFilter{From: from, To: to}, 1, 1, 3, []string{"group.member.add"}},
		{"actor", AuthAuditFilter{Actor: target}, 10, 0, 1, []string{"token.revoke"}},
		{"target", AuthAuditFilter{Target: target}, 10, 0, 2, []string{"token.revoke", "group.member.add"}},
		{"project", AuthAuditFilter{Resource: "alpha"}, 10, 0, 1, []string{"group.project.grant"}},
		{"group", AuthAuditFilter{Resource: group}, 10, 0, 3, []string{"group.project.grant", "group.member.add", "group.create"}},
		{"token", AuthAuditFilter{Resource: "42"}, 10, 0, 1, []string{"token.revoke"}},
		{"not arbitrary metadata", AuthAuditFilter{Resource: "192.0.2.1"}, 10, 0, 0, nil},
		{"exact project", AuthAuditFilter{Resource: "alp%"}, 10, 0, 0, nil},
		{"action", AuthAuditFilter{Action: "group.create"}, 10, 0, 1, []string{"group.create"}},
		{"outcome", AuthAuditFilter{Outcome: "denied"}, 10, 0, 1, []string{"dashboard.login"}},
		{"combined", AuthAuditFilter{From: from, To: to, Actor: actor, Target: target, Resource: group, Action: "group.member.add", Outcome: "success"}, 10, 0, 1, []string{"group.member.add"}},
		{"past end", AuthAuditFilter{Actor: actor}, 2, 3, 3, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			events, total, err := cs.QueryAuthAudit(ctx, tt.filter, tt.limit, tt.offset)
			if err != nil {
				t.Fatal(err)
			}
			var actions []string
			for _, e := range events {
				actions = append(actions, e.Action)
				if e.Action == "group.member.add" && (e.OccurredAt != from.UTC() || e.ActorPrincipalID != actor || e.TargetPrincipalID != target || e.Metadata["group_id"] != group || e.ActorSource != "dashboard" || e.Outcome != "success" || e.ID == "") {
					t.Errorf("unexpected membership event: %+v", e)
				}
				if e.Action == "dashboard.login" && (e.ReasonCode != "invalid" || e.ActorPrincipalID != "" || e.TargetPrincipalID != "") {
					t.Errorf("unexpected login event: %+v", e)
				}
			}
			if total != tt.total || !slices.Equal(actions, tt.actions) {
				t.Fatalf("got %v total %d, want %v total %d", actions, total, tt.actions, tt.total)
			}
		})
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := cs.QueryAuthAudit(cancelled, AuthAuditFilter{}, 1, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled query: %v", err)
	}
}

func TestQueryAuthAuditLimits(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	cs := openIsolatedCloudStore(t)
	ctx := t.Context()
	_, err := cs.db.ExecContext(ctx, `INSERT INTO cloud_auth_audit_log (actor_source, action, outcome)
		SELECT 'dashboard', 'dashboard.login', 'success' FROM generate_series(1,501)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name                string
		limit, offset, want int
	}{
		{"export", 500, 0, 500}, {"remainder", 500, 500, 1},
		{"default", 0, 0, 100}, {"oversize", 501, 0, 100},
	} {
		t.Run(tt.name, func(t *testing.T) {
			page, total, err := cs.QueryAuthAudit(ctx, AuthAuditFilter{}, tt.limit, tt.offset)
			if err != nil || len(page) != tt.want || total != 501 {
				t.Fatalf("got %d rows, total %d, err %v", len(page), total, err)
			}
		})
	}
}
