package cloudstore

import (
	"database/sql"
	"strings"
	"testing"
)

func TestPruneAuditLogs(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	cs := openIsolatedCloudStore(t)
	ctx := t.Context()
	for _, action := range []string{"old", "boundary", "recent"} {
		if err := cs.InsertAuthAuditEvent(ctx, AuthAuditEvent{ActorSource: "managed_web", Action: action, Outcome: "success"}); err != nil {
			t.Fatal(err)
		}
		if err := cs.InsertAuditEntry(ctx, AuditEntry{Contributor: "alice", Project: "alpha", Action: action, Outcome: AuditOutcomeRejectedProjectPaused}); err != nil {
			t.Fatal(err)
		}
	}

	const actions = `SELECT
		(SELECT string_agg(action, ',' ORDER BY id) FROM cloud_auth_audit_log),
		(SELECT string_agg(action, ',' ORDER BY id) FROM cloud_sync_audit_log)`
	checkActions := func(t *testing.T, row *sql.Row, want string) {
		t.Helper()
		var auth, sync string
		if err := row.Scan(&auth, &sync); err != nil {
			t.Fatal(err)
		}
		if auth != want || sync != want {
			t.Fatalf("auth = %q, sync = %q; want both %q", auth, sync, want)
		}
	}

	t.Run("strict cutoff", func(t *testing.T) {
		// Run the production statement on the fixture transaction's clock.
		tx, err := cs.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, `WITH dated AS (
			UPDATE cloud_auth_audit_log SET occurred_at = now() - interval '7776000 seconds' +
				CASE action WHEN 'old' THEN -1 WHEN 'boundary' THEN 0 ELSE 1 END * interval '1 microsecond'
			RETURNING action, occurred_at
		) UPDATE cloud_sync_audit_log AS s SET occurred_at = dated.occurred_at FROM dated WHERE s.action = dated.action`)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, pruneAuditLogsSQL); err != nil {
			t.Fatal(err)
		}
		checkActions(t, tx.QueryRowContext(ctx, actions), "boundary,recent")
	})

	_, err := cs.db.ExecContext(ctx, `
		UPDATE cloud_auth_audit_log SET occurred_at = now() - interval '1 year' WHERE action = 'old';
		UPDATE cloud_sync_audit_log SET occurred_at = now() - interval '1 year' WHERE action = 'old'`)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("rollback", func(t *testing.T) {
		// Fail at commit, after both deletes have executed.
		_, err := cs.db.ExecContext(ctx, `
			CREATE FUNCTION reject_prune() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'private audit detail'; END $$;
			CREATE CONSTRAINT TRIGGER reject_prune AFTER DELETE ON cloud_sync_audit_log
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_prune()`)
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.PruneAuditLogs(ctx); err == nil || strings.Contains(err.Error(), "private audit detail") {
			t.Error("expected a sanitized pruning error")
		}
		checkActions(t, cs.db.QueryRowContext(ctx, actions), "old,boundary,recent")
		if _, err := cs.db.ExecContext(ctx, `ALTER TABLE cloud_sync_audit_log DISABLE TRIGGER reject_prune`); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("concurrent and repeated calls", func(t *testing.T) {
		start := make(chan struct{})
		results := make(chan error, 2)
		for range 2 {
			go func() {
				<-start
				results <- cs.PruneAuditLogs(ctx)
			}()
		}
		close(start)
		for range 2 {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
		checkActions(t, cs.db.QueryRowContext(ctx, actions), "boundary,recent")
		if err := cs.PruneAuditLogs(ctx); err != nil {
			t.Fatal(err)
		}
		checkActions(t, cs.db.QueryRowContext(ctx, actions), "boundary,recent")
	})
}
