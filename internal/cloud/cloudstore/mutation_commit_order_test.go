package cloudstore

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
)

// Return the waiting backend, or zero if the writer committed.
func waitForWriter(t *testing.T, ctx context.Context, cs *CloudStore, lockType string, blocker int, done <-chan struct{}) int {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return 0
		case <-ctx.Done():
			t.Fatalf("waiting for writer behind backend %d: %v", blocker, ctx.Err())
		case <-tick.C:
			var pid int
			if err := cs.db.QueryRowContext(ctx, `
				SELECT COALESCE(MAX(pid), 0) FROM pg_locks
				WHERE locktype = $2 AND NOT granted
				AND pid IN (SELECT pid FROM pg_stat_activity WHERE `+fixtureActivityWhere+`)
				AND $1 = ANY(pg_blocking_pids(pid))`, blocker, lockType).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if pid != 0 {
				return pid
			}
		}
	}
}

func TestMutationCommitOrderBeforeAppend(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	for _, first := range []string{"InsertMutationBatch", "WriteChunk"} {
		t.Run(first, func(t *testing.T) {
			cs := openIsolatedCloudStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), lockOrderOperationTimeout)
			var writers sync.WaitGroup
			defer writers.Wait()
			defer cancel()

			// A must wait for this uncommitted unique key during session indexing.
			gate, err := cs.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gate.Rollback() }()
			var gatePID int
			if err := gate.QueryRowContext(ctx, `
				INSERT INTO cloud_project_sessions (project_name, session_id)
				VALUES ('alpha', 's') RETURNING pg_backend_pid()`).Scan(&gatePID); err != nil {
				t.Fatal(err)
			}
			session := func(project string) MutationEntry {
				return MutationEntry{Project: project, Entity: "session", EntityKey: "s", Op: "upsert",
					Payload: []byte(`{"id":"s","directory":"/work","started_at":"2026-05-04T09:00:00Z"}`)}
			}
			aDone := make(chan struct{})
			var aErr error
			writers.Go(func() {
				defer close(aDone)
				if first == "WriteChunk" {
					payload := []byte(`{"sessions":[{"id":"s"}]}`)
					aErr = cs.WriteChunk(ctx, "alpha", chunkIDFromPayload(payload), "tester", "", payload)
				} else {
					_, aErr = cs.InsertMutationBatch(ctx, []MutationEntry{session("alpha")})
				}
			})
			aPID := waitForWriter(t, ctx, cs, "transactionid", gatePID, aDone)
			if aPID == 0 {
				t.Fatalf("A returned before session indexing: %v", aErr)
			}

			// B materializes in project order but must append in input order.
			bDone := make(chan struct{})
			var seqs []int64
			var bErr error
			writers.Go(func() {
				defer close(bDone)
				seqs, bErr = cs.InsertMutationBatch(ctx, []MutationEntry{session("zeta"), session("beta")})
			})
			if pid := waitForWriter(t, ctx, cs, "advisory", aPID, bDone); pid != 0 {
				t.Fatalf("unrelated B (%d) blocked behind A (%d) before journal append", pid, aPID)
			}
			if bErr != nil {
				t.Fatal(bErr)
			}
			rows, more, cursor, err := cs.ListMutationsSince(ctx, 0, 10, nil)
			if err != nil || more || len(rows) != 2 || rows[0].Project != "zeta" || rows[1].Project != "beta" ||
				!reflect.DeepEqual(seqs, []int64{rows[0].Seq, rows[1].Seq}) || cursor != seqs[1] {
				t.Fatalf("B before release: seqs=%v rows=%+v more=%v cursor=%d err=%v", seqs, rows, more, cursor, err)
			}
			if err := gate.Rollback(); err != nil {
				t.Fatal(err)
			}
			writers.Wait()
			if aErr != nil {
				t.Fatal(aErr)
			}
			rows, more, _, err = cs.ListMutationsSince(ctx, cursor, 10, nil)
			if err != nil || more || len(rows) != 1 || rows[0].Project != "alpha" {
				t.Fatalf("A after release: rows=%+v more=%v err=%v", rows, more, err)
			}
		})
	}
}

func TestMutationCommitOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	for _, first := range []string{"InsertMutationBatch", "WriteChunk"} {
		t.Run(first, func(t *testing.T) {
			cs := openIsolatedCloudStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), lockOrderOperationTimeout)
			var writers sync.WaitGroup
			defer writers.Wait()
			defer cancel()

			// Stop A after sequence allocation but before commit. The two-int
			// gate belongs only to this fixture, not to the production writers.
			if _, err := cs.db.ExecContext(ctx, `
				CREATE FUNCTION pause_first_insert() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					PERFORM pg_advisory_xact_lock(hashtext(current_schema()), 1);
					RETURN NEW;
				END $$;
				CREATE TRIGGER pause_first_insert AFTER INSERT ON cloud_mutations
				FOR EACH ROW WHEN (NEW.project = 'alpha') EXECUTE FUNCTION pause_first_insert();
			`); err != nil {
				t.Fatal(err)
			}
			gate, err := cs.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gate.Rollback() }()
			var gatePID int
			if err := gate.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM pg_advisory_xact_lock(hashtext(current_schema()), 1)`).Scan(&gatePID); err != nil {
				t.Fatal(err)
			}

			batch := func(project string) ([]int64, error) {
				return cs.InsertMutationBatch(ctx, []MutationEntry{{
					Project: project, Entity: "session", EntityKey: "s", Op: "upsert",
					Payload: []byte(`{"id":"s","directory":"/work","started_at":"2026-05-04T09:00:00Z"}`),
				}})
			}
			aDone := make(chan struct{})
			var aErr error
			writers.Go(func() {
				defer close(aDone)
				if first == "WriteChunk" {
					payload := []byte(`{"sessions":[{"id":"alpha"}]}`)
					aErr = cs.WriteChunk(ctx, "alpha", chunkIDFromPayload(payload), "tester", "", payload)
				} else {
					_, aErr = batch("alpha")
				}
			})
			aPID := waitForWriter(t, ctx, cs, "advisory", gatePID, aDone)
			if aPID == 0 {
				t.Fatalf("A returned before reaching insert gate: %v", aErr)
			}

			// B targets a different project but shares the same pull cursor.
			bDone := make(chan struct{})
			var bSeq []int64
			var bErr error
			writers.Go(func() {
				defer close(bDone)
				bSeq, bErr = batch("beta")
			})
			waitForWriter(t, ctx, cs, "advisory", aPID, bDone)
			pull := func(since int64) ([]StoredMutation, int64) {
				t.Helper()
				rows, more, cursor, err := cs.ListMutationsSince(ctx, since, 100, nil)
				if err != nil || more {
					t.Fatalf("pull after %d: more=%v err=%v", since, more, err)
				}
				return rows, cursor
			}
			initial, cursor := pull(0)
			if err := gate.Rollback(); err != nil {
				t.Fatal(err)
			}
			writers.Wait()
			if aErr != nil || bErr != nil {
				t.Fatalf("A=%v B=%v", aErr, bErr)
			}
			incremental, latest := pull(cursor)
			full, end := pull(0)
			if len(full) != 2 || full[0].Project != "alpha" || full[1].Project != "beta" || len(bSeq) != 1 || bSeq[0] != end {
				t.Fatalf("unexpected journal: B=%v full=%+v", bSeq, full)
			}
			if !reflect.DeepEqual(append(initial, incremental...), full) || latest != end {
				t.Fatalf("B=%v initial=%d cursor=%d incremental=%d full=%d", bSeq, len(initial), cursor, len(incremental), len(full))
			}
		})
	}
}
