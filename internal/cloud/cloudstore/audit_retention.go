package cloudstore

import (
	"context"
	"errors"
)

const pruneAuditLogsSQL = `
	WITH cutoff AS (
		SELECT transaction_timestamp() - interval '2160 hours' AS threshold
	), prune_auth AS (
		DELETE FROM cloud_auth_audit_log WHERE occurred_at < (SELECT threshold FROM cutoff)
	)
	DELETE FROM cloud_sync_audit_log WHERE occurred_at < (SELECT threshold FROM cutoff)`

// PruneAuditLogs atomically removes events older than 90 elapsed days from both audit logs.
func (cs *CloudStore) PruneAuditLogs(ctx context.Context) error {
	if cs == nil || cs.db == nil {
		return errors.New("cloudstore: PruneAuditLogs: not initialized")
	}
	if _, err := cs.db.ExecContext(ctx, pruneAuditLogsSQL); err != nil {
		return errors.New("cloudstore: prune audit logs failed")
	}
	return nil
}
