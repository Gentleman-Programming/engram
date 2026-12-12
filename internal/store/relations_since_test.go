package store

import (
	"testing"
	"time"
)

// TestScanProject_SinceIncludesSameUTCDayObservations guards #2501: a --since
// instant on the current UTC day must not exclude observations created after
// that instant. The bound is compared as text against created_at, so it has to
// use the stored layout ("2006-01-02 15:04:05"), not RFC3339 ("...T...Z").
func TestScanProject_SinceIncludesSameUTCDayObservations(t *testing.T) {
	s, _, _ := setupScanStore(t)

	since := time.Now().UTC().Add(-1 * time.Hour)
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
	s, _, _ := setupScanStore(t)

	result, err := s.ScanProject(ScanOptions{
		Project:   "scan-proj",
		Since:     time.Now().UTC().Add(1 * time.Hour),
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
	s, alphaSync1, alphaSync2, _ := setupTwoProjectStore(t)
	insertRelationWithStatus(t, s, alphaSync1, alphaSync2, "pending")

	items, err := s.ListRelations(ListRelationsOptions{
		Project:   "alpha",
		SinceTime: time.Now().UTC().Add(-1 * time.Hour),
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
		SinceTime: time.Now().UTC().Add(-1 * time.Hour),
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
	s, alphaSync1, alphaSync2, _ := setupTwoProjectStore(t)
	insertRelationWithStatus(t, s, alphaSync1, alphaSync2, "pending")

	items, err := s.ListRelations(ListRelationsOptions{
		Project:   "alpha",
		SinceTime: time.Now().UTC().Add(1 * time.Hour),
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
	s, alphaSync1, alphaSync2, _ := setupTwoProjectStore(t)
	insertRelationWithStatus(t, s, alphaSync1, alphaSync2, "pending")
	if _, err := s.db.Exec(`UPDATE memory_relations SET created_at = '2026-01-02 03:04:05'`); err != nil {
		t.Fatalf("pin created_at: %v", err)
	}

	for _, tc := range []struct {
		name  string
		since time.Time
		want  int
	}{
		{name: "same second", since: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), want: 1},
		{name: "next second", since: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC), want: 0},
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
