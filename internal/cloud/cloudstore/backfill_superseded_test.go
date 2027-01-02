package cloudstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// seedBackfillSupersededStore builds a fake-driver CloudStore whose journal
// holds entries in order and whose chunks already materialize the given
// existing entries. Thread 4951731160 sub-claims live in
// readMutationChunkBackfillCandidatesForRepair: a journal row skipped only
// because a newer materialized row exists must either provably preserve its
// replay effects or be reported as incomplete coverage, never silently
// counted as materialized.
func seedBackfillSupersededStore(t *testing.T, project string, journal []MutationEntry, existing []MutationEntry) *CloudStore {
	t.Helper()
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	state := newBackfillOrderDriver(start)
	state.disableClockRendezvous = true
	for _, entry := range existing {
		payload, _, err := materializedMutationBatchChunk([]MutationEntry{entry})
		if err != nil {
			t.Fatalf("materialize existing seed chunk: %v", err)
		}
		state.chunks = append(state.chunks, backfillOrderChunk{project: project, createdBy: "live-writer", stamp: start, payload: payload})
	}
	for _, entry := range journal {
		state.entries = append(state.entries, []driver.Value{project, entry.Entity, entry.EntityKey, entry.Op, string(entry.Payload)})
	}
	db := sql.OpenDB(state)
	t.Cleanup(func() { _ = db.Close() })
	return &CloudStore{db: db}
}

func TestBackfillSupersededSessionDeleteRecreateReportsIncompleteCoverage(t *testing.T) {
	const project = "proj-backfill-session-delete"
	deleteEntry := MutationEntry{Project: project, Entity: store.SyncEntitySession, EntityKey: "sess-1", Op: store.SyncOpDelete, Payload: json.RawMessage(`{"id":"sess-1","deleted":true}`)}
	recreateEntry := MutationEntry{Project: project, Entity: store.SyncEntitySession, EntityKey: "sess-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"id":"sess-1","directory":"/work","started_at":"2026-05-04T01:45:00Z"}`)}
	cs := seedBackfillSupersededStore(t, project, []MutationEntry{deleteEntry, recreateEntry}, []MutationEntry{recreateEntry})

	report, err := cs.BackfillMutationChunks(context.Background(), project, false)
	if !errors.Is(err, ErrMutationChunkBackfillIncompleteCoverage) {
		t.Fatalf("session delete superseded by recreation: err = %v (report %+v), want wrapped ErrMutationChunkBackfillIncompleteCoverage; the delete's prompt cascade must not be silently counted as materialized", err, report)
	}
}

func TestBackfillSupersededReviewAfterOmissionReportsIncompleteCoverage(t *testing.T) {
	const project = "proj-backfill-review-after"
	datedEntry := MutationEntry{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Title","content":"Body","scope":"project","review_after":"2027-01-02 15:04:05","created_at":"2026-05-04T01:49:52Z"}`)}
	undatedEntry := MutationEntry{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Title","content":"Body","scope":"project","created_at":"2026-05-04T01:49:52Z"}`)}
	cs := seedBackfillSupersededStore(t, project, []MutationEntry{datedEntry, undatedEntry}, []MutationEntry{undatedEntry})

	report, err := cs.BackfillMutationChunks(context.Background(), project, false)
	if !errors.Is(err, ErrMutationChunkBackfillIncompleteCoverage) {
		t.Fatalf("review_after omitted by superseding upsert: err = %v (report %+v), want wrapped ErrMutationChunkBackfillIncompleteCoverage; a fresh import would derive a default instead of keeping the dated value", err, report)
	}
}

// Thread 4951731160 follow-up: an explicit null in the superseding upsert
// must not count as preserving an older non-null value. Null decodes to nil
// for the importer's pointer fields and its update path keeps the existing
// value, so replaying both rows keeps the older value while skipping the
// older row imports NULL instead. Pinned directly for org (the reported
// example) and end-to-end through backfill repair for org and
// last_seen_at, both of which canonical signatures retain.
func TestSupersededSkipPreservesReplayNullOrg(t *testing.T) {
	older := mutationChunkJournalCandidate{entry: MutationEntry{Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"sync_id":"obs-1","org":"team"}`)}}
	newer := mutationChunkJournalCandidate{entry: MutationEntry{Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"sync_id":"obs-1","org":null}`)}}
	if supersededSkipPreservesReplay(older, newer) {
		t.Fatal("org=null in superseding upsert preserves org=team: replaying both rows keeps team (null decodes to nil and the importer keeps the existing org), skipping imports NULL")
	}
}

func TestBackfillSupersededNullLastSeenAtReportsIncompleteCoverage(t *testing.T) {
	const project = "proj-backfill-null-last-seen"
	olderEntry := MutationEntry{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Title","content":"Body","scope":"project","last_seen_at":"2026-05-04T02:00:00Z","created_at":"2026-05-04T01:49:52Z"}`)}
	newerEntry := MutationEntry{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Title","content":"Body","scope":"project","last_seen_at":null,"created_at":"2026-05-04T01:49:52Z"}`)}
	cs := seedBackfillSupersededStore(t, project, []MutationEntry{olderEntry, newerEntry}, []MutationEntry{newerEntry})

	report, err := cs.BackfillMutationChunks(context.Background(), project, false)
	if !errors.Is(err, ErrMutationChunkBackfillIncompleteCoverage) {
		t.Fatalf("last_seen_at null in superseding upsert: err = %v (report %+v), want wrapped ErrMutationChunkBackfillIncompleteCoverage; replaying both rows preserves last_seen_at (null decodes to nil and the importer keeps the existing value), while skipping the older row imports NULL", err, report)
	}
}

func TestBackfillSupersededNullOrgReportsIncompleteCoverage(t *testing.T) {
	const project = "proj-backfill-null-org"
	olderEntry := MutationEntry{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Title","content":"Body","scope":"project","org":"team","created_at":"2026-05-04T01:49:52Z"}`)}
	newerEntry := MutationEntry{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Title","content":"Body","scope":"project","org":null,"created_at":"2026-05-04T01:49:52Z"}`)}
	cs := seedBackfillSupersededStore(t, project, []MutationEntry{olderEntry, newerEntry}, []MutationEntry{newerEntry})

	report, err := cs.BackfillMutationChunks(context.Background(), project, false)
	if !errors.Is(err, ErrMutationChunkBackfillIncompleteCoverage) {
		t.Fatalf("org null in superseding upsert: err = %v (report %+v), want wrapped ErrMutationChunkBackfillIncompleteCoverage; replaying both rows preserves org=team (null decodes to nil and the importer keeps the existing org), while skipping the older row imports org as NULL", err, report)
	}
}

func TestBackfillSupersededPreservingSkipStillCountsMaterialized(t *testing.T) {
	const project = "proj-backfill-superseded-safe"
	oldEntry := MutationEntry{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Old title","content":"Old content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`)}
	newEntry := MutationEntry{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Live title","content":"Live content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`)}
	cs := seedBackfillSupersededStore(t, project, []MutationEntry{oldEntry, newEntry}, []MutationEntry{newEntry})

	report, err := cs.BackfillMutationChunks(context.Background(), project, false)
	if err != nil {
		t.Fatalf("preserving superseded skip: err = %v, want nil", err)
	}
	if report.AlreadyMaterialized != 2 || report.ChunksPlanned != 0 {
		t.Fatalf("preserving superseded skip: report = %+v, want AlreadyMaterialized=2 ChunksPlanned=0", report)
	}
}
