package cloudstore

import (
	"context"
	"crypto/sha256"
	"time"
)

// DashboardSessionCredentials checks expiry against the same clock used for
// cleanup, so a slow replica cannot accept a session after its row is pruned.
func (cs *CloudStore) DashboardSessionCredentials(ctx context.Context, id string, digest [sha256.Size]byte, expires time.Time) (DashboardCredentials, error) {
	return scanDashboardCredentials(cs.db.QueryRowContext(ctx, dashboardLookup+`p.id = $1 AND $3::timestamptz > now()
		AND NOT EXISTS (SELECT 1 FROM cloud_dashboard_session_revocations WHERE digest = $2)`, id, digest[:], expires))
}

// RevokeDashboardSession records only the first logout, even for simultaneous requests.
func (cs *CloudStore) RevokeDashboardSession(ctx context.Context, digest [sha256.Size]byte, expires time.Time, audit AuthAuditEvent) error {
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM cloud_dashboard_session_revocations WHERE expires_at <= now()`); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO cloud_dashboard_session_revocations (digest, expires_at)
		SELECT $1, $2::timestamptz WHERE $2::timestamptz > now() ON CONFLICT DO NOTHING`, digest[:], expires)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 1 {
		if err := dashboardAudit(ctx, tx, audit.ActorPrincipalID, audit); err != nil {
			return err
		}
	}
	return tx.Commit()
}
