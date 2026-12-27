package store

import "testing"

func TestObservationsByTopicKey(t *testing.T) {
	s := newTestStore(t)
	for _, session := range []struct{ id, project string }{{"s-alpha", "alpha"}, {"s-beta", "beta"}} {
		if err := s.CreateSession(session.id, session.project, t.TempDir()); err != nil {
			t.Fatalf("CreateSession(%s): %v", session.id, err)
		}
	}
	add := func(session, project, scope, topic, title string) int64 {
		t.Helper()
		id, err := s.AddObservation(AddObservationParams{
			SessionID: session, Project: project, Scope: scope, TopicKey: topic,
			Type: "decision", Title: title, Content: title + " content",
		})
		if err != nil {
			t.Fatalf("AddObservation(%s): %v", title, err)
		}
		return id
	}

	first := add("s-alpha", "alpha", "project", "area/x", "first")
	revised := add("s-alpha", "alpha", "project", "area/x", "second")
	if revised != first {
		t.Fatalf("saving the same topic key should revise #%d, got #%d", first, revised)
	}
	personal := add("s-alpha", "alpha", "personal", "area/x", "personal")
	add("s-beta", "beta", "project", "area/x", "other project")

	tests := []struct {
		name    string
		project string
		topic   string
		wantIDs []int64
	}{
		{name: "one row per scope, newest first", project: "alpha", topic: "area/x", wantIDs: []int64{personal, first}},
		{name: "project name is case-insensitive", project: "ALPHA", topic: "area/x", wantIDs: []int64{personal, first}},
		{name: "other project only", project: "beta", topic: "area/x", wantIDs: nil},
		{name: "unknown topic", project: "alpha", topic: "area/none", wantIDs: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := s.ObservationsByTopicKey(tt.project, tt.topic)
			if err != nil {
				t.Fatalf("ObservationsByTopicKey: %v", err)
			}
			if tt.project == "beta" {
				if len(got) != 1 || got[0].Title != "other project" {
					t.Fatalf("beta: got %+v", got)
				}
				return
			}
			if len(got) != len(tt.wantIDs) {
				t.Fatalf("got %d rows, want %d", len(got), len(tt.wantIDs))
			}
			for i, id := range tt.wantIDs {
				if got[i].ID != id {
					t.Fatalf("row %d is #%d, want #%d", i, got[i].ID, id)
				}
			}
		})
	}

	t.Run("deleted rows are left out", func(t *testing.T) {
		if err := s.DeleteObservation(personal, false); err != nil {
			t.Fatalf("DeleteObservation: %v", err)
		}
		got, err := s.ObservationsByTopicKey("alpha", "area/x")
		if err != nil {
			t.Fatalf("ObservationsByTopicKey: %v", err)
		}
		if len(got) != 1 || got[0].ID != first {
			t.Fatalf("got %+v", got)
		}
	})
}
