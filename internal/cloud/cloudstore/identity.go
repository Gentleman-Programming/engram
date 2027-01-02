package cloudstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

const (
	PrincipalKindHuman          = "human"
	PrincipalKindServiceAccount = "service_account"

	PrincipalRoleAdmin  = "admin"
	PrincipalRoleMember = "member"

	strandedAdminRecoveryAuditActorSource = "bootstrap_cli"
	strandedAdminRecoveryAuditAction      = "bootstrap.cli"
	strandedAdminRecoveryAuditOutcome     = "success"
	strandedAdminRecoveryAuditReason      = "stranded_admin_token_recovered"
)

var (
	ErrInvalidPrincipalKind            = errors.New("cloudstore: invalid principal kind")
	ErrInvalidPrincipalRole            = errors.New("cloudstore: invalid principal role")
	ErrLastActiveAdmin                 = errors.New("cloudstore: cannot remove last active admin")
	ErrSensitiveAuditMetadata          = errors.New("cloudstore: sensitive auth audit metadata is not allowed")
	ErrAuthAuditInsertFailed           = errors.New("cloudstore: auth audit insert failed")
	ErrAdminAlreadyExists              = errors.New("cloudstore: a managed admin already exists")
	ErrStrandedAdminRecoveryIneligible = errors.New("cloudstore: stranded admin token recovery is not eligible")
	ErrPrincipalNotFound               = errors.New("cloudstore: principal not found")
	ErrPrincipalDisabled               = errors.New("cloudstore: principal is disabled")
	ErrPrincipalTokenNotFound          = errors.New("cloudstore: principal token not found")
)

type Principal struct {
	ID          string
	Kind        string
	DisplayName string
	Role        string
	Enabled     bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type CreatePrincipalParams struct {
	Kind        string
	DisplayName string
	Role        string
	Enabled     *bool
}

type UpdatePrincipalParams struct {
	Role    string
	Enabled bool
}

type HumanUser struct {
	PrincipalID string    `json:"principal_id"`
	Username    string    `json:"username"`
	Email       string    `json:"email"`
	DisplayName string    `json:"display_name"`
	Role        string    `json:"role"`
	Enabled     bool      `json:"enabled"`
	CreatedAt   time.Time `json:"created_at"`
}

type CreateHumanUserParams struct {
	Username    string
	Email       string
	DisplayName string
	Role        string
}

type PrincipalToken struct {
	ID                   string
	PrincipalID          string
	TokenPrefix          string
	TokenHash            string
	Name                 string
	CreatedByPrincipalID string
	CreatedAt            time.Time
	LastUsedAt           *time.Time
	RevokedAt            *time.Time
	RevokedByPrincipalID string
	RevocationReason     string
}

type CreatePrincipalTokenParams struct {
	PrincipalID          string
	TokenPrefix          string
	TokenHash            string
	Name                 string
	CreatedByPrincipalID string
}

// RecoverStrandedAdminTokenParams contains the non-secret token data needed to
// recover the single admin left without a token by a failed bootstrap.
type RecoverStrandedAdminTokenParams struct {
	TokenPrefix    string
	TokenHash      string
	Name           string
	RevokeExisting bool
}

type ProjectGrant struct {
	PrincipalID          string    `json:"principal_id"`
	Project              string    `json:"project"`
	GrantedByPrincipalID string    `json:"granted_by_principal_id"`
	CreatedAt            time.Time `json:"created_at"`
}

type CreateProjectGrantParams struct {
	PrincipalID          string
	Project              string
	GrantedByPrincipalID string
}

type AuthAuditEvent struct {
	ID                string
	OccurredAt        time.Time
	ActorPrincipalID  string
	ActorSource       string
	TargetPrincipalID string
	Project           string
	Action            string
	Outcome           string
	ReasonCode        string
	Metadata          map[string]any
}

type AuthAuditQuery struct {
	Limit int
}

func (cs *CloudStore) CreatePrincipal(ctx context.Context, params CreatePrincipalParams) (Principal, error) {
	if cs == nil || cs.db == nil {
		return Principal{}, fmt.Errorf("cloudstore: not initialized")
	}
	kind := strings.TrimSpace(params.Kind)
	if !validPrincipalKind(kind) {
		return Principal{}, ErrInvalidPrincipalKind
	}
	role := strings.TrimSpace(params.Role)
	if !validPrincipalRole(role) {
		return Principal{}, ErrInvalidPrincipalRole
	}
	displayName := strings.TrimSpace(params.DisplayName)
	if displayName == "" {
		return Principal{}, fmt.Errorf("cloudstore: display name is required")
	}
	enabled := true
	if params.Enabled != nil {
		enabled = *params.Enabled
	}

	const q = `
		INSERT INTO cloud_principals (kind, display_name, role, enabled)
		VALUES ($1, $2, $3, $4)
		RETURNING id::text, kind, display_name, role, enabled, created_at, updated_at`
	return scanPrincipal(cs.db.QueryRowContext(ctx, q, kind, displayName, role, enabled))
}

func (cs *CloudStore) GetPrincipal(ctx context.Context, id string) (Principal, error) {
	if cs == nil || cs.db == nil {
		return Principal{}, fmt.Errorf("cloudstore: not initialized")
	}
	const q = `SELECT id::text, kind, display_name, role, enabled, created_at, updated_at FROM cloud_principals WHERE id = $1`
	principal, err := scanPrincipal(cs.db.QueryRowContext(ctx, q, strings.TrimSpace(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, fmt.Errorf("cloudstore: principal not found")
	}
	return principal, err
}

func (cs *CloudStore) ListPrincipals(ctx context.Context) ([]Principal, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	rows, err := cs.db.QueryContext(ctx, `SELECT id::text, kind, display_name, role, enabled, created_at, updated_at FROM cloud_principals ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: list principals: %w", err)
	}
	defer rows.Close()
	principals := make([]Principal, 0)
	for rows.Next() {
		principal, err := scanPrincipal(rows)
		if err != nil {
			return nil, fmt.Errorf("cloudstore: scan principal: %w", err)
		}
		principals = append(principals, principal)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cloudstore: iterate principals: %w", err)
	}
	return principals, nil
}

func (cs *CloudStore) UpdatePrincipal(ctx context.Context, id string, params UpdatePrincipalParams) error {
	if cs == nil || cs.db == nil {
		return fmt.Errorf("cloudstore: not initialized")
	}
	role := strings.TrimSpace(params.Role)
	if !validPrincipalRole(role) {
		return ErrInvalidPrincipalRole
	}
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("cloudstore: begin update principal tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := guardLastActiveAdminTx(ctx, tx, strings.TrimSpace(id), role, params.Enabled); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE cloud_principals SET role = $2, enabled = $3, updated_at = NOW() WHERE id = $1`, strings.TrimSpace(id), role, params.Enabled)
	if err != nil {
		return fmt.Errorf("cloudstore: update principal: %w", err)
	}
	if err := requireAffected(res, "principal"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("cloudstore: commit update principal: %w", err)
	}
	return nil
}

func (cs *CloudStore) CreateHumanUser(ctx context.Context, params CreateHumanUserParams) (HumanUser, error) {
	if cs == nil || cs.db == nil {
		return HumanUser{}, fmt.Errorf("cloudstore: not initialized")
	}
	username := strings.TrimSpace(params.Username)
	if username == "" {
		return HumanUser{}, fmt.Errorf("cloudstore: username is required")
	}
	role := strings.TrimSpace(params.Role)
	if !validPrincipalRole(role) {
		return HumanUser{}, ErrInvalidPrincipalRole
	}
	displayName := strings.TrimSpace(params.DisplayName)
	if displayName == "" {
		displayName = username
	}

	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return HumanUser{}, fmt.Errorf("cloudstore: begin human user tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// New admins have no existing principal row to lock, so acquire the shared
	// guard before their enabled principal can become visible. This matches
	// first-admin creation and serializes recovery eligibility with every
	// enabled managed-human admin creation.
	if role == PrincipalRoleAdmin {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('engram_cloud_active_admin_guard'))`); err != nil {
			return HumanUser{}, fmt.Errorf("cloudstore: lock active admin guard: %w", err)
		}
	}

	var principal Principal
	const principalQ = `
		INSERT INTO cloud_principals (kind, display_name, role, enabled)
		VALUES ($1, $2, $3, TRUE)
		RETURNING id::text, kind, display_name, role, enabled, created_at, updated_at`
	if err := tx.QueryRowContext(ctx, principalQ, PrincipalKindHuman, displayName, role).Scan(&principal.ID, &principal.Kind, &principal.DisplayName, &principal.Role, &principal.Enabled, &principal.CreatedAt, &principal.UpdatedAt); err != nil {
		return HumanUser{}, fmt.Errorf("cloudstore: create human principal: %w", err)
	}

	const humanQ = `
		INSERT INTO cloud_human_users (principal_id, username, email)
		VALUES ($1, $2, $3)
		RETURNING principal_id::text, username, COALESCE(email, ''), created_at`
	var human HumanUser
	if err := tx.QueryRowContext(ctx, humanQ, principal.ID, username, nullableText(params.Email)).Scan(&human.PrincipalID, &human.Username, &human.Email, &human.CreatedAt); err != nil {
		return HumanUser{}, fmt.Errorf("cloudstore: create human user: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return HumanUser{}, fmt.Errorf("cloudstore: commit human user: %w", err)
	}
	human.DisplayName = principal.DisplayName
	human.Role = principal.Role
	human.Enabled = principal.Enabled
	return human, nil
}

// CreateFirstAdminHumanUser atomically checks for an existing active admin
// and creates the first managed admin human user within a single
// transaction, using the same transaction-scoped advisory lock as
// guardLastActiveAdminTx (key "engram_cloud_active_admin_guard"). This
// closes a check-then-act (TOCTOU) race: two callers (the CLI bootstrap
// command and/or the dashboard first-admin bootstrap route) invoking
// HasActiveAdmin then CreateHumanUser as two separate calls could both
// observe "no active admin" and both create a first admin. Callers MUST use
// this method instead of that check-then-act sequence for first-admin
// bootstrap.
//
// Returns ErrAdminAlreadyExists (no mutation) if an active admin already
// exists. params.Role is ignored — this method always creates an
// admin-role principal, matching its sole purpose.
func (cs *CloudStore) CreateFirstAdminHumanUser(ctx context.Context, params CreateHumanUserParams) (HumanUser, error) {
	if cs == nil || cs.db == nil {
		return HumanUser{}, fmt.Errorf("cloudstore: not initialized")
	}
	return cs.createFirstAdmin(ctx, params, nil)
}

func (cs *CloudStore) createFirstAdmin(ctx context.Context, params CreateHumanUserParams, enroll func(*sql.Tx, string) error) (HumanUser, error) {
	username := strings.TrimSpace(params.Username)
	if username == "" {
		return HumanUser{}, fmt.Errorf("cloudstore: username is required")
	}
	displayName := strings.TrimSpace(params.DisplayName)
	if displayName == "" {
		displayName = username
	}

	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return HumanUser{}, fmt.Errorf("cloudstore: begin first admin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Same advisory lock key as guardLastActiveAdminTx: first-admin creation
	// serializes with concurrent admin-removal/demotion guard transactions
	// as well as with concurrent first-admin bootstrap attempts. There is no
	// existing target principal to lock before this creation check, so it never
	// waits on a principal row while holding the advisory lock.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('engram_cloud_active_admin_guard'))`); err != nil {
		return HumanUser{}, fmt.Errorf("cloudstore: lock active admin guard: %w", err)
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM cloud_principals WHERE role = $1 AND enabled = TRUE)`, PrincipalRoleAdmin).Scan(&exists); err != nil {
		return HumanUser{}, fmt.Errorf("cloudstore: check existing admin: %w", err)
	}
	if exists {
		return HumanUser{}, ErrAdminAlreadyExists
	}

	var principal Principal
	const principalQ = `
		INSERT INTO cloud_principals (kind, display_name, role, enabled)
		VALUES ($1, $2, $3, TRUE)
		RETURNING id::text, kind, display_name, role, enabled, created_at, updated_at`
	if err := tx.QueryRowContext(ctx, principalQ, PrincipalKindHuman, displayName, PrincipalRoleAdmin).Scan(&principal.ID, &principal.Kind, &principal.DisplayName, &principal.Role, &principal.Enabled, &principal.CreatedAt, &principal.UpdatedAt); err != nil {
		return HumanUser{}, fmt.Errorf("cloudstore: create first admin principal: %w", err)
	}

	const humanQ = `
		INSERT INTO cloud_human_users (principal_id, username, email)
		VALUES ($1, $2, $3)
		RETURNING principal_id::text, username, COALESCE(email, ''), created_at`
	var human HumanUser
	if err := tx.QueryRowContext(ctx, humanQ, principal.ID, username, nullableText(params.Email)).Scan(&human.PrincipalID, &human.Username, &human.Email, &human.CreatedAt); err != nil {
		return HumanUser{}, fmt.Errorf("cloudstore: create first admin human user: %w", err)
	}
	if enroll != nil {
		if err := enroll(tx, principal.ID); err != nil {
			return HumanUser{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return HumanUser{}, fmt.Errorf("cloudstore: commit first admin: %w", err)
	}
	human.DisplayName = principal.DisplayName
	human.Role = principal.Role
	human.Enabled = principal.Enabled
	return human, nil
}

func (cs *CloudStore) ListHumanUsers(ctx context.Context) ([]HumanUser, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	const q = `
		SELECT h.principal_id::text, h.username, COALESCE(h.email, ''), p.display_name, p.role, p.enabled, h.created_at
		FROM cloud_human_users h
		JOIN cloud_principals p ON p.id = h.principal_id
		ORDER BY h.username ASC`
	rows, err := cs.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: list human users: %w", err)
	}
	defer rows.Close()
	users := make([]HumanUser, 0)
	for rows.Next() {
		var user HumanUser
		if err := rows.Scan(&user.PrincipalID, &user.Username, &user.Email, &user.DisplayName, &user.Role, &user.Enabled, &user.CreatedAt); err != nil {
			return nil, fmt.Errorf("cloudstore: scan human user: %w", err)
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cloudstore: iterate human users: %w", err)
	}
	return users, nil
}

func (cs *CloudStore) SetHumanUserEnabled(ctx context.Context, principalID string, enabled bool) error {
	if cs == nil || cs.db == nil {
		return fmt.Errorf("cloudstore: not initialized")
	}
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("cloudstore: begin set human enabled tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var currentRole string
	if err := tx.QueryRowContext(ctx, `SELECT role FROM cloud_principals WHERE id = $1 AND kind = $2 FOR UPDATE`, strings.TrimSpace(principalID), PrincipalKindHuman).Scan(&currentRole); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("cloudstore: human user not found")
	} else if err != nil {
		return fmt.Errorf("cloudstore: read human user: %w", err)
	}
	if err := guardLastActiveAdminTx(ctx, tx, strings.TrimSpace(principalID), currentRole, enabled); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE cloud_principals SET enabled = $2, updated_at = NOW() WHERE id = $1 AND kind = $3`, strings.TrimSpace(principalID), enabled, PrincipalKindHuman)
	if err != nil {
		return fmt.Errorf("cloudstore: set human enabled: %w", err)
	}
	if err := requireAffected(res, "human user"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("cloudstore: commit set human enabled: %w", err)
	}
	return nil
}

func (cs *CloudStore) CreatePrincipalToken(ctx context.Context, params CreatePrincipalTokenParams) (PrincipalToken, error) {
	if cs == nil || cs.db == nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: not initialized")
	}
	values, err := normalizeCreatePrincipalTokenParams(params)
	if err != nil {
		return PrincipalToken{}, err
	}
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: begin principal token tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockPrincipalTokenTargetTx(ctx, tx, values.principalID); err != nil {
		return PrincipalToken{}, err
	}
	// Lock the token target before the shared advisory guard. This matches the
	// existing last-active-admin transitions, which also lock their target row
	// before acquiring the guard, and prevents inverse-order deadlocks.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('engram_cloud_active_admin_guard'))`); err != nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: lock active admin guard: %w", err)
	}
	const q = `
		INSERT INTO cloud_principal_tokens (principal_id, token_prefix, token_hash, name, created_by_principal_id)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id::text, principal_id::text, token_prefix, '' AS token_hash, name, COALESCE(created_by_principal_id::text, ''), created_at, last_used_at, revoked_at, COALESCE(revoked_by_principal_id::text, ''), COALESCE(revocation_reason, '')`
	token, err := scanPrincipalToken(tx.QueryRowContext(ctx, q, values.principalID, values.tokenPrefix, values.tokenHash, values.name, values.createdByPrincipalID))
	if err != nil {
		return PrincipalToken{}, err
	}
	if err := tx.Commit(); err != nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: commit principal token tx: %w", err)
	}
	return token, nil
}

func (cs *CloudStore) CreatePrincipalTokenWithAudit(ctx context.Context, params CreatePrincipalTokenParams, audit AuthAuditEvent) (PrincipalToken, error) {
	if cs == nil || cs.db == nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: not initialized")
	}
	values, err := normalizeCreatePrincipalTokenParams(params)
	if err != nil {
		return PrincipalToken{}, err
	}
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: begin principal token audit tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockPrincipalTokenTargetTx(ctx, tx, values.principalID); err != nil {
		return PrincipalToken{}, err
	}
	// Keep normal token issuance in the same eligibility serialization as the
	// stranded-admin recovery, after taking the target-row lock to preserve the
	// lock order used by last-active-admin transitions.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('engram_cloud_active_admin_guard'))`); err != nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: lock active admin guard: %w", err)
	}

	const q = `
		INSERT INTO cloud_principal_tokens (principal_id, token_prefix, token_hash, name, created_by_principal_id)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id::text, principal_id::text, token_prefix, '' AS token_hash, name, COALESCE(created_by_principal_id::text, ''), created_at, last_used_at, revoked_at, COALESCE(revoked_by_principal_id::text, ''), COALESCE(revocation_reason, '')`
	token, err := scanPrincipalToken(tx.QueryRowContext(ctx, q, values.principalID, values.tokenPrefix, values.tokenHash, values.name, values.createdByPrincipalID))
	if err != nil {
		return PrincipalToken{}, err
	}
	if audit.ActorSource == "managed_web" {
		metadata := make(map[string]any, len(audit.Metadata)+1)
		maps.Copy(metadata, audit.Metadata)
		metadata["id"] = token.ID
		audit.Metadata = metadata
	}
	if err := insertAuthAuditEvent(ctx, tx, audit); err != nil {
		return PrincipalToken{}, fmt.Errorf("%w: %w", ErrAuthAuditInsertFailed, err)
	}
	if err := tx.Commit(); err != nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: commit principal token audit tx: %w", err)
	}
	return token, nil
}

// RecoverStrandedAdminTokenWithAudit atomically issues a token to the sole
// enabled managed human admin only when no principal token exists anywhere in
// the deployment. With RevokeExisting, it may instead replace exactly one
// unused active token belonging to that admin. It is intentionally narrower
// than normal token issuance: it repairs only the partial state left by the
// historical bootstrap audit failure and preserves all grants. Explicit
// replacement remains available only while exactly one active token is unused.
func (cs *CloudStore) RecoverStrandedAdminTokenWithAudit(ctx context.Context, params RecoverStrandedAdminTokenParams, audit AuthAuditEvent) (PrincipalToken, error) {
	if cs == nil || cs.db == nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: not initialized")
	}
	tokenPrefix := strings.TrimSpace(params.TokenPrefix)
	if tokenPrefix == "" {
		return PrincipalToken{}, fmt.Errorf("cloudstore: token prefix is required")
	}
	tokenHash := strings.TrimSpace(params.TokenHash)
	if tokenHash == "" {
		return PrincipalToken{}, fmt.Errorf("cloudstore: token hash is required")
	}

	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: begin stranded admin token recovery tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Lock active human-admin rows first, matching normal issuance's row-then-
	// advisory-lock order. Re-read them after the guard is held so a concurrent
	// transition cannot make the recovery eligibility stale while waiting.
	if _, err := lockedEnabledHumanAdminIDsTx(ctx, tx); err != nil {
		return PrincipalToken{}, err
	}
	// Use the same transaction-scoped lock as first-admin creation and the
	// last-active-admin guard so recovery eligibility and token issuance cannot
	// race with those safety-critical admin transitions.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('engram_cloud_active_admin_guard'))`); err != nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: lock active admin guard: %w", err)
	}

	adminIDs, err := lockedEnabledHumanAdminIDsTx(ctx, tx)
	if err != nil {
		return PrincipalToken{}, err
	}
	if len(adminIDs) != 1 {
		return PrincipalToken{}, fmt.Errorf("%w: requires exactly one enabled managed human admin, found %d", ErrStrandedAdminRecoveryIneligible, len(adminIDs))
	}

	principalID := adminIDs[0]
	var tokenCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM cloud_principal_tokens`).Scan(&tokenCount); err != nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: count stranded admin recovery tokens: %w", err)
	}

	if tokenCount != 0 {
		if !params.RevokeExisting {
			return PrincipalToken{}, fmt.Errorf("%w: requires zero principal tokens, found %d", ErrStrandedAdminRecoveryIneligible, tokenCount)
		}
		var existing PrincipalToken
		var activeTokenCount int
		err := tx.QueryRowContext(ctx, `
			SELECT id::text, principal_id::text, last_used_at, revoked_at,
				(SELECT COUNT(*) FROM cloud_principal_tokens WHERE revoked_at IS NULL)
			FROM cloud_principal_tokens
			WHERE revoked_at IS NULL
			ORDER BY id
			LIMIT 1
			FOR UPDATE`).Scan(&existing.ID, &existing.PrincipalID, &existing.LastUsedAt, &existing.RevokedAt, &activeTokenCount)
		if errors.Is(err, sql.ErrNoRows) {
			return PrincipalToken{}, fmt.Errorf("%w: replacement requires exactly one active principal token, found 0", ErrStrandedAdminRecoveryIneligible)
		}
		if err != nil {
			return PrincipalToken{}, fmt.Errorf("cloudstore: lock active stranded admin recovery token: %w", err)
		}
		if activeTokenCount != 1 {
			return PrincipalToken{}, fmt.Errorf("%w: replacement requires exactly one active principal token, found %d", ErrStrandedAdminRecoveryIneligible, activeTokenCount)
		}
		if existing.PrincipalID != principalID || existing.LastUsedAt != nil {
			return PrincipalToken{}, fmt.Errorf("%w: replacement requires one unused active token owned by the sole enabled managed human admin", ErrStrandedAdminRecoveryIneligible)
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE cloud_principal_tokens
			SET revoked_at = NOW(), revoked_by_principal_id = $2, revocation_reason = $3
			WHERE id = $1 AND revoked_at IS NULL`, existing.ID, principalID, "stranded_admin_token_replaced")
		if err != nil {
			return PrincipalToken{}, fmt.Errorf("cloudstore: revoke stranded admin recovery token: %w", err)
		}
		if err := requireAffected(res, "principal token"); err != nil {
			return PrincipalToken{}, err
		}
	}

	const q = `
		INSERT INTO cloud_principal_tokens (principal_id, token_prefix, token_hash, name, created_by_principal_id)
		VALUES ($1, $2, $3, $4, $1)
		RETURNING id::text, principal_id::text, token_prefix, '' AS token_hash, name, COALESCE(created_by_principal_id::text, ''), created_at, last_used_at, revoked_at, COALESCE(revoked_by_principal_id::text, ''), COALESCE(revocation_reason, '')`
	token, err := scanPrincipalToken(tx.QueryRowContext(ctx, q, principalID, tokenPrefix, tokenHash, strings.TrimSpace(params.Name)))
	if err != nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: create stranded admin recovery token: %w", err)
	}

	// The store owns every durable recovery-marker dimension so callers cannot
	// create a lookalike marker or claim recovery for another principal.
	audit.ActorPrincipalID = ""
	audit.ActorSource = strandedAdminRecoveryAuditActorSource
	audit.TargetPrincipalID = principalID
	audit.Project = ""
	audit.Action = strandedAdminRecoveryAuditAction
	audit.Outcome = strandedAdminRecoveryAuditOutcome
	audit.ReasonCode = strandedAdminRecoveryAuditReason
	if err := insertAuthAuditEvent(ctx, tx, audit); err != nil {
		return PrincipalToken{}, fmt.Errorf("%w: %w", ErrAuthAuditInsertFailed, err)
	}
	if err := tx.Commit(); err != nil {
		return PrincipalToken{}, fmt.Errorf("cloudstore: commit stranded admin token recovery tx: %w", err)
	}
	return token, nil
}

func lockPrincipalTokenTargetTx(ctx context.Context, tx *sql.Tx, principalID string) error {
	var lockedPrincipalID string
	err := tx.QueryRowContext(ctx, `SELECT id::text FROM cloud_principals WHERE id = $1 AND enabled = TRUE FOR UPDATE`, principalID).Scan(&lockedPrincipalID)
	if errors.Is(err, sql.ErrNoRows) {
		return principalTokenTargetError(ctx, tx, principalID)
	}
	if err != nil {
		return fmt.Errorf("cloudstore: lock token principal: %w", err)
	}
	return nil
}

func lockedEnabledHumanAdminIDsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT p.id::text
		FROM cloud_principals p
		JOIN cloud_human_users h ON h.principal_id = p.id
		WHERE p.kind = $1 AND p.role = $2 AND p.enabled = TRUE
		ORDER BY p.id
		FOR UPDATE OF p`, PrincipalKindHuman, PrincipalRoleAdmin)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: find stranded admin recovery target: %w", err)
	}
	defer rows.Close()
	adminIDs := make([]string, 0, 2)
	for rows.Next() {
		var principalID string
		if err := rows.Scan(&principalID); err != nil {
			return nil, fmt.Errorf("cloudstore: scan stranded admin recovery target: %w", err)
		}
		adminIDs = append(adminIDs, principalID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cloudstore: iterate stranded admin recovery targets: %w", err)
	}
	return adminIDs, nil
}

type createPrincipalTokenValues struct {
	principalID          string
	tokenPrefix          string
	tokenHash            string
	name                 string
	createdByPrincipalID any
}

func normalizeCreatePrincipalTokenParams(params CreatePrincipalTokenParams) (createPrincipalTokenValues, error) {
	principalID := strings.TrimSpace(params.PrincipalID)
	if principalID == "" {
		return createPrincipalTokenValues{}, fmt.Errorf("cloudstore: principal id is required")
	}
	tokenPrefix := strings.TrimSpace(params.TokenPrefix)
	if tokenPrefix == "" {
		return createPrincipalTokenValues{}, fmt.Errorf("cloudstore: token prefix is required")
	}
	tokenHash := strings.TrimSpace(params.TokenHash)
	if tokenHash == "" {
		return createPrincipalTokenValues{}, fmt.Errorf("cloudstore: token hash is required")
	}
	return createPrincipalTokenValues{
		principalID:          principalID,
		tokenPrefix:          tokenPrefix,
		tokenHash:            tokenHash,
		name:                 strings.TrimSpace(params.Name),
		createdByPrincipalID: nullableID(params.CreatedByPrincipalID),
	}, nil
}

type principalTokenTargetQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func principalTokenTargetError(ctx context.Context, queryer principalTokenTargetQueryer, principalID string) error {
	var enabled bool
	err := queryer.QueryRowContext(ctx, `SELECT enabled FROM cloud_principals WHERE id = $1`, strings.TrimSpace(principalID)).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPrincipalNotFound
	}
	if err != nil {
		return fmt.Errorf("cloudstore: read token principal: %w", err)
	}
	if !enabled {
		return ErrPrincipalDisabled
	}
	return fmt.Errorf("cloudstore: token principal is unavailable")
}

func (cs *CloudStore) ListPrincipalTokens(ctx context.Context, principalID string) ([]PrincipalToken, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	const q = `
		SELECT id::text, principal_id::text, token_prefix, '' AS token_hash, name, COALESCE(created_by_principal_id::text, ''), created_at, last_used_at, revoked_at, COALESCE(revoked_by_principal_id::text, ''), COALESCE(revocation_reason, '')
		FROM cloud_principal_tokens
		WHERE principal_id = $1
		ORDER BY created_at ASC, id ASC`
	rows, err := cs.db.QueryContext(ctx, q, strings.TrimSpace(principalID))
	if err != nil {
		return nil, fmt.Errorf("cloudstore: list principal tokens: %w", err)
	}
	defer rows.Close()
	tokens := make([]PrincipalToken, 0)
	for rows.Next() {
		token, err := scanPrincipalToken(rows)
		if err != nil {
			return nil, fmt.Errorf("cloudstore: scan principal token: %w", err)
		}
		tokens = append(tokens, token)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cloudstore: iterate principal tokens: %w", err)
	}
	return tokens, nil
}

// FindPrincipalTokenByHash looks up a managed token record and its owning
// principal by the token's HMAC verifier hash. It is the storage-only
// production lookup consumed (through a package-boundary-safe adapter, since
// internal/cloud/auth already imports cloudstore and a direct cloudstore ->
// auth import would cycle) by cloudauth.ManagedTokenLookup at runtime, so
// managed cloud tokens can actually authenticate against a running
// `engram cloud serve` process rather than only in tests.
//
// Returns ErrPrincipalTokenNotFound (not sql.ErrNoRows) when no token matches
// tokenHash, so callers can map it to the auth package's own "unknown token"
// sentinel without leaking a database-specific error type. The returned
// PrincipalToken's TokenHash field is intentionally left blank, matching the
// same "never return the stored hash to a caller" convention already used by
// ListPrincipalTokens/CreatePrincipalToken — the caller already holds the
// hash it looked up with and never needs it echoed back.
func (cs *CloudStore) FindPrincipalTokenByHash(ctx context.Context, tokenHash string) (PrincipalToken, Principal, error) {
	if cs == nil || cs.db == nil {
		return PrincipalToken{}, Principal{}, fmt.Errorf("cloudstore: not initialized")
	}
	tokenHash = strings.TrimSpace(tokenHash)
	if tokenHash == "" {
		return PrincipalToken{}, Principal{}, fmt.Errorf("cloudstore: token hash is required")
	}
	const q = `
		SELECT t.id::text, t.principal_id::text, t.token_prefix, '' AS token_hash, t.name,
		       COALESCE(t.created_by_principal_id::text, ''), t.created_at, t.last_used_at, t.revoked_at,
		       COALESCE(t.revoked_by_principal_id::text, ''), COALESCE(t.revocation_reason, ''),
		       p.id::text, p.kind, p.display_name, p.role, p.enabled, p.created_at, p.updated_at
		FROM cloud_principal_tokens t
		JOIN cloud_principals p ON p.id = t.principal_id
		WHERE t.token_hash = $1`
	var token PrincipalToken
	var principal Principal
	err := cs.db.QueryRowContext(ctx, q, tokenHash).Scan(
		&token.ID, &token.PrincipalID, &token.TokenPrefix, &token.TokenHash, &token.Name,
		&token.CreatedByPrincipalID, &token.CreatedAt, &token.LastUsedAt, &token.RevokedAt,
		&token.RevokedByPrincipalID, &token.RevocationReason,
		&principal.ID, &principal.Kind, &principal.DisplayName, &principal.Role, &principal.Enabled,
		&principal.CreatedAt, &principal.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return PrincipalToken{}, Principal{}, ErrPrincipalTokenNotFound
	}
	if err != nil {
		return PrincipalToken{}, Principal{}, fmt.Errorf("cloudstore: find principal token by hash: %w", err)
	}
	return token, principal, nil
}

var ErrPrincipalTokenRevoked = errors.New("principal token is revoked")

// MarkPrincipalTokenUsed serializes enabled-state validation and usage against
// principal transitions and recovery. Lock principal before token, matching
// recovery's ordering; an UPDATE predicate alone cannot protect both rows.
func (cs *CloudStore) MarkPrincipalTokenUsed(ctx context.Context, tokenID string) error {
	if cs == nil || cs.db == nil {
		return fmt.Errorf("cloudstore: not initialized")
	}
	tokenID = strings.TrimSpace(tokenID)
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("cloudstore: begin token usage tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var principalID string
	err = tx.QueryRowContext(ctx, `SELECT principal_id::text FROM cloud_principal_tokens WHERE id = $1`, tokenID).Scan(&principalID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPrincipalTokenNotFound
	}
	if err != nil {
		return fmt.Errorf("cloudstore: find token usage principal: %w", err)
	}
	var enabled bool
	// NO KEY UPDATE blocks enabled-state changes and recovery's FOR UPDATE,
	// but permits FK KEY SHARE checks by concurrent token revocation.
	err = tx.QueryRowContext(ctx, `SELECT enabled FROM cloud_principals WHERE id = $1 FOR NO KEY UPDATE`, principalID).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPrincipalNotFound
	}
	if err != nil {
		return fmt.Errorf("cloudstore: lock token usage principal: %w", err)
	}
	if !enabled {
		return ErrPrincipalDisabled
	}
	var revokedAt *time.Time
	err = tx.QueryRowContext(ctx, `SELECT revoked_at FROM cloud_principal_tokens WHERE id = $1 AND principal_id = $2 FOR UPDATE`, tokenID, principalID).Scan(&revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPrincipalTokenNotFound
	}
	if err != nil {
		return fmt.Errorf("cloudstore: lock token usage: %w", err)
	}
	if revokedAt != nil {
		return ErrPrincipalTokenRevoked
	}
	// clock_timestamp is evaluated after waiting for locks, unlike NOW's
	// transaction-start time. GREATEST also preserves future stored values.
	if _, err := tx.ExecContext(ctx, `UPDATE cloud_principal_tokens SET last_used_at = GREATEST(last_used_at, clock_timestamp()) WHERE id = $1`, tokenID); err != nil {
		return fmt.Errorf("cloudstore: mark token usage: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("cloudstore: commit token usage: %w", err)
	}
	return nil
}

// RevokeDashboardToken checks ownership in the write itself. Only the managed
// admin route may revoke another principal's token.
func (cs *CloudStore) RevokeDashboardToken(ctx context.Context, tokenID, actorID, reason, ip string, administrative bool) error {
	if cs == nil || cs.db == nil {
		return fmt.Errorf("cloudstore: not initialized")
	}
	// The owner route accepts only exact IDs from the device listing.
	if !administrative {
		id, err := strconv.ParseInt(tokenID, 10, 64)
		if err != nil || strconv.FormatInt(id, 10) != tokenID {
			return ErrPrincipalTokenNotFound
		}
	}
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var owner, id string
	err = tx.QueryRowContext(ctx, `
		UPDATE cloud_principal_tokens
		SET revoked_at = NOW(), revoked_by_principal_id = $2, revocation_reason = $3
		WHERE id = $1 AND revoked_at IS NULL AND ($4 OR principal_id = $2)
		RETURNING principal_id::text, id::text`, tokenID, actorID, nullableText(reason), administrative).Scan(&owner, &id)
	if errors.Is(err, sql.ErrNoRows) {
		// Admin retries still redirect but never replace the first reason or event.
		if administrative {
			var revoked bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM cloud_principal_tokens WHERE id = $1 AND revoked_at IS NOT NULL)`, tokenID).Scan(&revoked); err != nil {
				return err
			}
			if revoked {
				return nil
			}
		}
		return ErrPrincipalTokenNotFound
	}
	if err != nil {
		return fmt.Errorf("cloudstore: revoke principal token: %w", err)
	}
	if err := dashboardAudit(ctx, tx, owner, AuthAuditEvent{
		ActorPrincipalID: actorID, ActorSource: "managed_web", Action: "token.revoke",
		Metadata: map[string]any{"id": id, "ip": ip},
	}); err != nil {
		return err
	}
	return tx.Commit()
}

func (cs *CloudStore) RevokePrincipalToken(ctx context.Context, tokenID, revokedByPrincipalID, reason string) error {
	if cs == nil || cs.db == nil {
		return fmt.Errorf("cloudstore: not initialized")
	}
	res, err := cs.db.ExecContext(ctx, `
		UPDATE cloud_principal_tokens
		SET revoked_at = COALESCE(revoked_at, NOW()), revoked_by_principal_id = $2, revocation_reason = $3
		WHERE id = $1`, strings.TrimSpace(tokenID), nullableID(revokedByPrincipalID), nullableText(reason))
	if err != nil {
		return fmt.Errorf("cloudstore: revoke principal token: %w", err)
	}
	return requireAffected(res, "principal token")
}

func (cs *CloudStore) CreateProjectGrant(ctx context.Context, params CreateProjectGrantParams) (ProjectGrant, error) {
	if cs == nil || cs.db == nil {
		return ProjectGrant{}, fmt.Errorf("cloudstore: not initialized")
	}
	principalID := strings.TrimSpace(params.PrincipalID)
	if principalID == "" {
		return ProjectGrant{}, fmt.Errorf("cloudstore: principal id is required")
	}
	project := normalizeCloudProjectGrant(params.Project)
	if project == "" {
		return ProjectGrant{}, fmt.Errorf("cloudstore: project is required")
	}
	const q = `
		INSERT INTO cloud_project_grants (principal_id, project, granted_by_principal_id)
		VALUES ($1, $2, $3)
		ON CONFLICT (principal_id, project) DO UPDATE SET project = EXCLUDED.project
		RETURNING principal_id::text, project, COALESCE(granted_by_principal_id::text, ''), created_at`
	return scanProjectGrant(cs.db.QueryRowContext(ctx, q, principalID, project, nullableID(params.GrantedByPrincipalID)))
}

func (cs *CloudStore) ListProjectGrants(ctx context.Context, principalID string) ([]ProjectGrant, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	numericPrincipalID, err := parseCloudPrincipalID(principalID)
	if err != nil {
		return nil, err
	}
	rows, err := cs.db.QueryContext(ctx, `SELECT principal_id::text, project, COALESCE(granted_by_principal_id::text, ''), created_at FROM cloud_project_grants WHERE principal_id = $1 ORDER BY project ASC`, numericPrincipalID)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: list project grants: %w", err)
	}
	defer rows.Close()
	grants := make([]ProjectGrant, 0)
	for rows.Next() {
		grant, err := scanProjectGrant(rows)
		if err != nil {
			return nil, fmt.Errorf("cloudstore: scan project grant: %w", err)
		}
		grants = append(grants, grant)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cloudstore: iterate project grants: %w", err)
	}
	return grants, nil
}

func (cs *CloudStore) RevokeProjectGrant(ctx context.Context, principalID, project string) error {
	if cs == nil || cs.db == nil {
		return fmt.Errorf("cloudstore: not initialized")
	}
	numericPrincipalID, err := parseCloudPrincipalID(principalID)
	if err != nil {
		return err
	}
	normalized := normalizeCloudProjectGrant(project)
	res, err := cs.db.ExecContext(ctx, `DELETE FROM cloud_project_grants WHERE principal_id = $1 AND project = $2`, numericPrincipalID, normalized)
	if err != nil {
		return fmt.Errorf("cloudstore: revoke project grant: %w", err)
	}
	_, _ = res.RowsAffected()
	return nil
}

func (cs *CloudStore) HasActiveAdmin(ctx context.Context) (bool, error) {
	if cs == nil || cs.db == nil {
		return false, fmt.Errorf("cloudstore: not initialized")
	}
	var exists bool
	if err := cs.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM cloud_principals WHERE role = $1 AND enabled = TRUE)`, PrincipalRoleAdmin).Scan(&exists); err != nil {
		return false, fmt.Errorf("cloudstore: has active admin: %w", err)
	}
	return exists, nil
}

func (cs *CloudStore) WouldRemoveLastActiveAdmin(ctx context.Context, principalID string) (bool, error) {
	if cs == nil || cs.db == nil {
		return false, fmt.Errorf("cloudstore: not initialized")
	}
	var role string
	var enabled bool
	err := cs.db.QueryRowContext(ctx, `SELECT role, enabled FROM cloud_principals WHERE id = $1`, strings.TrimSpace(principalID)).Scan(&role, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cloudstore: read admin candidate: %w", err)
	}
	if role != PrincipalRoleAdmin || !enabled {
		return false, nil
	}
	var count int
	if err := cs.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM cloud_principals WHERE role = $1 AND enabled = TRUE`, PrincipalRoleAdmin).Scan(&count); err != nil {
		return false, fmt.Errorf("cloudstore: count active admins: %w", err)
	}
	return count <= 1, nil
}

func (cs *CloudStore) InsertAuthAuditEvent(ctx context.Context, event AuthAuditEvent) error {
	if cs == nil || cs.db == nil {
		return fmt.Errorf("cloudstore: not initialized")
	}
	return insertAuthAuditEvent(ctx, cs.db, event)
}

type authAuditEventExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func insertAuthAuditEvent(ctx context.Context, exec authAuditEventExecutor, event AuthAuditEvent) error {
	actorSource := strings.TrimSpace(event.ActorSource)
	if actorSource == "" {
		return fmt.Errorf("cloudstore: actor source is required")
	}
	action := strings.TrimSpace(event.Action)
	if action == "" {
		return fmt.Errorf("cloudstore: action is required")
	}
	outcome := strings.TrimSpace(event.Outcome)
	if outcome == "" {
		return fmt.Errorf("cloudstore: outcome is required")
	}
	metadata, err := nullableJSON(event.Metadata)
	if err != nil {
		return err
	}
	_, err = exec.ExecContext(ctx, `
		INSERT INTO cloud_auth_audit_log (actor_principal_id, actor_source, target_principal_id, project, action, outcome, reason_code, metadata)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, nullableID(event.ActorPrincipalID), actorSource, nullableID(event.TargetPrincipalID), nullableText(event.Project), action, outcome, nullableText(event.ReasonCode), metadata)
	if err != nil {
		return fmt.Errorf("cloudstore: insert auth audit event: %w", err)
	}
	return nil
}

func (cs *CloudStore) ListAuthAuditEvents(ctx context.Context, query AuthAuditQuery) ([]AuthAuditEvent, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	limit := query.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := cs.db.QueryContext(ctx, `
		SELECT id::text, occurred_at, COALESCE(actor_principal_id::text, ''), actor_source, COALESCE(target_principal_id::text, ''), COALESCE(project, ''), action, outcome, COALESCE(reason_code, ''), metadata
		FROM cloud_auth_audit_log
		ORDER BY occurred_at DESC, id DESC
		LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: list auth audit events: %w", err)
	}
	defer rows.Close()
	events := make([]AuthAuditEvent, 0)
	for rows.Next() {
		var event AuthAuditEvent
		var metadata []byte
		if err := rows.Scan(&event.ID, &event.OccurredAt, &event.ActorPrincipalID, &event.ActorSource, &event.TargetPrincipalID, &event.Project, &event.Action, &event.Outcome, &event.ReasonCode, &metadata); err != nil {
			return nil, fmt.Errorf("cloudstore: scan auth audit event: %w", err)
		}
		if len(metadata) > 0 {
			if err := json.Unmarshal(metadata, &event.Metadata); err != nil {
				return nil, fmt.Errorf("cloudstore: decode auth audit metadata: %w", err)
			}
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cloudstore: iterate auth audit events: %w", err)
	}
	return events, nil
}

func scanPrincipal(scanner interface{ Scan(dest ...any) error }) (Principal, error) {
	var principal Principal
	if err := scanner.Scan(&principal.ID, &principal.Kind, &principal.DisplayName, &principal.Role, &principal.Enabled, &principal.CreatedAt, &principal.UpdatedAt); err != nil {
		return Principal{}, err
	}
	return principal, nil
}

func scanPrincipalToken(scanner interface{ Scan(dest ...any) error }) (PrincipalToken, error) {
	var token PrincipalToken
	if err := scanner.Scan(&token.ID, &token.PrincipalID, &token.TokenPrefix, &token.TokenHash, &token.Name, &token.CreatedByPrincipalID, &token.CreatedAt, &token.LastUsedAt, &token.RevokedAt, &token.RevokedByPrincipalID, &token.RevocationReason); err != nil {
		return PrincipalToken{}, err
	}
	return token, nil
}

func parseCloudPrincipalID(principalID string) (int64, error) {
	numericPrincipalID, err := strconv.ParseInt(strings.TrimSpace(principalID), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("cloudstore: parse principal id: %w", err)
	}
	return numericPrincipalID, nil
}

func scanProjectGrant(scanner interface{ Scan(dest ...any) error }) (ProjectGrant, error) {
	var grant ProjectGrant
	if err := scanner.Scan(&grant.PrincipalID, &grant.Project, &grant.GrantedByPrincipalID, &grant.CreatedAt); err != nil {
		return ProjectGrant{}, err
	}
	return grant, nil
}

func requireAffected(res sql.Result, label string) error {
	rows, err := res.RowsAffected()
	if err != nil {
		return nil
	}
	if rows == 0 {
		return fmt.Errorf("cloudstore: %s not found", label)
	}
	return nil
}

func validPrincipalKind(kind string) bool {
	return kind == PrincipalKindHuman || kind == PrincipalKindServiceAccount
}

func validPrincipalRole(role string) bool {
	return role == PrincipalRoleAdmin || role == PrincipalRoleMember
}

func nullableID(value string) any {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return value
}

func nullableText(value string) any {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return value
}

func nullableJSON(metadata map[string]any) (any, error) {
	if len(metadata) == 0 {
		return nil, nil
	}
	if err := rejectSensitiveAuthAuditMetadata(metadata); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: encode auth audit metadata: %w", err)
	}
	return encoded, nil
}

// NormalizeProjectGrant exposes normalizeCloudProjectGrant's normalization
// rules to callers outside this package (specifically, the cmd/engram
// PrincipalProjectAuthorizer adapter wired into cloudserver at runtime) so a
// caller-presented project name can be compared against stored
// cloud_project_grants rows using the exact same normalization that
// CreateProjectGrant already applies when persisting a grant. Duplicating
// this normalization logic in another package instead of reusing it here
// would risk the two falling out of sync and silently breaking grant
// enforcement.
func NormalizeProjectGrant(project string) string {
	return normalizeCloudProjectGrant(project)
}

func normalizeCloudProjectGrant(project string) string {
	normalized, _ := store.NormalizeProject(project)
	normalized = strings.TrimSpace(normalized)
	if normalized == "" {
		return ""
	}
	var builder strings.Builder
	previousHyphen := false
	for _, r := range normalized {
		allowed := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_'
		if allowed {
			builder.WriteRune(r)
			previousHyphen = false
			continue
		}
		if !previousHyphen {
			builder.WriteByte('-')
			previousHyphen = true
		}
	}
	return strings.Trim(builder.String(), "-")
}

func guardLastActiveAdminTx(ctx context.Context, tx *sql.Tx, principalID string, nextRole string, nextEnabled bool) error {
	var currentRole string
	var currentEnabled bool
	err := tx.QueryRowContext(ctx, `SELECT role, enabled FROM cloud_principals WHERE id = $1 FOR UPDATE`, principalID).Scan(&currentRole, &currentEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cloudstore: read admin guard candidate: %w", err)
	}
	// All principal-targeted users of engram_cloud_active_admin_guard lock their
	// principal rows first, then acquire the advisory lock. This avoids an
	// advisory-to-row inversion with token issuance and recovery.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('engram_cloud_active_admin_guard'))`); err != nil {
		return fmt.Errorf("cloudstore: lock active admin guard: %w", err)
	}
	// Never revive a dashboard session or pending setup on re-enable.
	if currentEnabled && !nextEnabled {
		if _, err := tx.ExecContext(ctx, `UPDATE cloud_dashboard_credentials SET generation = generation + 1 WHERE principal_id = $1`, principalID); err != nil {
			return fmt.Errorf("cloudstore: invalidate dashboard sessions: %w", err)
		}
	}
	if currentRole != PrincipalRoleAdmin || !currentEnabled {
		return nil
	}
	if nextRole == PrincipalRoleAdmin && nextEnabled {
		return nil
	}
	var activeAdmins int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM cloud_principals WHERE role = $1 AND enabled = TRUE`, PrincipalRoleAdmin).Scan(&activeAdmins); err != nil {
		return fmt.Errorf("cloudstore: count active admins: %w", err)
	}
	if activeAdmins <= 1 {
		return ErrLastActiveAdmin
	}
	return nil
}

// auditKeyValueExempt reports whether a (key, value) pair should bypass the
// sensitive-key heuristic based on its value. issued_token is a boolean flag
// written by the bootstrap completion audit (see cloudBootstrapCompletionMetadata);
// it is exempt ONLY when the value is actually a bool, so the exemption cannot
// be used to smuggle a secret string under a trusted key name.
func auditKeyValueExempt(key string, value any) bool {
	if strings.EqualFold(strings.TrimSpace(key), "issued_token") {
		_, ok := value.(bool)
		return ok
	}
	return false
}

func rejectSensitiveAuthAuditMetadata(metadata map[string]any) error {
	for key, value := range metadata {
		if !auditKeyValueExempt(key, value) && sensitiveAuthAuditKey(key) {
			return fmt.Errorf("%w: %s", ErrSensitiveAuditMetadata, key)
		}
		if err := rejectSensitiveAuthAuditValue(value); err != nil {
			return err
		}
	}
	return nil
}

func rejectSensitiveAuthAuditValue(value any) error {
	if value == nil {
		return nil
	}
	reflected := reflect.ValueOf(value)
	for reflected.Kind() == reflect.Pointer || reflected.Kind() == reflect.Interface {
		if reflected.IsNil() {
			return nil
		}
		reflected = reflected.Elem()
	}
	switch reflected.Kind() {
	case reflect.Map:
		if reflected.Type().Key().Kind() != reflect.String {
			return nil
		}
		for _, key := range reflected.MapKeys() {
			keyText := key.String()
			entryValue := reflected.MapIndex(key).Interface()
			if !auditKeyValueExempt(keyText, entryValue) && sensitiveAuthAuditKey(keyText) {
				return fmt.Errorf("%w: %s", ErrSensitiveAuditMetadata, keyText)
			}
			if err := rejectSensitiveAuthAuditValue(entryValue); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < reflected.Len(); i++ {
			if err := rejectSensitiveAuthAuditValue(reflected.Index(i).Interface()); err != nil {
				return err
			}
		}
	}
	return nil
}

func sensitiveAuthAuditKey(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	// token_prefix is the short, non-secret token prefix; it matches the
	// fragment heuristic below but never carries secret material. issued_token
	// is handled by auditKeyValueExempt instead, because it is only safe when
	// its value is the boolean flag the bootstrap completion audit records.
	if key == "token_prefix" {
		return false
	}
	for _, fragment := range []string{"token", "authorization", "cookie", "secret", "hash", "password", "bearer"} {
		if strings.Contains(key, fragment) {
			return true
		}
	}
	return false
}
