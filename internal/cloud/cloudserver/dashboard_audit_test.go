package cloudserver

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

type dashboardAuditSpy struct {
	*provisionalStore
	filter               cloudstore.AuthAuditFilter
	limit, offset, calls int
	events               []cloudstore.AuthAuditEvent
	err                  error
}

func (s *dashboardAuditSpy) QueryAuthAudit(_ context.Context, f cloudstore.AuthAuditFilter, limit, offset int) ([]cloudstore.AuthAuditEvent, int, error) {
	s.calls++
	s.filter, s.limit, s.offset = f, limit, offset
	return s.events, 52, s.err
}

func TestDashboardAudit(t *testing.T) {
	s, db, base, c := provisionalServer(t)
	const root = "/dashboard/admin/audit"
	const query = "?action=token.revoke&actor=42&from=2026-02-28&outcome=success&page=2&resource=a%26b&target=43&to=2026-02-28"
	day := time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)
	want := cloudstore.AuthAuditFilter{From: day, To: day.AddDate(0, 0, 1), Actor: "42", Target: "43", Resource: "a&b", Action: "token.revoke", Outcome: "success"}
	store := &dashboardAuditSpy{provisionalStore: base, events: []cloudstore.AuthAuditEvent{
		{ID: "101", OccurredAt: day.Add(time.Hour), ActorPrincipalID: "42", ActorSource: "managed_web", TargetPrincipalID: "43", Project: " \t=<script>", Action: "token.revoke", Outcome: "success", ReasonCode: "private reason", Metadata: map[string]any{"ip": "192.0.2.1", "id": "88", "raw_token": "private key", "group_id": "private group"}},
		{ID: "100", OccurredAt: day, Action: "group.project.grant", Metadata: map[string]any{"ip": "fe80::1%private", "group_id": "77", "id": "90", "previous": false, "new": true}},
	}}
	s.adminIdentity = store
	for _, suffix := range []string{"", "/export.csv", "/export.json"} {
		path := root + suffix
		t.Run(path, func(t *testing.T) {
			store.calls = 0
			db.c.Role = "member"
			assertDashboardPrincipalHTTPStatus(t, s, c, path, 403)
			if suffix == "" {
				home := performDashboardRequest(s, "GET", "/dashboard/", c)
				if home.Code != 200 || strings.Contains(home.Body.String(), root) || !strings.Contains(home.Body.String(), "Device tokens") {
					t.Error("member navigation must retain device tokens without audit access")
				}
			}
			db.c.Role = "admin"
			r := httptest.NewRequest("GET", path, nil)
			r.Header.Set("Authorization", "Bearer device-token")
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, r)
			if rec.Code != 303 {
				t.Errorf("bearer: %d", rec.Code)
			}
			if w := performDashboardRequest(s, "POST", path, c); w.Code != 405 {
				t.Errorf("POST: %d", w.Code)
			}
			for _, bad := range []string{"page=0", "page=-1", "page=abc", "page=", "page=1&page=2", "page=9223372036854775807", "from=2026-02-29", "to=bad", "from=2026-02-01&to=2026-01-31", "from=2026-02-01&to=0001-01-01"} {
				assertDashboardPrincipalHTTPStatus(t, s, c, path+"?"+bad, 400)
			}
			if store.calls != 0 {
				t.Fatal("queried on rejected request")
			}
			store.err = errors.New("private SQL")
			w := performDashboardRequest(s, "GET", path, c)
			if w.Code != 500 || strings.Contains(w.Body.String(), "private") {
				t.Fatal("unsafe query failure", w.Code)
			}
			store.err = nil
			w = performDashboardRequest(s, "GET", path+query, c)
			body := w.Body.String()
			if w.Code != 200 || store.calls != 2 || store.filter != want || store.limit != 50 || store.offset != 50 {
				t.Fatalf("status %d query %+v %d %d", w.Code, store.filter, store.limit, store.offset)
			}
			if strings.Contains(body, "private") || !strings.Contains(body, "192.0.2.1") || !strings.Contains(body, "2026-02-28T01:00:00Z") || strings.Index(body, "token.revoke") >= strings.Index(body, "group.project.grant") {
				t.Fatal("unsafe or missing event data")
			}
			if suffix != "" && !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment;") {
				t.Error("not a download")
			}
			switch suffix {
			case "":
				for _, part := range []string{`href="/dashboard/admin/audit">Audit Log`, "&lt;script&gt;", "Export this page", "/export.csv" + strings.ReplaceAll(query, "&", "&amp;"), "/export.json" + strings.ReplaceAll(query, "&", "&amp;"), "page=1&amp;resource=a%26b", ">88<", ">77<", ">false<", ">true<"} {
					if !strings.Contains(body, part) {
						t.Errorf("missing %q", part)
					}
				}
			case "/export.csv":
				rows, err := csv.NewReader(w.Body).ReadAll()
				if err != nil || len(rows) != 3 || strings.Join(rows[1], ",") != "101,2026-02-28T01:00:00Z,42,managed_web,192.0.2.1,token.revoke,43,' \t=<script>,,88,success,," || !strings.HasSuffix(strings.Join(rows[2], ","), ",77,,,false,true") {
					t.Errorf("CSV %q %v", rows, err)
				}
			case "/export.json":
				var rows []map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || len(rows) != 2 || rows[0]["token_id"] != "88" || rows[0]["project"] != " \t=<script>" || rows[1]["group_id"] != "77" || rows[1]["token_id"] == "90" || rows[1]["previous"] != false || rows[1]["new"] != true {
					t.Errorf("JSON %v %v", rows, err)
				}
			}
		})
	}
}
