package cloudstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const ApprovalPilotProject = "piloto-producto"

const approvalPilotSchema = `CREATE TABLE IF NOT EXISTS cloud_pilot_proposals (
	id BIGSERIAL PRIMARY KEY,
	author_id BIGINT NOT NULL REFERENCES cloud_principals(id),
	author_name TEXT NOT NULL,
	title TEXT NOT NULL,
	body TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	reviewer_id BIGINT REFERENCES cloud_principals(id),
	approved_at TIMESTAMPTZ,
	chunk_id TEXT
)`

var ErrPilotProposalNotFound = errors.New("approval pilot: proposal not found")
var ErrPilotSelfApproval = errors.New("approval pilot: author cannot approve their own proposal")
var ErrPilotPublicationPaused = errors.New("approval pilot: project sync is paused")

type PilotSubmission struct {
	ID        int64
	Published bool
}

type PilotProposal struct {
	ID         int64
	Author     string
	Title      string
	Body       string
	ChunkID    string
	CanApprove bool
}

func (cs *CloudStore) SubmitPilotProposal(ctx context.Context, authorID int64, author, title, body string) (PilotSubmission, error) {
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return PilotSubmission{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO cloud_project_publication (project, mode) VALUES ($1, $2)
		ON CONFLICT DO NOTHING`, ApprovalPilotProject, PublicationApproval); err != nil {
		return PilotSubmission{}, err
	}
	var mode PublicationMode
	if err := tx.QueryRowContext(ctx, `
		SELECT mode FROM cloud_project_publication WHERE project = $1 FOR SHARE`, ApprovalPilotProject).Scan(&mode); err != nil {
		return PilotSubmission{}, err
	}
	var id int64
	var created time.Time
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO cloud_pilot_proposals (author_id, author_name, title, body)
		VALUES ($1, $2, $3, $4) RETURNING id, created_at`, authorID, author, title, body).Scan(&id, &created); err != nil {
		return PilotSubmission{}, err
	}
	if mode == PublicationDirect {
		var enabled bool
		err := tx.QueryRowContext(ctx, `
			SELECT sync_enabled FROM cloud_project_controls WHERE project = $1 FOR SHARE`,
			ApprovalPilotProject).Scan(&enabled)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return PilotSubmission{}, err
		}
		if err == nil && !enabled {
			return PilotSubmission{}, ErrPilotPublicationPaused
		}
		if err := cs.publishPilotMemory(ctx, tx, id, authorID, author, title, body, created, nil); err != nil {
			return PilotSubmission{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return PilotSubmission{}, err
	}
	if mode == PublicationDirect {
		cs.invalidateDashboardProjects(ApprovalPilotProject)
	}
	return PilotSubmission{ID: id, Published: mode == PublicationDirect}, nil
}

func (cs *CloudStore) PilotSubmissionByAuthor(ctx context.Context, id, authorID int64) (PilotSubmission, error) {
	receipt := PilotSubmission{ID: id}
	err := cs.db.QueryRowContext(ctx, `
		SELECT chunk_id IS NOT NULL FROM cloud_pilot_proposals
		WHERE id = $1 AND author_id = $2`, id, authorID).Scan(&receipt.Published)
	if errors.Is(err, sql.ErrNoRows) {
		return PilotSubmission{}, ErrPilotProposalNotFound
	}
	return receipt, err
}

func (cs *CloudStore) ListPilotProposals(ctx context.Context, actorID int64, reviewer bool) ([]PilotProposal, error) {
	rows, err := cs.db.QueryContext(ctx, `
		SELECT id, author_name, title, body, COALESCE(chunk_id, ''), ($2 AND author_id <> $1 AND chunk_id IS NULL)
		FROM cloud_pilot_proposals WHERE $2 OR author_id = $1
		ORDER BY (chunk_id IS NULL) DESC, CASE WHEN chunk_id IS NULL THEN id END ASC, id DESC
		LIMIT 100`, actorID, reviewer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var proposals []PilotProposal
	for rows.Next() {
		var p PilotProposal
		if err := rows.Scan(&p.ID, &p.Author, &p.Title, &p.Body, &p.ChunkID, &p.CanApprove); err != nil {
			return nil, err
		}
		proposals = append(proposals, p)
	}
	return proposals, rows.Err()
}

func (cs *CloudStore) ApprovePilotProposal(ctx context.Context, id, reviewer int64) error {
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var authorID int64
	var author, title, body, priorChunk string
	var created time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT author_id, author_name, title, body, created_at, COALESCE(chunk_id, '')
		FROM cloud_pilot_proposals WHERE id = $1 FOR UPDATE`, id).
		Scan(&authorID, &author, &title, &body, &created, &priorChunk)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPilotProposalNotFound
	}
	if err != nil {
		return err
	}
	if authorID == reviewer {
		return ErrPilotSelfApproval
	}
	if priorChunk != "" {
		return nil
	}
	if err := cs.publishPilotMemory(ctx, tx, id, authorID, author, title, body, created, &reviewer); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	cs.invalidateDashboardProjects(ApprovalPilotProject)
	return nil
}

func (cs *CloudStore) publishPilotMemory(ctx context.Context, tx *sql.Tx, id, authorID int64, author, title, body string, created time.Time, reviewer *int64) error {
	payload, err := pilotProposalPayload(id, created.UTC(), title, body)
	if err != nil {
		return err
	}
	chunk, err := parseChunkData(payload)
	if err != nil {
		return err
	}
	mutations, err := materializedChunkMutations(ApprovalPilotProject, chunk)
	if err != nil {
		return err
	}
	chunkID := chunkIDFromPayload(payload)
	submission := WithManagedChunkSubmitter(ctx, authorID)
	if err := insertChunkRow(submission, tx, ApprovalPilotProject, chunkID, author, &created, payload); err != nil {
		return err
	}
	if err := cs.indexChunkSessionsWith(ctx, tx, ApprovalPilotProject, payload); err != nil {
		return err
	}
	if err := insertMaterializedMutations(ctx, tx, mutations); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE cloud_pilot_proposals SET chunk_id = $2, reviewer_id = $3,
			approved_at = CASE WHEN $3::BIGINT IS NOT NULL THEN NOW() END
		WHERE id = $1`, id, chunkID, reviewer)
	return err
}

func pilotProposalPayload(id int64, created time.Time, title, body string) ([]byte, error) {
	sessionID := fmt.Sprintf("piloto-producto-propuesta-%d", id)
	return json.Marshal(map[string]any{
		"sessions": []map[string]any{{
			"id": sessionID, "project": ApprovalPilotProject, "directory": "/engram/piloto-producto",
			"started_at": created, "ended_at": created,
		}},
		"observations": []map[string]any{{
			"sync_id": sessionID + "-memoria", "session_id": sessionID, "project": ApprovalPilotProject,
			"scope": "project", "type": "discovery", "title": title, "content": body, "created_at": created,
		}},
	})
}
