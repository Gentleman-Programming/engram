package cloudstore

import (
	"context"
	"fmt"
)

const productGroupSchema = `CREATE TABLE IF NOT EXISTS cloud_product_groups (
	name TEXT PRIMARY KEY
)`

const productGroupMembersSchema = `CREATE TABLE IF NOT EXISTS cloud_product_group_members (
	principal_id BIGINT REFERENCES cloud_principals(id) ON DELETE CASCADE,
	group_name TEXT REFERENCES cloud_product_groups(name) ON DELETE CASCADE,
	PRIMARY KEY (principal_id, group_name)
)`

const productGroupProjectsSchema = `CREATE TABLE IF NOT EXISTS cloud_product_group_projects (
	group_name TEXT REFERENCES cloud_product_groups(name) ON DELETE CASCADE,
	project TEXT NOT NULL,
	PRIMARY KEY (group_name, project)
)`

// ListAuthorizedProjects returns the union of direct grants and product group
// grants. The admin grant API continues to list and modify direct grants.
func (cs *CloudStore) ListAuthorizedProjects(ctx context.Context, principalID string) ([]string, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	id, err := parseCloudPrincipalID(principalID)
	if err != nil {
		return nil, err
	}
	rows, err := cs.db.QueryContext(ctx, `
		SELECT project FROM cloud_project_grants WHERE principal_id = $1
		UNION
		SELECT projects.project FROM cloud_product_group_members members
		JOIN cloud_product_group_projects projects ON projects.group_name = members.group_name
		WHERE members.principal_id = $1
		ORDER BY project`, id)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: list authorized projects: %w", err)
	}
	defer rows.Close()
	projects := make([]string, 0)
	for rows.Next() {
		var project string
		if err := rows.Scan(&project); err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}
