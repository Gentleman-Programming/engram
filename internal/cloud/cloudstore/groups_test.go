package cloudstore

import (
	"errors"
	"net/netip"
	"reflect"
	"testing"
)

func TestEffectiveProjectGroups(t *testing.T) {
	ctx := t.Context()
	cs := openIsolatedCloudStore(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	user := func(name, role string) string {
		t.Helper()
		u, err := cs.CreateHumanUser(ctx, CreateHumanUserParams{Username: name, DisplayName: name, Role: role})
		check(err)
		return u.PrincipalID
	}
	admin := user("admin", PrincipalRoleAdmin)
	a, b := user("alice", PrincipalRoleMember), user("bob", PrincipalRoleMember)
	backend, err := cs.CreateGroup(ctx, admin, " Backend ", "private description")
	check(err)
	front, err := cs.CreateGroup(ctx, admin, "Frontend", "")
	check(err)
	check(cs.AddGroupMember(ctx, admin, backend, a))
	check(cs.GrantGroupProject(ctx, admin, backend, " Docs "))
	check(cs.GrantGroupProject(ctx, admin, front, "docs"))
	check(cs.AddGroupMember(ctx, admin, front, a))
	check(cs.AddGroupMember(ctx, admin, front, b))
	check(cs.GrantGroupProject(ctx, admin, front, "api"))
	_, err = cs.CreateProjectGrant(ctx, CreateProjectGrantParams{PrincipalID: a, Project: "docs", GrantedByPrincipalID: admin})
	check(err)
	groups, err := cs.ListGroups(ctx)
	check(err)
	want := []Group{
		{ID: backend, Name: "Backend", Description: "private description", MemberIDs: []string{a}, Projects: []string{"docs"}},
		{ID: front, Name: "Frontend", MemberIDs: []string{a, b}, Projects: []string{"api", "docs"}},
	}
	if !reflect.DeepEqual(groups, want) {
		t.Fatalf("groups: %+v", groups)
	}
	fromFront := []GroupSource{{ID: front, Name: "Frontend"}}
	docs := EffectiveProjectGrant{PrincipalID: a, Project: "docs", Direct: true, Groups: []GroupSource{{ID: backend, Name: "Backend"}, fromFront[0]}}
	api := EffectiveProjectGrant{PrincipalID: a, Project: "api", Groups: fromFront}
	byUser := func(want ...EffectiveProjectGrant) {
		t.Helper()
		got, err := cs.ListEffectiveProjectGrants(ctx, a)
		check(err)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("by user %+v want %+v", got, want)
		}
	}
	byUser(api, docs)
	byProject, err := cs.ListEffectiveProjectUsers(ctx, " DOCS ")
	check(err)
	if !reflect.DeepEqual(byProject, []EffectiveProjectGrant{docs, {PrincipalID: b, Project: "docs", Groups: fromFront}}) {
		t.Fatalf("by project: %+v", byProject)
	}
	direct, err := cs.ListProjectGrants(ctx, a)
	check(err)
	if len(direct) != 1 || direct[0].Project != "docs" {
		t.Fatalf("direct grants %+v", direct)
	}
	check(cs.SetHumanUserEnabled(ctx, a, false))
	byUser()
	byProject, err = cs.ListEffectiveProjectUsers(ctx, "docs")
	check(err)
	if len(byProject) != 1 || byProject[0].PrincipalID != b {
		t.Fatalf("disabled user: %+v", byProject)
	}
	check(cs.SetHumanUserEnabled(ctx, a, true))
	byUser(api, docs)
	check(cs.RemoveGroupMember(ctx, admin, backend, a))
	docs.Groups = fromFront
	byUser(api, docs)
	check(cs.RevokeProjectGrant(ctx, a, "docs"))
	docs.Direct = false
	byUser(api, docs)
	check(cs.RevokeGroupProject(ctx, admin, front, "docs"))
	byUser(api)
	check(cs.SetProjectSyncEnabled("api", false, "admin", "maintenance"))
	check(cs.DeleteGroup(ctx, admin, front))
	byUser()
	_, err = cs.GetPrincipal(ctx, b)
	check(err)
	enabled, err := cs.IsProjectSyncEnabled("api")
	check(err)
	if enabled {
		t.Fatal("group deletion lost project pause")
	}
}

func TestGroupAuditAndAdminBoundary(t *testing.T) {
	t.Run("non-web", func(t *testing.T) { testGroupAudit(t, "dashboard") })
	t.Run("managed", func(t *testing.T) { testGroupAudit(t, "managed_web") })
}

func testGroupAudit(t *testing.T, source string) {
	ctx := t.Context()
	if source == "managed_web" {
		ctx = WithManagedGroupPeer(ctx, netip.MustParseAddr("192.0.2.3"))
	}
	cs := openIsolatedCloudStore(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	admin, err := cs.CreateHumanUser(ctx, CreateHumanUserParams{Username: "admin", DisplayName: "Administrator", Role: PrincipalRoleAdmin})
	check(err)
	member, err := cs.CreateHumanUser(ctx, CreateHumanUserParams{Username: "alice", DisplayName: "Alice", Role: PrincipalRoleMember})
	check(err)
	actor, target := admin.PrincipalID, member.PrincipalID
	if _, err := cs.CreateGroup(ctx, target, "bad", ""); err == nil {
		t.Fatal("non-admin created group")
	}
	if _, err := cs.CreateGroup(ctx, actor, " ", ""); err == nil {
		t.Fatal("empty group name")
	}
	id, err := cs.CreateGroup(ctx, actor, "Backend", "not for audit")
	check(err)
	check(cs.UpdateGroup(ctx, actor, id, "New", "edited"))
	check(cs.AddGroupMember(ctx, actor, id, target))
	if err := cs.GrantGroupProject(ctx, actor, id, " "); err == nil {
		t.Fatal("empty project")
	}
	check(cs.GrantGroupProject(ctx, actor, id, " Docs "))
	_, err = cs.db.ExecContext(ctx, `ALTER TABLE cloud_auth_audit_log ADD CONSTRAINT reject_group_delete CHECK (action <> 'group.delete')`)
	check(err)
	if err := cs.DeleteGroup(ctx, actor, id); !errors.Is(err, ErrAuthAuditInsertFailed) {
		t.Fatalf("delete audit failure: %v", err)
	}
	groups, err := cs.ListGroups(ctx)
	check(err)
	if !reflect.DeepEqual(groups, []Group{{ID: id, Name: "New", Description: "edited", MemberIDs: []string{target}, Projects: []string{"docs"}}}) {
		t.Fatalf("audit rollback: %+v", groups)
	}
	check(cs.RevokeGroupProject(ctx, actor, id, "DOCS"))
	check(cs.RemoveGroupMember(ctx, actor, id, target))
	_, err = cs.db.ExecContext(ctx, `ALTER TABLE cloud_auth_audit_log DROP CONSTRAINT reject_group_delete`)
	check(err)
	check(cs.DeleteGroup(ctx, actor, id))
	events, err := cs.ListAuthAuditEvents(ctx, AuthAuditQuery{})
	check(err)
	want := []struct{ action, member, project string }{
		{"group.delete", "", ""},
		{"group.member.remove", target, ""},
		{"group.project.revoke", "", "docs"},
		{"group.project.grant", "", "docs"},
		{"group.member.add", target, ""},
		{"group.update", "", ""},
		{"group.create", "", ""},
	}
	if len(events) != len(want) {
		t.Fatalf("events %+v", events)
	}
	metadata := map[string]any{"group_id": id}
	if source == "managed_web" {
		metadata["ip"] = "192.0.2.3"
	}
	for i, w := range want {
		e := events[i]
		if e.Action != w.action || e.TargetPrincipalID != w.member || e.Project != w.project || e.ActorPrincipalID != actor || e.ActorSource != source || e.Outcome != "success" || !reflect.DeepEqual(e.Metadata, metadata) {
			t.Fatalf("event %d: %+v", i, e)
		}
	}
}
