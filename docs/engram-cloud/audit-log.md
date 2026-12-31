# Audit Log

Sign in to the managed dashboard as an administrator and select **Audit Log** beside **Device tokens**. Members and bearer tokens cannot access the log or its downloads. The existing sync pause log at `/dashboard/admin/audit-log` is separate.

`GET /dashboard/admin/audit` shows security and administrative events, newest first. Combine any of these filters:

- `from` and `to`: inclusive UTC dates (`YYYY-MM-DD`). Use the same date for both to inspect one day.
- `actor` and `target`: principal IDs, not usernames.
- `resource`: exact project name, group ID or token ID. Never enter a token value.
- `action` and `outcome`: exact values, such as `token.revoke` and `success`.

**Filter** starts at page 1. Each page contains up to 50 events. Invalid dates, reversed ranges, repeated filters and invalid page numbers return HTTP 400. Use a positive decimal `page` without leading zeros.

**Export this page** downloads only the selected page with the same filters and order: `GET /dashboard/admin/audit/export.csv` or `GET /dashboard/admin/audit/export.json`. Each request reads the current log, so newer events can shift page boundaries. CSV prefixes possible spreadsheet formulas with an apostrophe; use the JSON array for original values.

For user creation, enable/disable, provisional access, direct grants and group changes in the managed dashboard, `managed_web` identifies the authenticated session source.

Project access denials during sync (`sync.authorize`, outcome `denied`) also record the IP when available. The IP is the immediate connection peer, not a value from `Forwarded` or `X-Forwarded-For`. Behind a reverse proxy, this is typically the proxy's IP, not the client's.

The view and downloads include event ID, UTC timestamp, actor, source, valid IP when available, action, target, project, group and token IDs, outcome and previous/new boolean values when recorded. They omit reasons, credentials and raw metadata. The dashboard cannot edit or delete events.

## Automatic retention

**Back up PostgreSQL before deploying this version.** The first pass includes historical rows. In every authentication mode, each `engram cloud serve` process runs cleanup in the background immediately after initialization and every 24 hours thereafter. It deletes events strictly older than 90 × 24 hours from both PostgreSQL tables: `cloud_auth_audit_log` (security and administration) and `cloud_sync_audit_log` (sync). Events exactly at the cutoff survive that pass.

Verify that the Cloud runtime role can `DELETE` from both tables. If cleanup fails, the server logs a warning and continues serving. Check database availability and permissions; cleanup runs again at the next scheduled pass.

Backups and exports have independent retention. Review your retention requirements separately; automatic cleanup does not establish ENS compliance.
