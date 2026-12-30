# Groups and project access

Sign in to the **managed** dashboard as an administrator. A device token is not a web session. These controls are not available in legacy mode.

1. Open **Admin → Managed Users → Groups and project access** (`/dashboard/admin/groups`). Create a group with a unique name and an optional description.
2. Open the group. Choose a user and select **Add member**. Enter a project identifier and select **Assign project**. Repeat for other users and projects in any order. Use the same identifier as the local client (`docs`, not a repository URL or path). Assigning a grant does not create a project or enroll a local client.
3. To change the name or description, use **Save group**. **Remove member** and **Remove project** remove only that relationship. **Delete group** removes all of that group's relationships, not its users, projects or stored memories.

## Check access

- **User:** Open a managed user and select **Groups and effective projects**. Each effective project appears once with every source. The account page manages tokens and direct grants separately. A disabled account retains its assignments but has no effective access.
- **Group:** Open a group to inspect its members and assigned projects. Follow a user or project link to check other sources of access.
- **Project:** Enter an identifier in **Check project access**. The result shows the sync policy, authorized groups (even empty groups) and enabled users with each grant marked as direct, inherited or both. **Project controls** opens the existing policy page. Pausing sync blocks synchronization without removing grants.

For example, if `docs` appears with **Direct**, **Backend** and **Frontend**, removing the direct grant and Backend membership still leaves access through Frontend. Changes apply at the next authorization check without a new login or token.

## Dashboard routes

All paths below are relative to `/dashboard/admin`. Reads and writes require a managed administrator web session. Use the dashboard forms for writes.

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `groups`, `groups/{groupID}` | List groups or inspect one group |
| GET | `users/{principalID}/access`, `project-access?project=docs` | Inspect grants by user or project |
| POST | `groups`, `groups/{groupID}/update` | Create or edit using `name` and `description` |
| POST | `groups/{groupID}/add`, `groups/{groupID}/remove` | Change membership using `principal_id` |
| POST | `groups/{groupID}/grant`, `groups/{groupID}/revoke` | Change an assignment using `project` |
| POST | `groups/{groupID}/delete` | Delete the group |

Successful changes are audited with the administrator's identity. If a name or relationship already exists (409), or an item is no longer available (404), reopen the group list and check the current assignments before retrying.
