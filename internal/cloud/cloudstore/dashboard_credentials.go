package cloudstore

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	DashboardActive    = "active"
	DashboardTemporary = "temporary"
	DashboardSetup     = "setup"
)

var ErrDashboardCredentials = errors.New("cloudstore: dashboard credentials rejected")

// DashboardCredentials is a snapshot for the authenticator, not a session.
// Only active credentials allow normal access. In setup the retained verifier
// is solely for rejecting reuse of the provisional password.
type DashboardCredentials struct {
	PrincipalID      string
	Username         string
	Role             string
	State            string
	Generation       int64
	PasswordVerifier string `json:"-"`
	SealedSeed       []byte `json:"-"`
	LastStep         int64
}

// VerifiedDashboardCredentials comes from the authenticator after it checks
// the new password and verifies the enrollment code at LastStep.
type VerifiedDashboardCredentials struct {
	PasswordVerifier string `json:"-"`
	SealedSeed       []byte `json:"-"`
	LastStep         int64
	BackupDigests    []string `json:"-"`
}

func (v VerifiedDashboardCredentials) digests() ([]byte, error) {
	if strings.TrimSpace(v.PasswordVerifier) == "" || len(v.SealedSeed) != 48 || v.LastStep < 0 {
		return nil, ErrDashboardCredentials
	}
	if len(v.BackupDigests) == 0 {
		return []byte("[]"), nil
	}
	for _, d := range v.BackupDigests {
		if _, err := hex.DecodeString(d); len(d) != 64 || err != nil {
			return nil, ErrDashboardCredentials
		}
	}
	return json.Marshal(v.BackupDigests)
}

func (cs *CloudStore) DashboardBootstrapped(ctx context.Context) (bool, error) {
	var done bool
	err := cs.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM cloud_dashboard_bootstrap)`).Scan(&done)
	return done, err
}

// BootstrapDashboard binds the sealed seed to the new principal inside the
// existing first-admin transaction. The marker outlives individual accounts.
func (cs *CloudStore) BootstrapDashboard(ctx context.Context, params CreateHumanUserParams, bind func(string) (VerifiedDashboardCredentials, error), audit AuthAuditEvent) (HumanUser, error) {
	if bind == nil {
		return HumanUser{}, ErrDashboardCredentials
	}
	return cs.createFirstAdmin(ctx, params, func(tx *sql.Tx, id string) error {
		if err := markDashboardBootstrapped(ctx, tx); err != nil {
			return err
		}
		v, err := bind(id)
		if err != nil {
			return err
		}
		digests, err := v.digests()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO cloud_dashboard_credentials
			(principal_id, state, password_verifier, sealed_seed, last_step, backup_digests)
			VALUES ($1, 'active', $2, $3, $4, $5)`, id, v.PasswordVerifier, v.SealedSeed, v.LastStep, digests)
		if err != nil {
			return err
		}
		return dashboardAudit(ctx, tx, id, audit)
	})
}

func markDashboardBootstrapped(ctx context.Context, tx *sql.Tx) error {
	var completed bool
	err := tx.QueryRowContext(ctx, `INSERT INTO cloud_dashboard_bootstrap VALUES (TRUE) ON CONFLICT DO NOTHING RETURNING completed`).Scan(&completed)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAdminAlreadyExists
	}
	return err
}

const dashboardLookup = `SELECT p.id::text, h.username, p.role, c.state, c.generation, c.password_verifier, c.sealed_seed, c.last_step
	FROM cloud_dashboard_credentials c JOIN cloud_human_users h USING (principal_id)
	JOIN cloud_principals p ON p.id = c.principal_id WHERE p.enabled AND p.kind = 'human' AND `

func (cs *CloudStore) DashboardCredentialsByUsername(ctx context.Context, username string) (DashboardCredentials, error) {
	return scanDashboardCredentials(cs.db.QueryRowContext(ctx, dashboardLookup+`h.username = $1`, strings.TrimSpace(username)))
}

func (cs *CloudStore) DashboardCredentialsByID(ctx context.Context, id string) (DashboardCredentials, error) {
	return scanDashboardCredentials(cs.db.QueryRowContext(ctx, dashboardLookup+`p.id = $1`, id))
}

func scanDashboardCredentials(row *sql.Row) (DashboardCredentials, error) {
	var c DashboardCredentials
	err := row.Scan(&c.PrincipalID, &c.Username, &c.Role, &c.State, &c.Generation, &c.PasswordVerifier, &c.SealedSeed, &c.LastStep)
	if errors.Is(err, sql.ErrNoRows) {
		return DashboardCredentials{}, ErrDashboardCredentials
	}
	return c, err
}

func dashboardAudit(ctx context.Context, tx *sql.Tx, id string, audit AuthAuditEvent) error {
	audit.TargetPrincipalID = id
	audit.Outcome = "success"
	if err := insertAuthAuditEvent(ctx, tx, audit); err != nil {
		return fmt.Errorf("%w: %w", ErrAuthAuditInsertFailed, err)
	}
	return nil
}

// Serialize against disable/demotion first, then compare and consume the
// authenticator's snapshot. Failed attempts are audited by the caller.
func (cs *CloudStore) changeDashboard(ctx context.Context, id string, adminOnly bool, audit AuthAuditEvent, query string, args ...any) error {
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var role string
	err = tx.QueryRowContext(ctx, `SELECT p.role FROM cloud_principals p JOIN cloud_human_users h ON h.principal_id = p.id
		WHERE p.id = $1 AND p.enabled AND p.kind = 'human' FOR UPDATE OF p`, id).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && adminOnly && role != PrincipalRoleAdmin) {
		return ErrDashboardCredentials
	}
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, query, append([]any{id}, args...)...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrDashboardCredentials
	}
	if err := dashboardAudit(ctx, tx, id, audit); err != nil {
		return err
	}
	return tx.Commit()
}

func (cs *CloudStore) SetDashboardTemporaryPassword(ctx context.Context, id, verifier string, adminOnly bool, audit AuthAuditEvent) error {
	if strings.TrimSpace(verifier) == "" {
		return ErrDashboardCredentials
	}
	return cs.changeDashboard(ctx, id, adminOnly || strings.TrimSpace(audit.ActorSource) == "console", audit, setDashboardTemporary, verifier)
}

const setDashboardTemporary = `
		INSERT INTO cloud_dashboard_credentials (principal_id, state, password_verifier) VALUES ($1, 'temporary', $2)
		ON CONFLICT (principal_id) DO UPDATE SET generation = cloud_dashboard_credentials.generation + 1,
		state = 'temporary', password_verifier = $2, sealed_seed = NULL, last_step = -1, backup_digests = '[]'`

// ConsumeDashboardTemporary permits only a restricted setup session bound to
// id and generation+1. Never issue one from a later, refreshed snapshot.
func (cs *CloudStore) ConsumeDashboardTemporary(ctx context.Context, id string, generation int64, audit AuthAuditEvent) error {
	return cs.changeDashboard(ctx, id, false, audit, `UPDATE cloud_dashboard_credentials SET state = 'setup', generation = generation + 1
		WHERE principal_id = $1 AND generation = $2 AND state = 'temporary'`, generation)
}

func (cs *CloudStore) FinishDashboardSetup(ctx context.Context, id string, generation int64, v VerifiedDashboardCredentials, audit AuthAuditEvent) error {
	digests, err := v.digests()
	if err != nil {
		return err
	}
	return cs.changeDashboard(ctx, id, false, audit, `UPDATE cloud_dashboard_credentials SET state = 'active', generation = generation + 1,
		password_verifier = $3, sealed_seed = $4, last_step = $5, backup_digests = $6
		WHERE principal_id = $1 AND generation = $2 AND state = 'setup' AND password_verifier <> $3`,
		generation, v.PasswordVerifier, v.SealedSeed, v.LastStep, digests)
}

func (cs *CloudStore) ConsumeDashboardTOTP(ctx context.Context, id string, generation, step int64, audit AuthAuditEvent) error {
	return cs.changeDashboard(ctx, id, false, audit, `UPDATE cloud_dashboard_credentials SET last_step = $3
		WHERE principal_id = $1 AND generation = $2 AND state = 'active' AND last_step < $3`, generation, step)
}

func (cs *CloudStore) ConsumeDashboardBackup(ctx context.Context, id string, generation int64, digest string, audit AuthAuditEvent) error {
	return cs.changeDashboard(ctx, id, false, audit, `UPDATE cloud_dashboard_credentials SET backup_digests = backup_digests - $3::text
		WHERE principal_id = $1 AND generation = $2 AND state = 'active' AND backup_digests ? $3::text`, generation, digest)
}
