package cloudstore

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
)

type managedGroupPeerKey struct{}

// WithManagedGroupPeer carries the authenticated dashboard request's peer
// to the transactional group audit. It does not grant administrator access.
func WithManagedGroupPeer(ctx context.Context, peer netip.Addr) context.Context {
	return context.WithValue(ctx, managedGroupPeerKey{}, peer)
}

func ManagedGroupPeer(ctx context.Context) (netip.Addr, bool) {
	peer, ok := ctx.Value(managedGroupPeerKey{}).(netip.Addr)
	return peer, ok
}

type Group struct {
	ID          string
	Name        string
	Description string
	MemberIDs   []string
	Projects    []string
}

// ListGroups includes empty groups and assignments to disabled users. Read the
// two sets independently so a group never expands to members × projects.
func (cs *CloudStore) ListGroups(ctx context.Context) ([]Group, error) {
	rows, err := cs.db.QueryContext(ctx, `SELECT g.id::text, g.name, g.description,
			COALESCE(a.principal_id::text, ''), COALESCE(a.project, '')
		FROM cloud_groups g LEFT JOIN (
			SELECT group_id, principal_id, NULL::text AS project FROM cloud_group_members
			UNION ALL
			SELECT group_id, NULL::bigint, project FROM cloud_group_projects
		) a ON a.group_id = g.id
		ORDER BY g.name, a.principal_id, a.project`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var groups []Group
	for rows.Next() {
		var g Group
		var member, project string
		if err := rows.Scan(&g.ID, &g.Name, &g.Description, &member, &project); err != nil {
			return nil, err
		}
		if len(groups) == 0 || groups[len(groups)-1].ID != g.ID {
			groups = append(groups, g)
		}
		current := &groups[len(groups)-1]
		if member != "" {
			current.MemberIDs = append(current.MemberIDs, member)
		}
		if project != "" {
			current.Projects = append(current.Projects, project)
		}
	}
	return groups, rows.Err()
}

// changeGroup checks the current administrator under a lock and audits only
// identifiers returned by successful mutations, never group names or free text.
func (cs *CloudStore) changeGroup(ctx context.Context, actor string, event AuthAuditEvent, query string, args ...any) (string, error) {
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, `SELECT p.id::text FROM cloud_principals p JOIN cloud_human_users h ON h.principal_id = p.id
		WHERE p.id = $1 AND p.enabled AND p.kind = 'human' AND p.role = 'admin' FOR SHARE OF p`, actor).Scan(&event.ActorPrincipalID)
	if err != nil {
		return "", fmt.Errorf("cloudstore: group administrator: %w", err)
	}
	var id string
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&id); err != nil {
		return "", fmt.Errorf("cloudstore: %s: %w", event.Action, err)
	}
	event.ActorSource = "dashboard"
	event.Metadata = map[string]any{"group_id": id}
	if peer, managed := ManagedGroupPeer(ctx); managed {
		event.ActorSource = "managed_web"
		if peer.IsValid() {
			event.Metadata["ip"] = peer.String()
		}
	}
	if err := dashboardAudit(ctx, tx, event.TargetPrincipalID, event); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return id, nil
}

func (cs *CloudStore) CreateGroup(ctx context.Context, actor, name, description string) (string, error) {
	return cs.changeGroup(ctx, actor, AuthAuditEvent{Action: "group.create"},
		`INSERT INTO cloud_groups (name, description) VALUES ($1, $2) RETURNING id::text`,
		strings.TrimSpace(name), strings.TrimSpace(description))
}

func (cs *CloudStore) UpdateGroup(ctx context.Context, actor, id, name, description string) error {
	_, err := cs.changeGroup(ctx, actor, AuthAuditEvent{Action: "group.update"},
		`UPDATE cloud_groups SET name = $2, description = $3 WHERE id = $1 RETURNING id::text`,
		id, strings.TrimSpace(name), strings.TrimSpace(description))
	return err
}

func (cs *CloudStore) DeleteGroup(ctx context.Context, actor, id string) error {
	_, err := cs.changeGroup(ctx, actor, AuthAuditEvent{Action: "group.delete"},
		`DELETE FROM cloud_groups WHERE id = $1 RETURNING id::text`,
		id)
	return err
}

func (cs *CloudStore) AddGroupMember(ctx context.Context, actor, id, principalID string) error {
	_, err := cs.changeGroup(ctx, actor, AuthAuditEvent{Action: "group.member.add", TargetPrincipalID: principalID},
		`INSERT INTO cloud_group_members (group_id, principal_id) VALUES ($1, $2) RETURNING group_id::text`,
		id, principalID)
	return err
}

func (cs *CloudStore) RemoveGroupMember(ctx context.Context, actor, id, principalID string) error {
	_, err := cs.changeGroup(ctx, actor, AuthAuditEvent{Action: "group.member.remove", TargetPrincipalID: principalID},
		`DELETE FROM cloud_group_members WHERE group_id = $1 AND principal_id = $2 RETURNING group_id::text`,
		id, principalID)
	return err
}

func (cs *CloudStore) GrantGroupProject(ctx context.Context, actor, id, project string) error {
	project = NormalizeProjectGrant(project)
	_, err := cs.changeGroup(ctx, actor, AuthAuditEvent{Action: "group.project.grant", Project: project},
		`INSERT INTO cloud_group_projects (group_id, project) VALUES ($1, $2) RETURNING group_id::text`,
		id, project)
	return err
}

func (cs *CloudStore) RevokeGroupProject(ctx context.Context, actor, id, project string) error {
	project = NormalizeProjectGrant(project)
	_, err := cs.changeGroup(ctx, actor, AuthAuditEvent{Action: "group.project.revoke", Project: project},
		`DELETE FROM cloud_group_projects WHERE group_id = $1 AND project = $2 RETURNING group_id::text`,
		id, project)
	return err
}

type GroupSource struct {
	ID   string
	Name string
}

type EffectiveProjectGrant struct {
	PrincipalID string
	Project     string
	Direct      bool
	Groups      []GroupSource
}

func (cs *CloudStore) ListEffectiveProjectGrants(ctx context.Context, principalID string) ([]EffectiveProjectGrant, error) {
	id, err := parseCloudPrincipalID(principalID)
	if err != nil {
		return nil, err
	}
	return cs.effectiveProjectGrants(ctx, "p.id = $1", id)
}

func (cs *CloudStore) ListEffectiveProjectUsers(ctx context.Context, project string) ([]EffectiveProjectGrant, error) {
	project = NormalizeProjectGrant(project)
	if project == "" {
		return nil, fmt.Errorf("cloudstore: project is required")
	}
	return cs.effectiveProjectGrants(ctx, "a.project = $1", project)
}

// Preserve every source in one snapshot. The primary keys guarantee at most
// one row per source, and ordering keeps each user's project rows together.
func (cs *CloudStore) effectiveProjectGrants(ctx context.Context, filter string, value any) ([]EffectiveProjectGrant, error) {
	rows, err := cs.db.QueryContext(ctx, `SELECT p.id::text, a.project, COALESCE(g.id::text, ''), COALESCE(g.name, '')
		FROM (
			SELECT principal_id, project, NULL::bigint AS group_id FROM cloud_project_grants
			UNION ALL
			SELECT m.principal_id, gp.project, m.group_id FROM cloud_group_members m JOIN cloud_group_projects gp USING (group_id)
		) a JOIN cloud_principals p ON p.id = a.principal_id
		LEFT JOIN cloud_groups g ON g.id = a.group_id
		WHERE p.enabled AND `+filter+` ORDER BY p.id, a.project, g.name`, value)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var grants []EffectiveProjectGrant
	for rows.Next() {
		var grant EffectiveProjectGrant
		var group GroupSource
		if err := rows.Scan(&grant.PrincipalID, &grant.Project, &group.ID, &group.Name); err != nil {
			return nil, err
		}
		n := len(grants)
		if n == 0 || grants[n-1].PrincipalID != grant.PrincipalID || grants[n-1].Project != grant.Project {
			grants = append(grants, grant)
		}
		current := &grants[len(grants)-1]
		if group.ID == "" {
			current.Direct = true
		} else {
			current.Groups = append(current.Groups, group)
		}
	}
	return grants, rows.Err()
}
