package cloudstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

type PublicationMode string

const (
	PublicationApproval PublicationMode = "approval"
	PublicationDirect   PublicationMode = "direct"
)

func (m PublicationMode) Valid() bool {
	return m == PublicationDirect || m == PublicationApproval
}

const projectPublicationSchema = `CREATE TABLE IF NOT EXISTS cloud_project_publication (
	project TEXT PRIMARY KEY,
	mode TEXT NOT NULL CHECK (mode IN ('direct', 'approval'))
)`

func (cs *CloudStore) PilotPublicationMode(ctx context.Context) (PublicationMode, error) {
	var mode PublicationMode
	err := cs.db.QueryRowContext(ctx, `
		SELECT mode FROM cloud_project_publication WHERE project = $1`, ApprovalPilotProject).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return PublicationApproval, nil
	}
	return mode, err
}

func (cs *CloudStore) SetPilotPublicationMode(ctx context.Context, mode PublicationMode, actor AuthAuditEvent) error {
	if !mode.Valid() {
		return fmt.Errorf("invalid publication mode")
	}
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO cloud_project_publication (project, mode) VALUES ($1, $2)
		ON CONFLICT (project) DO UPDATE SET mode = EXCLUDED.mode`, ApprovalPilotProject, mode); err != nil {
		return err
	}
	if err := insertAuthAuditEvent(ctx, tx, actor); err != nil {
		return err
	}
	return tx.Commit()
}
