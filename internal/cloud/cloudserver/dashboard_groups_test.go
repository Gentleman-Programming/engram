package cloudserver

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/jackc/pgx/v5/pgconn"
)

type dashboardGroupSpy struct {
	*provisionalStore
	calls []string
	err   error
}

func (s *dashboardGroupSpy) record(ctx context.Context, args ...string) error {
	if peer, ok := cloudstore.ManagedGroupPeer(ctx); !ok || peer.String() != "192.0.2.1" {
		return errors.New("missing managed dashboard peer")
	}
	s.calls = append(s.calls, strings.Join(args, "/"))
	return s.err
}
func (s *dashboardGroupSpy) CreateGroup(ctx context.Context, a, n, d string) (string, error) {
	return "7", s.record(ctx, "create", a, n, d)
}
func (s *dashboardGroupSpy) UpdateGroup(ctx context.Context, a, id, n, d string) error {
	return s.record(ctx, "update", a, id, n, d)
}
func (s *dashboardGroupSpy) DeleteGroup(ctx context.Context, a, id string) error {
	return s.record(ctx, "delete", a, id)
}
func (s *dashboardGroupSpy) AddGroupMember(ctx context.Context, a, id, u string) error {
	return s.record(ctx, "add", a, id, u)
}
func (s *dashboardGroupSpy) RemoveGroupMember(ctx context.Context, a, id, u string) error {
	return s.record(ctx, "remove", a, id, u)
}
func (s *dashboardGroupSpy) GrantGroupProject(ctx context.Context, a, id, p string) error {
	return s.record(ctx, "grant", a, id, p)
}
func (s *dashboardGroupSpy) RevokeGroupProject(ctx context.Context, a, id, p string) error {
	return s.record(ctx, "revoke", a, id, p)
}
func (s *dashboardGroupSpy) ListGroups(context.Context) ([]cloudstore.Group, error) {
	return []cloudstore.Group{{ID: "7", Name: "Backend", Description: "API <team>", MemberIDs: []string{"43"}, Projects: []string{"docs"}}, {ID: "8", Name: "Frontend", MemberIDs: []string{"43"}, Projects: []string{"docs"}}}, s.err
}
func (s *dashboardGroupSpy) ListEffectiveProjectGrants(_ context.Context, id string) ([]cloudstore.EffectiveProjectGrant, error) {
	return []cloudstore.EffectiveProjectGrant{{PrincipalID: id, Project: "docs", Direct: true, Groups: []cloudstore.GroupSource{{ID: "7", Name: "Backend"}, {ID: "8", Name: "Frontend"}}}}, s.err
}
func (s *dashboardGroupSpy) ListEffectiveProjectUsers(ctx context.Context, p string) ([]cloudstore.EffectiveProjectGrant, error) {
	if p != "docs" {
		return nil, sql.ErrNoRows
	}
	return s.ListEffectiveProjectGrants(ctx, "43")
}
func (s *dashboardGroupSpy) GetProjectSyncControl(p string) (*cloudstore.ProjectSyncControl, error) {
	return &cloudstore.ProjectSyncControl{Project: p, SyncEnabled: false}, s.err
}

func TestDashboardGroupViews(t *testing.T) {
	s, db, base, c := provisionalServer(t)
	store := &dashboardGroupSpy{provisionalStore: base}
	s.adminIdentity = store
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"users", []string{`href="/dashboard/admin/groups"`}},
		{"users/43", []string{`href="/dashboard/admin/users/43/access"`, `/provisional`}},
		{"groups", []string{"Backend", "Frontend", `action="/dashboard/admin/groups"`}},
		{"groups/7", []string{"API &lt;team&gt;", "bob", "docs", "/add", "/remove", "/grant", "/revoke", "/update", "/delete"}},
		{"users/43/access", []string{"bob", "Direct", "Backend", "Frontend", ">docs</a>"}},
		{"project-access?project=docs", []string{"Sync paused", "Backend", "Frontend", "Direct", ">bob</a>"}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			path := "/dashboard/admin/" + tc.path
			w := performDashboardRequest(s, "GET", path, c)
			if w.Code != 200 {
				t.Fatalf("status %d", w.Code)
			}
			for _, part := range tc.want {
				if !strings.Contains(w.Body.String(), part) {
					t.Errorf("missing %q", part)
				}
			}
			if tc.path == "users/43/access" || tc.path == "project-access?project=docs" {
				_, sources, found := strings.Cut(w.Body.String(), "Access sources")
				if !found || !strings.Contains(sources, "Direct") || !strings.Contains(sources, "Backend") || !strings.Contains(sources, "Frontend") {
					t.Error("missing grant sources")
				}
			}
			if tc.path == "users/43/access" && strings.Count(w.Body.String(), ">docs</a>") != 1 {
				t.Error("expected one effective project")
			}
			db.c.Role = "member"
			defer func() { db.c.Role = "admin" }()
			assertDashboardPrincipalHTTPStatus(t, s, c, path, 403)
		})
	}
	for path, status := range map[string]int{"groups/999": 404, "groups/0": 400, "users/45/access": 404, "project-access": 400} {
		assertDashboardPrincipalHTTPStatus(t, s, c, "/dashboard/admin/"+path, status)
	}
	store.err = errors.New("private SQL")
	w := performDashboardRequest(s, "GET", "/dashboard/admin/groups", c)
	if w.Code != 500 || strings.Contains(w.Body.String(), "private") {
		t.Fatal("unsafe read failure")
	}
}

func TestDashboardGroupMutations(t *testing.T) {
	s, db, base, c := provisionalServer(t)
	store := &dashboardGroupSpy{provisionalStore: base}
	s.adminIdentity = store
	const root = "admin/groups"
	for _, tc := range []struct{ suffix, form, call string }{
		{"", "name=Backend&description=API&actor=43", "create/42/Backend/API"},
		{"/7/update", "name=Frontend&description=UI", "update/42/7/Frontend/UI"},
		{"/7/add", "principal_id=43", "add/42/7/43"},
		{"/7/remove", "principal_id=43", "remove/42/7/43"},
		{"/7/grant", "project=Docs", "grant/42/7/docs"},
		{"/7/revoke", "project=docs", "revoke/42/7/docs"},
		{"/7/delete", "", "delete/42/7"},
	} {
		t.Run(tc.call, func(t *testing.T) {
			path := root + tc.suffix
			store.calls = nil
			db.c.Role = "member"
			webPost(t, s, path, tc.form, c, 403)
			db.c.Role = "admin"
			if tc.suffix != "" {
				assertDashboardPrincipalHTTPStatus(t, s, c, "/dashboard/"+path, 405)
			}
			w := webPost(t, s, path, tc.form, c, 303)
			want := "/dashboard/admin/groups/7"
			if tc.suffix == "/7/delete" {
				want = "/dashboard/admin/groups"
			}
			if dashboardRedirect(w) != want || len(store.calls) != 1 || store.calls[0] != tc.call {
				t.Fatalf("redirect %s calls %v", dashboardRedirect(w), store.calls)
			}
		})
	}
	store.calls = nil
	for path, body := range map[string]string{
		"":                            "name=+",
		"/7/add":                      "principal_id=+43",
		"/7/remove?principal_id=43":   "",
		"/7/grant":                    "project=+",
		"/7/revoke":                   "project=docs&project=other",
		"/01/delete":                  "",
		"/9223372036854775808/delete": "",
		"/8/grant":                    "project=..",
		"/8/revoke":                   "project=docs%2Fother",
	} {
		webPost(t, s, root+path, body, c, 400)
	}
	legacy, _, device := dashboardAdminUsersTestServer(t)
	webPost(t, s, root, "name=team", device, 303)
	assertDashboardPrincipalHTTPStatus(t, s, device, "/dashboard/admin/groups", 303)
	if w := performDashboardForm(legacy, "POST", "/dashboard/admin/groups", "name=team", device, false); w.Code < 400 {
		t.Error("legacy accepted group")
	}
	if len(store.calls) != 0 {
		t.Fatal(store.calls)
	}
	for _, tc := range []struct {
		err  error
		code int
	}{{sql.ErrNoRows, 404}, {&pgconn.PgError{Code: "23505", Message: "private"}, 409}, {&pgconn.PgError{Code: "23503", Message: "private"}, 404}, {errors.New("private"), 500}} {
		store.err = tc.err
		w := webPost(t, s, root+"/7/add", "principal_id=43", c, tc.code)
		if strings.Contains(w.Body.String(), "private") || dashboardRedirect(w) != "" {
			t.Fatal("unsafe failure")
		}
	}
}
