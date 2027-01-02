[← Engram Cloud](README.md)

# Administer Engram Cloud

[Choose a mode and configure a server](auth-modes.md) for complete examples and the recovery decision before cutover.

**Choose `managed` for new installations.** People sign in to the dashboard with a password and TOTP. Each installation uses its own token for sync, never for dashboard or administrative access.

**Upgrading an existing server?** Leaving `ENGRAM_CLOUD_AUTH_MODE` unset or set to `legacy` preserves compatibility on an unmigrated database, including global credentials, the legacy project allowlist and any configured individual tokens. An upgrade does not migrate accounts. An empty or unknown mode stops startup.

Follow the [migration runbook](migration.md), not first-time bootstrap. Stop all legacy replicas before `prepare-admin`. Rehearse privately with the existing administrator and unchanged token pepper. Verify a fresh password and TOTP login and two-way sync on **every device** before `commit-managed`. If a check fails, stop the rehearsal and return to legacy configuration. Never run both modes together. After commit, the database refuses legacy or unset mode.

## Start a new service

1. Follow the [production checklist](production-checklist.md). Terminate TLS at a trusted ingress, keep PostgreSQL private, restrict console access and rehearse restoring protected backups in isolation. Back up local SQLite separately: it remains authoritative, and Cloud replication is not a backup.
2. Follow [managed startup](managed-startup.md) for exact key formats and server variables. Keep three independent secrets in a secret manager, stable across replicas and restarts. `ENGRAM_JWT_SECRET` signs web sessions, `ENGRAM_CLOUD_TOKEN_PEPPER` verifies device tokens, and `ENGRAM_CLOUD_TOTP_KEY` decrypts authenticator seeds. Protect recoverable copies separately from database backups.
3. Use `ENGRAM_CLOUD_BOOTSTRAP_TOKEN` only at `/dashboard/bootstrap`. Set the first administrator's password, scan the QR code, verify TOTP and store backup codes securely. Remove the bootstrap secret, restart and sign in at `/dashboard/login`. Restarting cannot reopen enrollment.

## Give a person access

1. At `/dashboard/admin/users`, create or open the enabled account and [issue a temporary password](user-access.md). Verify the recipient and deliver it privately. Signing in with the code blank consumes the password and opens setup only. The user must change it, enroll TOTP, verify a code and save backup codes before signing in normally. If interrupted, issue another password.
2. Grant the exact local project identifier directly on the user page or assign members and projects at `/dashboard/admin/groups`. Agree on distinct identifiers for repositories with the same name. A grant neither creates a project nor enrolls a client.
3. Check [effective access](groups.md) under **Groups and effective projects** or `/dashboard/admin/project-access?project=docs`. Each project appears once with every source. Removing a direct grant still leaves access through any remaining group. Remove the last source to deny both upload and download at the next authorization check, across all devices.
4. Use `/dashboard/admin/projects` to pause or resume project uploads without changing grants. **Pause is not access revocation.** Do not rely on it to block reads.

## Verify each installation

Have the user create a named token at `/dashboard/tokens` and copy it when shown. Follow [device configuration](device-tokens.md) on the client. `ENGRAM_CLOUD_TOKEN` overrides the plaintext `cloud.json` token. Check for stale overrides, including in background jobs.

For an authorized test project named `docs`, run on each client:

```sh
engram cloud enroll docs
engram cloud status
engram sync --cloud --project docs
engram sync --cloud --status --project docs
```

Status alone is not proof. Sync a harmless change and confirm it arrives on a second authorized client. Send a different change back and confirm receipt. With a test account lacking a grant, verify that uploads fail and downloads reveal no restricted changes. Local enrollment cannot override server policy. Removing access does not erase existing local copies.

## Sign out of the managed dashboard

A successful logout invalidates this browser session, including copies of its cookie, across restarts and replicas sharing PostgreSQL. Other sessions and device tokens keep working. **Upgrade every replica** before relying on this protection: older servers ignore revocations. If logout reports `logout unavailable` (HTTP 503), retry after service is restored; do not assume the session was revoked.

The startup migration needs permission to create `cloud_dashboard_session_revocations` and its index. Check table ownership for migrations and ensure the runtime role can read, insert and delete rows. PostgreSQL stores only the session digest and expiry there. Subsequent logouts remove expired entries without changing `dashboard.logout` events or other history in `cloud_auth_audit_log`.

## Respond to incidents

| Problem | Action and verification |
| --- | --- |
| Lost device | Revoke just that token under **Device tokens** or **Managed Users**. Confirm **Revoked**; if the audit write fails, the token remains active. Resolve the error and retry. |
| Compromised account | Disable the account, review grants and revoke affected tokens. Verify identity before restoring access. A [password and TOTP reset](user-access.md) invalidates web sessions, not device tokens or grants. |
| Administrator lost both authenticator and backup codes | Follow [console recovery](admin-recovery.md) for the enabled administrator. Use the hidden password prompts, complete one-time setup and verify a fresh login. Never restore the bootstrap token. |
| Exposed session key | Rotate `ENGRAM_JWT_SECRET` and retire every replica with the old key. Verify old sessions fail. Device tokens remain valid; changing the pepper would invalidate them all. |

Review the administrator-only [Audit Log](audit-log.md) at `/dashboard/admin/audit` for access and security events. Filter by UTC date, actor, target, resource, action or outcome. Protect CSV or JSON exports; each contains only the current page. The recorded peer may be a proxy. Check `/dashboard/admin/audit-log` separately for project pause activity.

Both audit logs follow [automatic 90-day retention](audit-log.md#automatic-retention). Back up the database before upgrading: the first cleanup includes historical events. The log is read-only in the dashboard, not immutable against database administrators. It is not a history of routine sync or memory edits. Keep secrets and memory contents out of incident reports. Password plus TOTP alone does not establish ENS compliance; assess remote access and device-token sync separately.
