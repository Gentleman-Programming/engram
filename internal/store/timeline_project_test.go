package store

import (
	"strings"
	"testing"
)

func addTimelineProjectObservation(t *testing.T, s *Store, sessionID, project, title string) int64 {
	t.Helper()
	id, err := s.AddObservation(AddObservationParams{
		SessionID: sessionID,
		Project:   project,
		Type:      "manual",
		Title:     title,
		Content:   "timeline fixture content",
	})
	if err != nil {
		t.Fatalf("add observation %q: %v", title, err)
	}
	return id
}

func TestTimelineForProjectIsolatesNeighborsCountsAndMixedSessionMetadata(t *testing.T) {
	s := newTestStore(t)
	const sessionID = "shared-timeline-projects"
	if err := s.CreateSessionWithOwnershipMode(sessionID, "alpha", t.TempDir(), SessionOwnershipShared); err != nil {
		t.Fatal(err)
	}
	summary := "unique mixed-project summary"
	if _, err := s.db.Exec(`UPDATE sessions SET summary = ? WHERE id = ?`, summary, sessionID); err != nil {
		t.Fatal(err)
	}

	farBefore := addTimelineProjectObservation(t, s, sessionID, "alpha", "alpha before")
	deletedForeign := addTimelineProjectObservation(t, s, sessionID, "beta", "deleted beta before")
	foreignBefore := addTimelineProjectObservation(t, s, sessionID, "beta", "beta before")
	focus := addTimelineProjectObservation(t, s, sessionID, "ALPHA", "alpha focus")
	foreignAfter := addTimelineProjectObservation(t, s, sessionID, "beta", "beta after")
	nearAfter := addTimelineProjectObservation(t, s, sessionID, "alpha", "alpha after")
	addTimelineProjectObservation(t, s, sessionID, "alpha", "alpha far after")
	if _, err := s.db.Exec(`UPDATE observations SET deleted_at = datetime('now') WHERE id = ?`, deletedForeign); err != nil {
		t.Fatal(err)
	}

	project := "alpha"
	got, err := s.TimelineForProject(focus, &project, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Before) != 1 || got.Before[0].ID != farBefore {
		t.Errorf("before = %#v, want nearest active alpha observation #%d (foreign #%d is deleted)", got.Before, farBefore, foreignBefore)
	}
	if len(got.After) != 1 || got.After[0].ID != nearAfter {
		t.Errorf("after = %#v, want nearest alpha observation #%d (foreign #%d precedes it)", got.After, nearAfter, foreignAfter)
	}
	if got.TotalInRange != 4 {
		t.Errorf("total_in_range = %d, want 4 active alpha observations including focus", got.TotalInRange)
	}
	if got.SessionInfo != nil {
		t.Errorf("session_info = %#v, want nil for mixed-project session with summary %q", got.SessionInfo, summary)
	}

	if _, err := s.TimelineForProject(foreignAfter, &project, 1, 1); err == nil || !strings.Contains(err.Error(), "not found in resolved project") {
		t.Errorf("foreign focus error = %v, want project mismatch", err)
	}
	blankProject := ""
	if _, err := s.TimelineForProject(focus, &blankProject, 1, 1); err == nil {
		t.Error("blank scoped project unexpectedly broadened the timeline")
	}

	unscoped, err := s.Timeline(focus, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(unscoped.Before) != 1 || unscoped.Before[0].ID != foreignBefore || len(unscoped.After) != 1 || unscoped.After[0].ID != foreignAfter {
		t.Errorf("unscoped neighbors = (%#v, %#v), want nearest active observations across projects", unscoped.Before, unscoped.After)
	}
	if unscoped.TotalInRange != 6 {
		t.Errorf("unscoped total_in_range = %d, want 6 active observations", unscoped.TotalInRange)
	}
	if unscoped.SessionInfo == nil || unscoped.SessionInfo.Summary == nil || *unscoped.SessionInfo.Summary != summary {
		t.Errorf("unscoped session_info = %#v, want legacy session metadata and summary", unscoped.SessionInfo)
	}
}

func TestTimelineForProjectKeepsMetadataForSingleProjectSession(t *testing.T) {
	s := newTestStore(t)
	const sessionID = "single-timeline-project"
	if err := s.CreateSessionWithOwnershipMode(sessionID, "alpha", t.TempDir(), SessionOwnershipShared); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET summary = ? WHERE id = ?`, "single project summary", sessionID); err != nil {
		t.Fatal(err)
	}
	first := addTimelineProjectObservation(t, s, sessionID, "Alpha", "first alpha")
	focus := addTimelineProjectObservation(t, s, sessionID, "alpha", "focus alpha")
	last := addTimelineProjectObservation(t, s, sessionID, "ALPHA", "last alpha")

	project := "alpha"
	got, err := s.TimelineForProject(focus, &project, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Before) != 1 || got.Before[0].ID != first || len(got.After) != 1 || got.After[0].ID != last {
		t.Fatalf("neighbors = (%#v, %#v), want project case variants around focus", got.Before, got.After)
	}
	if got.TotalInRange != 3 || got.SessionInfo == nil || got.SessionInfo.Project != "alpha" || got.SessionInfo.Summary == nil || *got.SessionInfo.Summary != "single project summary" {
		t.Fatalf("single-project timeline metadata = (total %d, session %#v), want retained session metadata", got.TotalInRange, got.SessionInfo)
	}
}

func TestTimelineForProjectHidesMetadataForMismatchedSessionOwnerAndUnknownObservation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, s *Store, sessionID string)
	}{
		{
			name: "session owner differs",
			mutate: func(t *testing.T, s *Store, sessionID string) {
				if _, err := s.db.Exec(`UPDATE sessions SET project = 'beta' WHERE id = ?`, sessionID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unknown observation project",
			mutate: func(t *testing.T, s *Store, sessionID string) {
				if _, err := s.db.Exec(`INSERT INTO observations (session_id, type, title, content, project, scope) VALUES (?, 'manual', 'unknown project', 'fixture', NULL, 'project')`, sessionID); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			const sessionID = "timeline-project-metadata"
			if err := s.CreateSessionWithOwnershipMode(sessionID, "alpha", t.TempDir(), SessionOwnershipShared); err != nil {
				t.Fatal(err)
			}
			focus := addTimelineProjectObservation(t, s, sessionID, "alpha", "focus")
			tc.mutate(t, s, sessionID)

			project := "alpha"
			got, err := s.TimelineForProject(focus, &project, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			if got.SessionInfo != nil {
				t.Errorf("session_info = %#v, want nil", got.SessionInfo)
			}
		})
	}
}
