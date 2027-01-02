package cloudstore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jackc/pgx/v5/tracelog"
)

func TestMutationBatchCancellation(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	for _, writer := range []string{"InsertMutationBatch", "WriteChunk"} {
		t.Run(writer, func(t *testing.T) {
			cs := openIsolatedCloudStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), lockOrderOperationTimeout)
			defer cancel()
			if _, err := cs.db.ExecContext(ctx, `
				CREATE FUNCTION pause_second_insert() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					PERFORM pg_advisory_xact_lock(hashtext(current_schema()), 2);
					RETURN NEW;
				END $$;
				CREATE TRIGGER pause_second_insert AFTER INSERT ON cloud_mutations
				FOR EACH ROW WHEN (NEW.entity_key = 'k2') EXECUTE FUNCTION pause_second_insert();
			`); err != nil {
				t.Fatal(err)
			}
			gate, err := cs.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gate.Rollback() }()
			if _, err := gate.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(current_schema()), 2)`); err != nil {
				t.Fatal(err)
			}
			writeCtx, stop := context.WithCancel(ctx)
			defer stop()
			done := make(chan error, 1)
			go func() {
				if writer == "WriteChunk" {
					payload := []byte(`{"sessions":[{"id":"k1"},{"id":"k2"}]}`)
					done <- cs.WriteChunk(writeCtx, "alpha", chunkIDFromPayload(payload), "tester", "", payload)
					return
				}
				_, err := cs.InsertMutationBatch(writeCtx, []MutationEntry{
					{Project: "alpha", Entity: "custom", EntityKey: "k1", Op: "upsert"},
					{Project: "alpha", Entity: "custom", EntityKey: "k2", Op: "upsert"},
				})
				done <- err
			}()
			// A wait on the global journal lock alone doesn't prove k2 ran.
			for {
				var blocked bool
				if err := gate.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM pg_locks
					WHERE NOT granted AND locktype = 'advisory' AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))`).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			stop()
			select {
			case err := <-done:
				if err != context.Canceled {
					t.Errorf("want plain context.Canceled while k2 blocked, got %v", err)
				}
			case <-ctx.Done():
				t.Fatal("writer did not return on cancellation")
			}
			if err := gate.Rollback(); err != nil {
				t.Fatal(err)
			}
			if _, err := cs.InsertMutationBatch(ctx, []MutationEntry{{Project: "beta", Entity: "custom", EntityKey: "next", Op: "upsert"}}); err != nil {
				t.Fatalf("subsequent writer: %v", err)
			}
			var remaining int
			err = cs.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM cloud_mutations WHERE project='alpha') +
				(SELECT count(*) FROM cloud_chunks) + (SELECT count(*) FROM cloud_project_sessions)`).Scan(&remaining)
			if err != nil || remaining != 0 {
				t.Fatalf("canceled write: remaining=%d err=%v", remaining, err)
			}
		})
	}
}

func TestMutationBatch(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	for _, writer := range []string{"InsertMutationBatch", "WriteChunk"} {
		t.Run(writer, func(t *testing.T) {
			ctx := t.Context()
			fixture := openIsolatedCloudStore(t)
			conn, err := fixture.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			// Trace the real driver so separate round trips can't pass as a batch.
			var batches, journalStatements, sessionStatements int
			var cs CloudStore
			err = conn.Raw(func(driverConn any) error {
				cfg := driverConn.(*stdlib.Conn).Conn().Config()
				cfg.Tracer = &tracelog.TraceLog{LogLevel: tracelog.LogLevelInfo, Logger: tracelog.LoggerFunc(func(_ context.Context, _ tracelog.LogLevel, msg string, data map[string]any) {
					query, _ := data["sql"].(string)
					switch {
					case msg == "BatchClose":
						batches++
					case msg == "BatchQuery" && strings.Contains(query, "INSERT INTO cloud_mutations"):
						journalStatements++
					case msg == "Query" && strings.Contains(query, "INSERT INTO cloud_project_sessions"):
						sessionStatements++
					}
				})}
				cs.db = stdlib.OpenDB(*cfg)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cs.Close() }()
			cs.db.SetMaxOpenConns(1)
			ids := []string{"z", " padded ", "a"}
			payload := []byte(`{"sessions":[{"id":"z"},{"id":" padded "},{"id":"a"}]}`)
			write := func(project string) ([]int64, error) {
				if writer == "WriteChunk" {
					return nil, cs.WriteChunk(ctx, project, chunkIDFromPayload(payload), "tester", "", payload)
				}
				var entries []MutationEntry
				for _, id := range ids {
					entries = append(entries, MutationEntry{Project: project, Entity: "session", EntityKey: id, Op: "upsert", Payload: []byte(`{"id":"` + id + `","directory":"/work","started_at":"2026-05-04T09:00:00Z"}`)})
				}
				return cs.InsertMutationBatch(ctx, entries)
			}
			seqs, err := write("ok")
			if err != nil {
				t.Fatal(err)
			}
			if batches != 1 || journalStatements != len(ids) || sessionStatements != 1 {
				t.Errorf("batches=%d batched journal statements=%d session inserts=%d, want 1/3/1", batches, journalStatements, sessionStatements)
			}
			rows, _, _, err := cs.ListMutationsSince(ctx, 0, 10, []string{"ok"})
			if err != nil || len(rows) != len(ids) {
				t.Fatalf("pull: rows=%d err=%v", len(rows), err)
			}
			known, err := cs.KnownSessionIDs(ctx, "ok")
			if err != nil {
				t.Fatal(err)
			}
			for i, id := range ids {
				if _, ok := known[id]; !ok || rows[i].EntityKey != id {
					t.Fatalf("missing or out-of-order session %q: %+v / %v", id, rows, known)
				}
				if writer == "InsertMutationBatch" && (len(seqs) != len(ids) || seqs[i] != rows[i].Seq) {
					t.Fatalf("returned sequences %v do not match pull %+v", seqs, rows)
				}
			}

			if _, err := cs.db.ExecContext(ctx, `ALTER TABLE cloud_mutations ADD CONSTRAINT private_failure CHECK (project <> 'reject' OR entity_key <> ' padded ')`); err != nil {
				t.Fatal(err)
			}
			seqs, err = write("reject")
			var cause *pgconn.PgError
			if seqs != nil || !errors.As(err, &cause) || cause.ConstraintName != "private_failure" {
				t.Fatalf("expected wrapped constraint error, got %v, %v", seqs, err)
			}
			if writer == "InsertMutationBatch" {
				var entry *MutationBatchEntryError
				if !errors.As(err, &entry) || entry.BatchIndex != 1 || err.Error() != `cloudstore: mutation batch entry rejected: reason=mutation_insert_rejected batch_index=1 entity="session" entity_key=" padded "` {
					t.Fatalf("wrong rejection: %v", err)
				}
			} else if !strings.Contains(err.Error(), "reject/session/ padded :") {
				t.Fatalf("wrong materialized entry: %v", err)
			}
			var remaining int
			err = cs.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM cloud_mutations WHERE project='reject') +
				(SELECT count(*) FROM cloud_chunks WHERE project_name='reject') +
				(SELECT count(*) FROM cloud_project_sessions WHERE project_name='reject')`).Scan(&remaining)
			if err != nil || remaining != 0 {
				t.Fatalf("rejected write: remaining=%d err=%v", remaining, err)
			}
		})
	}
}
