package main

import (
	"encoding/csv"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/dashboard"
)

func checkManagedAuditViews(t *testing.T, web func(string, string, *http.Cookie, int) *httptest.ResponseRecorder, admin, member *http.Cookie, events []cloudstore.AuthAuditEvent, actor, target, token, group string, secrets []string) {
	t.Helper()
	const path = "admin/audit"
	for _, suffix := range []string{"", "/export.csv", "/export.json"} {
		web(path+suffix, "", member, 403)
	}

	// Use the independent, newest-first store listing as the expected page.
	type row = dashboard.ManagedAuditRow
	var rows []row
	var created time.Time
	for _, e := range events {
		r := row{ID: e.ID, UTC: e.OccurredAt.UTC().Format(time.RFC3339Nano), Actor: e.ActorPrincipalID,
			Source: e.ActorSource, Action: e.Action, Target: e.TargetPrincipalID, Project: e.Project, Outcome: e.Outcome}
		r.IP, _ = e.Metadata["ip"].(string)
		r.GroupID, _ = e.Metadata["group_id"].(string)
		if e.Action == "token.create" || e.Action == "token.revoke" {
			r.TokenID, _ = e.Metadata["id"].(string)
			if e.Action == "token.create" && r.TokenID == token {
				created = e.OccurredAt.UTC()
			}
		}
		rows = append(rows, r)
	}
	if created.IsZero() {
		t.Fatal("missing desktop token creation")
	}
	day := created.Format(time.DateOnly)
	// Group and token sequences can issue the same numeric resource ID.
	resource := func(id string) func(row) bool {
		return func(r row) bool { return r.TokenID == id || r.GroupID == id || r.Project == id }
	}
	cells := regexp.MustCompile(`<td>([^<]*)</td>`)
	fractions := regexp.MustCompile(`\.\d+Z`)
	for _, tc := range []struct {
		query string
		match func(row) bool
	}{
		{"", func(row) bool { return true }},
		{"from=" + day + "&to=" + day, func(r row) bool { return strings.HasPrefix(r.UTC, day) }},
		{"from=" + created.AddDate(0, 0, 2).Format(time.DateOnly), func(row) bool { return false }},
		{"to=" + created.AddDate(0, 0, -2).Format(time.DateOnly), func(row) bool { return false }},
		{"actor=" + actor, func(r row) bool { return r.Actor == actor }},
		{"target=" + target, func(r row) bool { return r.Target == target }},
		{"resource=" + token, resource(token)},
		{"resource=" + group, resource(group)},
		{"resource=docs", resource("docs")},
		{"action=token.create", func(r row) bool { return r.Action == "token.create" }},
		{"outcome=denied", func(r row) bool { return r.Outcome == "denied" }},
	} {
		t.Run("audit/"+tc.query, func(t *testing.T) {
			want := []row{}
			wantCSV := [][]string{dashboard.ManagedAuditColumns()}
			var wantHTML []string
			for _, r := range rows {
				if tc.match(r) {
					want = append(want, r)
					wantCSV = append(wantCSV, r.Cells())
					wantHTML = append(wantHTML, r.Cells()...)
				}
			}
			get := func(suffix string) string {
				t.Helper()
				body := web(path+suffix+"?"+tc.query, "", admin, 200).Body.String()
				// A timestamp fraction can coincide with a six-digit TOTP.
				public := fractions.ReplaceAllString(body, "Z")
				for _, secret := range append(secrets, "retired", "duplicate") {
					if strings.Contains(public, secret) {
						t.Fatalf("%s disclosed credentials or free-text reason", suffix)
					}
				}
				return body
			}
			var got []row
			decoder := json.NewDecoder(strings.NewReader(get("/export.json")))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&got); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("JSON audit mismatch: %d rows, want %d, error %v", len(got), len(want), err)
			}
			csvRows, err := csv.NewReader(strings.NewReader(get("/export.csv"))).ReadAll()
			if err != nil || !reflect.DeepEqual(csvRows, wantCSV) {
				t.Errorf("CSV audit mismatch: %d records, want %d, error %v", len(csvRows), len(wantCSV), err)
			}
			var gotHTML []string
			for _, m := range cells.FindAllStringSubmatch(get(""), -1) {
				gotHTML = append(gotHTML, html.UnescapeString(m[1]))
			}
			if !reflect.DeepEqual(gotHTML, wantHTML) {
				t.Errorf("HTML audit mismatch: %d cells, want %d", len(gotHTML), len(wantHTML))
			}
		})
	}
}
