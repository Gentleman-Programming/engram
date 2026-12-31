package cloudstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// Pin only multi-entry writes so Raw and BeginTx share the same transaction.
// The caller must finish the transaction before returning conn to the pool.
func (cs *CloudStore) beginMutationTx(ctx context.Context, count int) (*sql.Conn, *sql.Tx, error) {
	if count < 2 {
		tx, err := cs.db.BeginTx(ctx, nil)
		return nil, tx, err
	}
	conn, err := cs.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, tx, nil
}

func journalArgs(entry MutationEntry) []any {
	payload := entry.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	return []any{strings.TrimSpace(entry.Project), strings.TrimSpace(entry.Entity),
		mutationEntityKey(entry.Entity, entry.EntityKey), strings.TrimSpace(entry.Op), payload}
}

// Both writers append last, after all chunk and session writes. Take the
// transaction lock before the first seq allocation and hold it through commit:
// otherwise a later commit can advance the global pull cursor past unseen rows.
const lockMutationJournalSQL = `SELECT pg_advisory_xact_lock(hashtext('engram_cloud_mutations'))`

// A nil seqs means chunk materialization, which doesn't return sequence numbers.
func insertJournalEntries(ctx context.Context, conn *sql.Conn, tx *sql.Tx, entries []MutationEntry, seqs []int64) error {
	if len(entries) == 0 {
		return nil
	}
	query := `INSERT INTO cloud_mutations (project, entity, entity_key, op, payload)
		VALUES ($1, $2, $3, $4, $5)`
	if seqs != nil {
		query += ` RETURNING seq`
	}
	rejected := func(i int, err error) error {
		entry := entries[i]
		if seqs == nil {
			return fmt.Errorf("cloudstore: insert materialized chunk mutation %s/%s/%s: %w", entry.Project, entry.Entity, entry.EntityKey, err)
		}
		return &MutationBatchEntryError{
			BatchIndex: i,
			Entity:     strings.TrimSpace(entry.Entity),
			EntityKey:  mutationEntityKey(entry.Entity, entry.EntityKey),
			Err:        err,
		}
	}

	if conn != nil {
		var batched bool
		err := conn.Raw(func(driverConn any) error {
			c, ok := driverConn.(*stdlib.Conn)
			if !ok {
				return nil
			}
			// Raw serializes driver access with database/sql's cancellation rollback.
			// Don't issue writes if rollback already won the race.
			if err := ctx.Err(); err != nil {
				return err
			}
			batched = true
			var batch pgx.Batch
			batch.Queue(lockMutationJournalSQL)
			for _, entry := range entries {
				batch.Queue(query, journalArgs(entry)...)
			}
			// One statement per entry keeps sequence allocation and errors in input
			// order without retrying inserts. Drain before leaving Raw.
			results := c.Conn().SendBatch(ctx, &batch)
			if _, err := results.Exec(); err != nil {
				_ = results.Close()
				return fmt.Errorf("cloudstore: lock mutation journal: %w", err)
			}
			for i := range entries {
				var err error
				if seqs != nil {
					err = results.QueryRow().Scan(&seqs[i])
				} else {
					_, err = results.Exec()
				}
				if err != nil {
					_ = results.Close()
					return rejected(i, err)
				}
			}
			return results.Close()
		})
		// Cancellation can interrupt reading earlier, already executed statements.
		// Only a server error still identifies a rejected entry in that case.
		if err != nil && ctx.Err() != nil {
			var serverErr *pgconn.PgError
			if !errors.As(err, &serverErr) {
				return ctx.Err()
			}
		}
		if batched || err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, lockMutationJournalSQL); err != nil {
		return fmt.Errorf("cloudstore: lock mutation journal: %w", err)
	}
	for i, entry := range entries {
		var err error
		if seqs != nil {
			err = tx.QueryRowContext(ctx, query, journalArgs(entry)...).Scan(&seqs[i])
		} else {
			_, err = tx.ExecContext(ctx, query, journalArgs(entry)...)
		}
		if err != nil {
			return rejected(i, err)
		}
	}
	return nil
}
