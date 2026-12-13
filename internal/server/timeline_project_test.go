package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestHandleTimelineProjectScopeAndExplicitAllProjects(t *testing.T) {
	s := newServerTestStore(t)
	const sessionID = "http-shared-timeline"
	if err := s.CreateSessionWithOwnershipMode(sessionID, "alpha", t.TempDir(), store.SessionOwnershipShared); err != nil {
		t.Fatal(err)
	}
	metadataDB, err := sql.Open("sqlite", filepath.Join(s.DataDir(), "engram.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := metadataDB.Exec(`UPDATE sessions SET summary = ? WHERE id = ?`, "unique mixed-project summary", sessionID); err != nil {
		_ = metadataDB.Close()
		t.Fatal(err)
	}
	if err := metadataDB.Close(); err != nil {
		t.Fatal(err)
	}
	add := func(project, title string) int64 {
		t.Helper()
		id, err := s.AddObservation(store.AddObservationParams{
			SessionID: sessionID, Project: project, Type: "manual", Title: title, Content: "synthetic timeline content",
		})
		if err != nil {
			t.Fatalf("add %s: %v", title, err)
		}
		return id
	}
	add("alpha", "alpha before")
	add("beta", "beta before")
	focus := add("alpha", "alpha focus")
	add("beta", "beta after")
	add("alpha", "alpha after")

	h := New(s, 0).Handler()
	get := func(query string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode GET %s: %v body=%s", query, err, rec.Body.String())
		}
		return body
	}

	scoped := get(fmt.Sprintf("/timeline?observation_id=%d&project=alpha", focus))
	if scoped["session_info"] != nil {
		t.Errorf("scoped session_info = %#v, want null for mixed session", scoped["session_info"])
	}
	if scoped["total_in_range"] != float64(3) {
		t.Errorf("scoped total_in_range = %#v, want 3", scoped["total_in_range"])
	}
	for _, key := range []string{"before", "after"} {
		entries, ok := scoped[key].([]any)
		if !ok || len(entries) != 1 {
			t.Fatalf("scoped %s = %#v, want one entry", key, scoped[key])
		}
		entry := entries[0].(map[string]any)
		if entry["project"] != "alpha" {
			t.Errorf("scoped %s project = %#v, want alpha", key, entry["project"])
		}
		if entry["title"] == "beta before" || entry["title"] == "beta after" {
			t.Errorf("scoped %s contains foreign entry: %#v", key, entry)
		}
	}

	unscoped := get(fmt.Sprintf("/timeline?observation_id=%d&all_projects=true", focus))
	if unscoped["total_in_range"] != float64(5) {
		t.Errorf("all-project total_in_range = %#v, want 5", unscoped["total_in_range"])
	}
	if session, ok := unscoped["session_info"].(map[string]any); !ok || session["summary"] != "unique mixed-project summary" {
		t.Errorf("all-project session_info = %#v, want historical summary", unscoped["session_info"])
	}
	for key, titles := range map[string][]string{
		"before": {"alpha before", "beta before"},
		"after":  {"beta after", "alpha after"},
	} {
		entries, ok := unscoped[key].([]any)
		if !ok || len(entries) != len(titles) {
			t.Errorf("all-project %s = %#v, want %v", key, unscoped[key], titles)
			continue
		}
		for i, title := range titles {
			if entries[i].(map[string]any)["title"] != title {
				t.Errorf("all-project %s[%d] = %#v, want title %q", key, i, entries[i], title)
			}
		}
	}
}
