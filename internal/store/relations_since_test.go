package store

import (
	"testing"
	"time"
)

// Keep both one-hour bounds on the fixture's UTC day even when tests run
// around midnight. Crossing a date boundary would hide the bug in #2501.
func setupSinceScan(t *testing.T) (*Store, time.Time) {
	t.Helper()
	s, first, second := setupScanStore(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	result, err := s.db.Exec(`UPDATE observations SET created_at = ? WHERE sync_id IN (?, ?)`, at.Format(time.DateTime), first, second)
	if err != nil {
		t.Fatalf("pin observation timestamps: %v", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 2 {
		t.Fatalf("expected two pinned observations, got %d (err=%v)", n, err)
	}
	return s, at
}

func setupSinceRelation(t *testing.T) (*Store, time.Time) {
	t.Helper()
	s, alphaSync1, alphaSync2, _ := setupTwoProjectStore(t)
	relationSyncID := insertRelationWithStatus(t, s, alphaSync1, alphaSync2, "pending")
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	result, err := s.db.Exec(`UPDATE memory_relations SET created_at = ? WHERE sync_id = ?`, at.Format(time.DateTime), relationSyncID)
	if err != nil {
		t.Fatalf("pin relation timestamp: %v", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("expected one pinned relation, got %d (err=%v)", n, err)
	}
	return s, at
}

func TestScanProject_SinceIncludesSameUTCDayObservations(t *testing.T) {
	s, at := setupSinceScan(t)

	since := at.Add(-time.Hour)
	result, err := s.ScanProject(ScanOptions{
		Project:   "scan-proj",
		Since:     since,
		Apply:     false,
		MaxInsert: 100,
	})
	if err != nil {
		t.Fatalf("ScanProject with same-UTC-day Since: %v", err)
	}
	if result.Inspected != 2 {
		t.Fatalf("expected both same-UTC-day observations to be inspected with Since=%s; got %d",
			since.Format(time.RFC3339), result.Inspected)
	}
}

// TestScanProject_SinceExcludesEarlierObservations guards the other side of
// #2501: the same bound must still exclude rows created before it.
func TestScanProject_SinceExcludesEarlierObservations(t *testing.T) {
	s, at := setupSinceScan(t)

	result, err := s.ScanProject(ScanOptions{
		Project:   "scan-proj",
		Since:     at.Add(time.Hour),
		Apply:     false,
		MaxInsert: 100,
	})
	if err != nil {
		t.Fatalf("ScanProject with future Since: %v", err)
	}
	if result.Inspected != 0 {
		t.Errorf("expected a future Since to inspect nothing; got %d", result.Inspected)
	}
}

// TestListRelations_SinceTimeIncludesSameUTCDayRelations covers the second
// SinceTime comparison named in #2501 (buildRelationsQuery).
func TestListRelations_SinceTimeIncludesSameUTCDayRelations(t *testing.T) {
	s, at := setupSinceRelation(t)
	since := at.Add(-time.Hour)

	items, err := s.ListRelations(ListRelationsOptions{
		Project:   "alpha",
		SinceTime: since,
		Limit:     50,
	})
	if err != nil {
		t.Fatalf("ListRelations with same-UTC-day SinceTime: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected the same-UTC-day relation to be listed; got %d", len(items))
	}

	total, err := s.CountRelations(ListRelationsOptions{
		Project:   "alpha",
		SinceTime: since,
	})
	if err != nil {
		t.Fatalf("CountRelations with same-UTC-day SinceTime: %v", err)
	}
	if total != 1 {
		t.Errorf("expected CountRelations to agree with ListRelations; got %d", total)
	}
}

// TestListRelations_SinceTimeExcludesEarlierRelations guards the exclusion side
// for the relation listing bound.
func TestListRelations_SinceTimeExcludesEarlierRelations(t *testing.T) {
	s, at := setupSinceRelation(t)

	items, err := s.ListRelations(ListRelationsOptions{
		Project:   "alpha",
		SinceTime: at.Add(time.Hour),
		Limit:     50,
	})
	if err != nil {
		t.Fatalf("ListRelations with future SinceTime: %v", err)
	}
	if len(items) != 0 {
		t.Errorf("expected a future SinceTime to list nothing; got %d", len(items))
	}
}

// TestListRelations_SinceTimeIncludesRowStoredWithoutFraction pins the bound
// layout against the datetime('now') column default: a relation stored as a
// whole second must satisfy `created_at >= bound` for that same second.
func TestListRelations_SinceTimeIncludesRowStoredWithoutFraction(t *testing.T) {
	s, at := setupSinceRelation(t)

	for _, tc := range []struct {
		name  string
		since time.Time
		want  int
	}{
		{name: "same second", since: at, want: 1},
		{name: "one nanosecond later", since: at.Add(time.Nanosecond), want: 0},
		{name: "next second", since: at.Add(time.Second), want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, err := s.ListRelations(ListRelationsOptions{Project: "alpha", SinceTime: tc.since, Limit: 50})
			if err != nil {
				t.Fatalf("ListRelations: %v", err)
			}
			if len(items) != tc.want {
				t.Fatalf("relations listed = %d, want %d", len(items), tc.want)
			}
		})
	}
}
