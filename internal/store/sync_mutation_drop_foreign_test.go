package store

import (
	"database/sql"
	"testing"
)

func seedForeignTargetWithMutations(t *testing.T, s *Store, targetKey string, mutations []struct {
	entityKey   string
	project     string
	ackedAtSQL  string
	disposition string
}) {
	t.Helper()
	if _, err := s.DB().Exec(`INSERT INTO sync_state (target_key, lifecycle, updated_at) VALUES (?, 'idle', datetime('now'))`, targetKey); err != nil {
		t.Fatalf("seed foreign target %q: %v", targetKey, err)
	}
	for _, m := range mutations {
		ackedSQL := "NULL"
		if m.ackedAtSQL != "" {
			ackedSQL = m.ackedAtSQL
		}
		disposition := m.disposition
		if disposition == "" {
			disposition = SyncMutationDispositionPending
		}
		_, err := s.DB().Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project, acked_at, disposition) VALUES (?, ?, ?, ?, '{}', ?, ?, `+ackedSQL+`, ?)`,
			targetKey, SyncEntityObservation, m.entityKey, SyncOpUpsert, SyncSourceLocal, m.project, disposition)
		if err != nil {
			t.Fatalf("seed mutation %q on %q: %v", m.entityKey, targetKey, err)
		}
	}
}

func TestDropForeignSyncTargetMutationsDiscardsAndRemovesState(t *testing.T) {
	s := newTestStore(t)
	if err := s.EnrollProject("valid"); err != nil {
		t.Fatalf("enroll valid project: %v", err)
	}
	seedForeignTargetWithMutations(t, s, "satellite:legacy", []struct {
		entityKey   string
		project     string
		ackedAtSQL  string
		disposition string
	}{
		{entityKey: "legacy-a", project: "joker"},
		{entityKey: "legacy-b", project: "devops"},
	})

	planned, err := s.DropForeignSyncTargetMutations(false, "")
	if err != nil {
		t.Fatalf("plan drop: %v", err)
	}
	if planned.Applied || len(planned.Actions) != 1 || planned.Actions[0].DroppedMutations != 2 || planned.Actions[0].RetainedEnrolled != 0 || !planned.Actions[0].StateRemoved {
		t.Fatalf("plan=%+v", planned)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_state WHERE target_key = 'satellite:legacy'`); got != 1 {
		t.Fatalf("plan changed foreign targets: %d", got)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations WHERE disposition = 'discarded'`); got != 0 {
		t.Fatalf("plan discarded mutations: %d", got)
	}

	applied, err := s.DropForeignSyncTargetMutations(true, "")
	if err != nil {
		t.Fatalf("apply drop: %v", err)
	}
	if !applied.Applied || len(applied.Actions) != 1 || applied.Actions[0].DroppedMutations != 2 || !applied.Actions[0].StateRemoved {
		t.Fatalf("applied=%+v", applied)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_state WHERE target_key = 'satellite:legacy'`); got != 0 {
		t.Fatalf("foreign state row survived apply: %d", got)
	}
	// The journal is append-only forensics: rows survive, retargeted to the
	// reserved inbox target and terminal-discarded with the audit reason.
	var discarded int
	var ackedAt, dispositionAt sql.NullString
	var reason, evidence string
	if err := s.DB().QueryRow(`SELECT COUNT(*), MAX(acked_at), MAX(disposition_at), MAX(disposition_reason), MAX(disposition_evidence) FROM sync_mutations WHERE entity_key IN ('legacy-a', 'legacy-b') AND disposition = 'discarded'`).Scan(&discarded, &ackedAt, &dispositionAt, &reason, &evidence); err != nil {
		t.Fatalf("read discarded rows: %v", err)
	}
	if discarded != 2 || !ackedAt.Valid || !dispositionAt.Valid || reason != "unenrolled_project_drop" || evidence == "" {
		t.Fatalf("discarded rows=%d ack=%v at=%v reason=%q evidence=%q", discarded, ackedAt, dispositionAt, reason, evidence)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations WHERE entity_key IN ('legacy-a', 'legacy-b') AND target_key = 'cloud:inbox'`); got != 2 {
		t.Fatalf("discarded rows were not moved to the inbox target: %d", got)
	}
}

func TestDropForeignSyncTargetMutationsKeepsEnrolledPending(t *testing.T) {
	s := newTestStore(t)
	if err := s.EnrollProject("valid"); err != nil {
		t.Fatalf("enroll valid project: %v", err)
	}
	seedForeignTargetWithMutations(t, s, "satellite:mixed", []struct {
		entityKey   string
		project     string
		ackedAtSQL  string
		disposition string
	}{
		{entityKey: "deliverable", project: "valid"},
		{entityKey: "noise", project: "scratch-dir"},
	})

	applied, err := s.DropForeignSyncTargetMutations(true, "")
	if err != nil {
		t.Fatalf("apply drop: %v", err)
	}
	if len(applied.Actions) != 1 || applied.Actions[0].DroppedMutations != 1 || applied.Actions[0].RetainedEnrolled != 1 || applied.Actions[0].StateRemoved {
		t.Fatalf("applied=%+v", applied)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_state WHERE target_key = 'satellite:mixed'`); got != 1 {
		t.Fatalf("state row removed while enrolled mutations are pending: %d", got)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations WHERE entity_key = 'deliverable' AND disposition = 'pending' AND acked_at IS NULL`); got != 1 {
		t.Fatalf("enrolled pending mutation was dropped: %d", got)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations WHERE entity_key = 'noise' AND disposition = 'discarded'`); got != 1 {
		t.Fatalf("unenrolled mutation was not discarded: %d", got)
	}
}

func TestDropForeignSyncTargetMutationsRemovesInertRows(t *testing.T) {
	s := newTestStore(t)
	seedForeignTargetWithMutations(t, s, "satellite:inert", []struct {
		entityKey   string
		project     string
		ackedAtSQL  string
		disposition string
	}{
		{entityKey: "old-quarantined", project: "joker", ackedAtSQL: "datetime('now')", disposition: SyncMutationDispositionQuarantined},
	})

	applied, err := s.DropForeignSyncTargetMutations(true, "")
	if err != nil {
		t.Fatalf("apply drop: %v", err)
	}
	if len(applied.Actions) != 1 || applied.Actions[0].DroppedMutations != 0 || !applied.Actions[0].StateRemoved || !applied.Applied {
		t.Fatalf("applied=%+v", applied)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_state WHERE target_key = 'satellite:inert'`); got != 0 {
		t.Fatalf("inert foreign state row survived: %d", got)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations WHERE entity_key = 'old-quarantined'`); got != 1 {
		t.Fatalf("forensic row was deleted: %d", got)
	}
}

func TestDropForeignSyncTargetMutationsProjectFilterAndClosedSet(t *testing.T) {
	s := newTestStore(t)
	seedForeignTargetWithMutations(t, s, "cloud:legacy-one", []struct {
		entityKey   string
		project     string
		ackedAtSQL  string
		disposition string
	}{
		{entityKey: "one-a", project: "joker"},
	})
	seedForeignTargetWithMutations(t, s, "cloud:legacy-two", []struct {
		entityKey   string
		project     string
		ackedAtSQL  string
		disposition string
	}{
		{entityKey: "two-a", project: "devops"},
	})
	// The legacy cloud target row is seeded by the store migration itself;
	// only its mutation needs seeding here.
	if _, err := s.DB().Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, '{}', ?, ?)`,
		DefaultSyncTargetKey, SyncEntityObservation, "core-a", SyncOpUpsert, SyncSourceLocal, "joker"); err != nil {
		t.Fatalf("seed core mutation: %v", err)
	}
	closedSetBefore := scalarInt(t, s, `SELECT COUNT(*) FROM sync_state WHERE target_key IN (?, ?, ?)`, DefaultSyncTargetKey, SyncInboxTargetKey, LocalChunkTargetKey)

	applied, err := s.DropForeignSyncTargetMutations(true, "legacy-one")
	if err != nil {
		t.Fatalf("apply targeted drop: %v", err)
	}
	if len(applied.Actions) != 1 || applied.Actions[0].TargetKey != "cloud:legacy-one" || applied.Actions[0].DroppedMutations != 1 {
		t.Fatalf("targeted applied=%+v", applied)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_state WHERE target_key = 'cloud:legacy-two'`); got != 1 {
		t.Fatalf("project filter touched other foreign targets: %d", got)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations WHERE target_key = 'cloud' AND disposition = 'pending'`); got != 1 {
		t.Fatalf("drop touched the legitimate legacy cloud target: %d", got)
	}

	// Without the filter, the remaining foreign target is dropped and the
	// reserved/legitimate targets (cloud, cloud:inbox, local) are untouched.
	if _, err := s.DropForeignSyncTargetMutations(true, ""); err != nil {
		t.Fatalf("apply unfiltered drop: %v", err)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_state WHERE target_key LIKE 'cloud:legacy%'`); got != 0 {
		t.Fatalf("foreign state rows survived unfiltered drop: %d", got)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_state WHERE target_key IN (?, ?, ?)`, DefaultSyncTargetKey, SyncInboxTargetKey, LocalChunkTargetKey); got != closedSetBefore {
		t.Fatalf("closed-set targets changed: before=%d after=%d", closedSetBefore, got)
	}
}
