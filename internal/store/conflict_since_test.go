package store

import (
	"fmt"
	"testing"
	"time"
)

// Import one observation and one relation per timestamp so all three readers
// see the same mixture of historical, local and imported values.
func importSinceFixtures(t *testing.T, stamps ...string) (*Store, []Observation) {
	t.Helper()
	source, _ := scanPageStore(t, len(stamps))
	backup, err := source.Export()
	if err != nil {
		t.Fatal(err)
	}
	for i, stamp := range stamps {
		obs := &backup.Observations[i]
		obs.CreatedAt = stamp
		backup.Relations = append(backup.Relations, BackupRelation{
			SyncID: fmt.Sprintf("rel-%d", i), SourceID: obs.SyncID, TargetID: backup.Observations[(i+1)%len(stamps)].SyncID,
			Relation: "pending", JudgmentStatus: "pending", CreatedAt: stamp, UpdatedAt: obs.UpdatedAt,
		})
	}
	s := newTestStore(t)
	if _, err := s.Import(backup); err != nil {
		t.Fatal(err)
	}
	got, err := s.Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Observations) != len(stamps) || len(got.Relations) != len(stamps) {
		t.Fatal("incomplete backup round trip")
	}
	for i, obs := range got.Observations {
		if obs.CreatedAt != stamps[i] {
			t.Fatalf("observation %d re-exported as %q, want %q", i, obs.CreatedAt, stamps[i])
		}
	}
	byID := make(map[string]string)
	for _, rel := range got.Relations {
		byID[rel.SyncID] = rel.CreatedAt
	}
	for _, rel := range backup.Relations {
		if value, ok := byID[rel.SyncID]; !ok || value != rel.CreatedAt {
			t.Fatalf("relation %s re-exported as %q, want %q", rel.SyncID, value, rel.CreatedAt)
		}
	}
	return s, got.Observations
}

func TestConflictSinceMixedImport(t *testing.T) {
	s, _ := importSinceFixtures(t, "2026-12-12T21:51:34Z", "2026-12-12 21:51:35")
	for _, tc := range []struct {
		bound string
		want  int
	}{
		{"2026-12-12T20:51:36Z", 2},
		{"2026-12-12T22:51:36Z", 0},
		{"2026-12-12T16:51:34-05:00", 2},
		{"2026-12-12T21:51:34.000000001Z", 1},
	} {
		t.Run(tc.bound, func(t *testing.T) {
			since, err := time.Parse(time.RFC3339Nano, tc.bound)
			if err != nil {
				t.Fatal(err)
			}
			scan := scanPage(t, s, ScanOptions{Project: "scan-page", Since: since})
			opts := ListRelationsOptions{Project: "scan-page", SinceTime: since}
			items, err := s.ListRelations(opts)
			if err != nil {
				t.Fatal(err)
			}
			count, err := s.CountRelations(opts)
			if err != nil {
				t.Fatal(err)
			}
			if scan.Inspected != tc.want || len(items) != tc.want || count != tc.want {
				t.Fatalf("scan/list/count = %d/%d/%d, want %d each", scan.Inspected, len(items), count, tc.want)
			}
		})
	}
}

func TestConflictSinceBeforePagination(t *testing.T) {
	s, obs := importSinceFixtures(t,
		"unreadable",
		"2026-12-13T00:30:00+02:00",           // previous UTC day
		"2026-12-12T22:00:00.000000001-02:00", // midnight UTC + 1 ns
		"2026-12-12 23:59:59.999999999",
		"2026-12-13", // midnight UTC
		"2026-12-13 00:00:00.120000000",
		"",
	)
	since := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	first := scanPage(t, s, ScanOptions{Project: "scan-page", Since: since, Limit: 1})
	if first.Inspected != 1 || first.NextCursor == nil || *first.NextCursor != obs[2].ID {
		t.Fatalf("first filtered page: %+v", first)
	}
	last := scanPage(t, s, ScanOptions{Project: "scan-page", Since: since, Limit: 2, Cursor: *first.NextCursor})
	if last.Inspected != 2 || last.NextCursor != nil {
		t.Fatalf("last filtered page: %+v", last)
	}

	// Retain the existing descending text order among qualifying rows.
	for offset, index := range []int{5, 4, 2} {
		opts := ListRelationsOptions{Status: "pending", SinceTime: since, Offset: offset, Limit: 1}
		items, err := s.ListRelations(opts)
		if err != nil {
			t.Fatal(err)
		}
		count, err := s.CountRelations(opts)
		if err != nil {
			t.Fatal(err)
		}
		if count != 3 || len(items) != 1 || items[0].SourceID != obs[index].SyncID {
			t.Fatalf("offset %d: items=%+v count=%d", offset, items, count)
		}
	}
	scan, err := s.ScanAllProjects(ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	items, err := s.ListRelations(ListRelationsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	count, err := s.CountRelations(ListRelationsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if scan.Inspected != len(obs) || len(items) != len(obs) || count != len(obs) {
		t.Fatalf("unfiltered scan/list/count = %d/%d/%d", scan.Inspected, len(items), count)
	}
}
