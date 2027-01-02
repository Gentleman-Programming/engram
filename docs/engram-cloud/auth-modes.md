# Choose and configure Engram Cloud authentication

**Use `managed` for a new team server.** Use `legacy` to keep existing bearer-token workflows or until you can migrate every device. This setting belongs to the Cloud server, not to the local SQLite client.

| Starting point | Follow this path |
| --- | --- |
| Empty database, password and TOTP login, individual grants and device tokens | [New managed server](#new-managed-server) |
| Empty database, shared sync token and project allowlist | [New legacy server](#new-legacy-server) |
| Existing legacy server, no migration planned | Keep its configuration. An upgrade alone does not enroll anyone. |
| Existing server moving to managed authentication | [Migrate an existing server](#migrate-an-existing-server). Do not bootstrap a second administrator. |
| Already enrolled, administrator locked out | [Recover the administrator](admin-recovery.md). Do not change modes. |

**After initial managed enrollment or `commit-managed`, PostgreSQL records the decision.** A restart with `legacy`, even with authentication disabled, is refused. You cannot switch back by editing the environment. Never run both modes against one database.

## Before starting

- Use an Engram build that includes these modes. For a source-built Docker example with private PostgreSQL and HTTPS, see [managed staging](staging.md). The [legacy Compose example](quickstart.md#vps--self-hosted-compose) is not a managed image recommendation.
- Prepare a private PostgreSQL database and a role able to initialize the schema. Review [production requirements](production-checklist.md) before exposing the service. **Back up before upgrading:** both modes prune audit records older than 90 days on startup and daily, including restored history.
- The examples show the **server process environment** for a native service behind a local HTTPS reverse proxy. Replace every placeholder through your secret manager. Do not copy literal values, commit secrets or assume the binary reads a `.env` file. In containers, pass the variables into the service and bind to `0.0.0.0` only on a protected network.
- Set `ENGRAM_DATABASE_URL` explicitly. The example uses a database hostname covered by its TLS certificate and assumes a trusted CA. Percent-encode reserved characters in credentials. Send HTTPS traffic to the loopback listener on port 8080. Keep setup private until the checks below pass.

### Server variable reference

| Variable | Authenticated `legacy` | `managed` |
| --- | --- | --- |
| `ENGRAM_CLOUD_AUTH_MODE` | `legacy` or omitted on an unmigrated database | `managed` required. Empty and unknown values fail in either mode. |
| `ENGRAM_JWT_SECRET` | Required, non-default; use at least 32 random bytes | Required, non-default, at least 32 bytes |
| `ENGRAM_CLOUD_TOKEN` | Required shared sync token | Remove from server |
| `ENGRAM_CLOUD_ADMIN` | Optional separate legacy dashboard admin token | Remove |
| `ENGRAM_CLOUD_ALLOWED_PROJECTS` | Required nonempty comma-separated allowlist | Remove; access comes from grants |
| `ENGRAM_CLOUD_TOKEN_PEPPER` | Required only for individual tokens | Required, at least 32 bytes; preserve across migration |
| `ENGRAM_CLOUD_TOTP_KEY` | Omit | Required: exactly 32 random bytes encoded as standard padded base64 |
| `ENGRAM_CLOUD_BOOTSTRAP_TOKEN` | Omit | Only for a new installation, at least 32 bytes. Remove after setup; never set during migration. |
| `ENGRAM_CLOUD_INSECURE_NO_AUTH` | Omit; local smoke tests only | Remove |

Generate each secret independently. Never reuse the TOTP key in raw or encoded form for another setting. Keep the JWT secret, pepper and TOTP key consistent across replicas. Changing the JWT secret ends browser sessions; changing the pepper breaks existing individual tokens. Losing the TOTP key prevents decryption of enrolled authenticator seeds.

## New managed server

```dotenv
ENGRAM_DATABASE_URL=postgres://engram:<encoded-password>@db.example.org:5432/engram_cloud?sslmode=verify-full
ENGRAM_CLOUD_HOST=127.0.0.1
ENGRAM_PORT=8080
ENGRAM_CLOUD_AUTH_MODE=managed
ENGRAM_JWT_SECRET=<independent-random-signing-secret>
ENGRAM_CLOUD_TOKEN_PEPPER=<independent-random-token-pepper>
ENGRAM_CLOUD_TOTP_KEY=<base64-of-32-random-bytes>
ENGRAM_CLOUD_BOOTSTRAP_TOKEN=<independent-first-setup-secret>
```

1. Start one instance with `engram cloud serve`. Open `https://cloud.example.org/dashboard/bootstrap` privately. Enter the bootstrap token and administrator username, choose a password, scan the QR code, verify a current authenticator code and store the backup codes securely.
2. **Remove `ENGRAM_CLOUD_BOOTSTRAP_TOKEN`** from the service configuration and recreate or restart the process with the updated environment. Sign in at `/dashboard/login` with the username, password and a fresh TOTP. Setup must not reopen.
3. [Give each person access](user-access.md) and grant the test project directly or through a [group](groups.md). Each user signs in and creates one [device token](device-tokens.md) per installation under `/dashboard/tokens`. Copy each token once. Device tokens cannot sign in to the dashboard.
4. [Verify access](#verify-access) before adding replicas. Keep the [managed startup reference](managed-startup.md) with the service configuration.

## New legacy server

```dotenv
ENGRAM_DATABASE_URL=postgres://engram:<encoded-password>@db.example.org:5432/engram_cloud?sslmode=verify-full
ENGRAM_CLOUD_HOST=127.0.0.1
ENGRAM_PORT=8080
ENGRAM_CLOUD_AUTH_MODE=legacy
ENGRAM_JWT_SECRET=<independent-random-signing-secret>
ENGRAM_CLOUD_TOKEN=<random-shared-sync-token>
ENGRAM_CLOUD_ADMIN=<different-random-dashboard-admin-token>
ENGRAM_CLOUD_ALLOWED_PROJECTS=smoke-project
```

1. Replace `smoke-project` with the intended projects. Start `engram cloud serve` and open `https://cloud.example.org/dashboard/login`. Use the separate admin token for legacy administration, not for client sync.
2. Give authorized clients the sync token. They share its access; removing one device may require rotating it for all clients. [Verify access](#verify-access).
3. Optional: to use individual tokens alongside legacy credentials, configure a dedicated pepper on the server and console and follow [CLI bootstrap](quickstart.md#managed-users-and-cli-bootstrap). This does **not** enable password and TOTP login. The global admin token does not grant account-management privileges.

## Verify access

On a clean test client, inject `ENGRAM_CLOUD_TOKEN` with the **device token** for managed or the **sync token** for legacy. It overrides a token in `cloud.json`. Use your own HTTPS hostname and authorized test project:

```sh
engram cloud config --server https://cloud.example.org
engram cloud enroll smoke-project
engram sync --cloud --project smoke-project
engram sync --cloud --status --project smoke-project
```

Repeat on a second test client. Save a harmless observation in the project, sync both clients, check the observation on the other client and in the dashboard, then repeat in reverse. Verify that a project outside the grants or allowlist is denied. A successful `/health` response alone does not prove access or database readiness. See [troubleshooting](troubleshooting.md) for authentication and permission errors.

## Migrate an existing server

Follow the [migration runbook](migration.md) in order. Move every client off shared tokens and verify two-way sync. Stop all replicas and take and test a **legacy backup before running `prepare-admin`**. Save the matching configuration. Keep the original pepper. With managed settings and **no bootstrap token**, run `prepare-admin` for the existing administrator. Rehearse privately, including every device, then stop all replicas again before `commit-managed`.

- **Before confirmation:** stop managed instances and restart with the saved legacy configuration. Preparation remains bound to that administrator.
- **After confirmation:** for access problems prefer [administrator recovery](admin-recovery.md). A backup from after confirmation still requires managed mode, the matching pepper and TOTP key. For a return to legacy, use the procedure below.

## Restore the pre-migration backup

This is disaster recovery, not an in-place downgrade. A restored snapshot omits later writes and can reactivate revoked credentials or old permissions. If no verified legacy backup exists, **stop**. Do not delete the enrollment marker or overwrite the live database.

1. Close ingress, pause device sync, stop every replica and disable automatic restarts. Preserve the current database, configuration and keys separately. Identify the exact pre-migration backup, corresponding build and configuration. Record the cutoff and account for later writes, grants and revocations before accepting the rollback.
2. On an isolated host, provision a **new empty database** with the required roles. Restore the verified pre-migration archive, not a post-confirmation dump. For a [custom-format archive encrypted with age](staging.md#restore-without-touching-staging), use Bash with the protected identity path, backup path and a PostgreSQL service definition pointing **only** to the empty recovery database. Confirm the target first. Stop if decryption or restore fails.

   ```bash
   set -o pipefail
   age -d -i "${AGE_IDENTITY:?}" "${BACKUP_FILE:?}" |
     pg_restore --exit-on-error --single-transaction --dbname="service=${RECOVERY_SERVICE:?}"
   ```

3. Point one compatible server at the restored database, not the original. Use the saved legacy settings, including the allowlist and matching pepper if applicable. Rotate the JWT secret to invalidate old browser sessions. Start privately and review users, credentials and grants against the current security record. Reapply revocations and replace exposed global secrets before allowing clients back.
4. Reconcile later changes with the retained database and local copies. Do not assume existing incremental cursors will replay missing data. Compare project contents, verify dashboard access, and run the [two-client checks](#verify-access) on isolated clients. If any data or access discrepancy remains, keep ingress closed.
5. Only after approval, switch the proxy to the verified service, bring up matching replicas and resume clients gradually. Recheck access and sync. Keep the original database offline and intact until recovery is accepted.
