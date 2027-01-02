package cloudstore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// AuthAuditFilter selects exact matches. Zero values leave a field unrestricted.
// From is inclusive and To is exclusive. Actor and Target are principal IDs;
// Resource is a project, group ID or token ID.
type AuthAuditFilter struct {
	From, To                                 time.Time
	Actor, Target, Resource, Action, Outcome string
}

// QueryAuthAudit returns the newest matching events and their count before pagination.
// As with ListAuthAuditEvents, limits outside 1..500 default to 100.
func (cs *CloudStore) QueryAuthAudit(ctx context.Context, filter AuthAuditFilter, limit, offset int) ([]AuthAuditEvent, int, error) {
	if cs == nil || cs.db == nil {
		return nil, 0, fmt.Errorf("cloudstore: not initialized")
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var from, to *time.Time
	if !filter.From.IsZero() {
		from = &filter.From
	}
	if !filter.To.IsZero() {
		to = &filter.To
	}

	// Count and page share a snapshot. Preserve the count even past the last page.
	const query = `
		WITH matches AS NOT MATERIALIZED (
			SELECT * FROM cloud_auth_audit_log
			WHERE ($1::timestamptz IS NULL OR occurred_at >= $1)
			  AND ($2::timestamptz IS NULL OR occurred_at < $2)
			  AND ($3::text = '' OR actor_principal_id::text = $3)
			  AND ($4::text = '' OR target_principal_id::text = $4)
			  AND ($5::text = '' OR project = $5 OR metadata->>'group_id' = $5
			       OR (action IN ('token.create', 'token.revoke') AND metadata->>'id' = $5))
			  AND ($6::text = '' OR action = $6)
			  AND ($7::text = '' OR outcome = $7)
		), page AS (
			SELECT * FROM matches ORDER BY occurred_at DESC, id DESC LIMIT $8 OFFSET $9
		)
		SELECT counts.total, COALESCE(page.id::text, ''), page.occurred_at,
		       COALESCE(actor_principal_id::text, ''), COALESCE(actor_source, ''),
		       COALESCE(target_principal_id::text, ''), COALESCE(project, ''),
		       COALESCE(action, ''), COALESCE(outcome, ''), COALESCE(reason_code, ''), metadata
		FROM (SELECT count(*) AS total FROM matches) counts LEFT JOIN page ON true
		ORDER BY page.occurred_at DESC, page.id DESC`
	rows, err := cs.db.QueryContext(ctx, query, from, to, filter.Actor, filter.Target, filter.Resource, filter.Action, filter.Outcome, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("cloudstore: query auth audit: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var total int
	events := make([]AuthAuditEvent, 0, limit)
	for rows.Next() {
		var event AuthAuditEvent
		var occurredAt *time.Time
		var metadata []byte
		if err := rows.Scan(&total, &event.ID, &occurredAt, &event.ActorPrincipalID, &event.ActorSource,
			&event.TargetPrincipalID, &event.Project, &event.Action, &event.Outcome, &event.ReasonCode, &metadata); err != nil {
			return nil, 0, fmt.Errorf("cloudstore: scan auth audit event: %w", err)
		}
		if occurredAt == nil {
			continue // count only
		}
		event.OccurredAt = occurredAt.UTC()
		if len(metadata) > 0 {
			if err := json.Unmarshal(metadata, &event.Metadata); err != nil {
				return nil, 0, fmt.Errorf("cloudstore: decode auth audit metadata: %w", err)
			}
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("cloudstore: iterate auth audit events: %w", err)
	}
	return events, total, nil
}
