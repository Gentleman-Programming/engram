package cloudstore

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// PreparedDashboardAdmin reports an unfinished migration, not a login grant.
// A missing or ineligible account must not look like a fresh installation.
func (cs *CloudStore) PreparedDashboardAdmin(ctx context.Context) (string, error) {
	var username string
	var eligible bool
	err := cs.db.QueryRowContext(ctx, `SELECT h.username,
		p.enabled AND p.kind = 'human' AND p.role = 'admin' AND c.principal_id IS NOT NULL
		FROM cloud_dashboard_migration m
		JOIN cloud_human_users h USING (principal_id)
		JOIN cloud_principals p ON p.id = m.principal_id
		LEFT JOIN cloud_dashboard_credentials c ON c.principal_id = m.principal_id
		WHERE NOT EXISTS (SELECT 1 FROM cloud_dashboard_bootstrap)`).Scan(&username, &eligible)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !eligible {
		return "", ErrDashboardCredentials
	}
	return username, nil
}

type dashboardMigration struct {
	id, prepared, state string
	generation          int64
}

// PrepareDashboardAdmin issues a temporary verifier without switching auth modes.
func (cs *CloudStore) PrepareDashboardAdmin(ctx context.Context, username, verifier string) error {
	if strings.TrimSpace(verifier) == "" {
		return ErrDashboardCredentials
	}
	return cs.changeDashboardMigration(ctx, strings.TrimSpace(username), "", "migration.prepare", func(tx *sql.Tx, m dashboardMigration) error {
		if m.prepared == "" {
			// Never claim an existing login as a migration credential.
			if m.state != "" {
				return ErrDashboardCredentials
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO cloud_dashboard_migration (principal_id) VALUES ($1)`, m.id); err != nil {
				return err
			}
		} else if m.prepared != m.id || m.state == "" {
			return ErrDashboardCredentials
		}
		_, err := tx.ExecContext(ctx, setDashboardTemporary, m.id, verifier)
		return err
	})
}

// CommitDashboardMigration requires the principal and generation from the
// caller's successful managed login, not a refreshed credential snapshot.
func (cs *CloudStore) CommitDashboardMigration(ctx context.Context, principalID string, generation int64) error {
	return cs.changeDashboardMigration(ctx, "", principalID, "migration.commit", func(tx *sql.Tx, m dashboardMigration) error {
		if m.prepared != m.id || m.state != DashboardActive || m.generation != generation {
			return ErrDashboardCredentials
		}
		if err := markDashboardBootstrapped(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM cloud_dashboard_migration WHERE principal_id = $1`, m.id)
		return err
	})
}

func (cs *CloudStore) changeDashboardMigration(ctx context.Context, username, principalID, action string, change func(*sql.Tx, dashboardMigration) error) error {
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Match guardLastActiveAdminTx: lock the named target before the advisory
	// guard, then read the singleton after competing preparations have settled.
	var m dashboardMigration
	err = tx.QueryRowContext(ctx, `SELECT p.id::text FROM cloud_principals p JOIN cloud_human_users h ON h.principal_id = p.id
		WHERE p.enabled AND p.kind = 'human' AND p.role = 'admin'
		AND (h.username = NULLIF($1, '') OR p.id::text = $2) FOR UPDATE OF p`, username, principalID).Scan(&m.id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDashboardCredentials
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('engram_cloud_active_admin_guard'))`); err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT principal_id::text FROM cloud_dashboard_migration), ''),
		COALESCE(c.state, ''), COALESCE(c.generation, 0)
		FROM cloud_human_users h LEFT JOIN cloud_dashboard_credentials c USING (principal_id)
		WHERE h.principal_id = $1 AND NOT EXISTS (SELECT 1 FROM cloud_dashboard_bootstrap)`, m.id).Scan(&m.prepared, &m.state, &m.generation)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDashboardCredentials
	}
	if err != nil {
		return err
	}
	if err := change(tx, m); err != nil {
		return err
	}
	if err := dashboardAudit(ctx, tx, m.id, AuthAuditEvent{ActorSource: "console", Action: action}); err != nil {
		return err
	}
	return tx.Commit()
}
