# Rehearse managed Engram Cloud over HTTPS

**Use synthetic data and dedicated test accounts only.** Keep access restricted to testers. Before considering real users, verify that signing out invalidates the session on every replica and that a separate browser session still works.

This opt-in [Compose example](compose.staging.yml) builds this branch, not the published legacy image. It does not configure TLS or schedule backups for you.

## Prepare a dedicated host

Use Docker Engine 28+ and Compose v2 with `--wait`. From the root of a clean checkout, record the commit for recovery. The [Dockerfile](../../docker/cloud/Dockerfile) copies the whole build context: keep credentials, certificates and backups outside it. Restrict Docker access; operators with inspect access can read container environments.

Have your secret manager export these independent values into Bash, without shell tracing or a dotenv file:

- `POSTGRES_PASSWORD`: 32 random bytes as hex, safe in the database URL. Keep it stable; PostgreSQL initializes credentials only on an empty volume.
- `ENGRAM_JWT_SECRET` and `ENGRAM_CLOUD_TOKEN_PEPPER`: each at least 32 random bytes, encoded as hex.
- `ENGRAM_CLOUD_TOTP_KEY`: exactly 32 random bytes in standard padded base64.
- `ENGRAM_CLOUD_BOOTSTRAP_TOKEN`: only for first enrollment, at least 32 independent random bytes as hex.

```bash
compose() { docker compose --env-file /dev/null -f docs/engram-cloud/compose.staging.yml "$@"; }
stage() { compose -p engram-staging "$@"; }
stage config --quiet
```

PostgreSQL 16 uses the project-scoped `engram-staging_pgdata` volume on durable host storage. It has no published port. Database traffic is plaintext inside the dedicated Compose network; do not attach other workloads. Only the host proxy should reach the app on `127.0.0.1:18080`. Block direct ingress to both services, including routed container addresses.

## Configure the existing host nginx proxy

Replace the hostname and use your existing TLS include with its matching certificate and key. Restrict ingress to the test network, reject unknown hosts and do not forward plaintext HTTP. Validate with `nginx -t` before reloading.

```nginx
server {
    listen 443 ssl;
    server_name staging.example.org;
    include snippets/staging-tls.conf;

    location / {
        client_max_body_size 8m; # Match Cloud's default sync push limit.
        proxy_pass http://127.0.0.1:18080;
        proxy_set_header Host $http_host;
        proxy_set_header X-Forwarded-Proto https;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header Forwarded "";
    }
}
```

## Enroll once and verify

1. Run `stage up -d --build`. Check `curl -fsS https://staging.example.org/health` returns `{"service":"engram-cloud","status":"ok"}`. From another host confirm ports 18080 and 5432 are unreachable.
2. Follow [managed startup](managed-startup.md) at `/dashboard/bootstrap`: enter the one-time token, create the administrator, verify TOTP and secure the backup codes.
3. Remove the bootstrap token from secret injection **and** the current shell, then recreate the app rather than restarting its old environment:

   ```bash
   unset ENGRAM_CLOUD_BOOTSTRAP_TOKEN
   stage up -d --no-deps --force-recreate cloud
   ```

4. Sign in afresh at `/dashboard/login` with password and TOTP. Confirm setup cannot reopen and the session cookie is Secure. Use an authorized [device token](device-tokens.md) to sync a synthetic project over HTTPS. Record a known observation and remote chunk count for recovery checks.

## Back up nightly and before changes

Schedule this Bash pipeline with failure alerts. Supply `AGE_RECIPIENT` (backup public key) and `BACKUP_FILE` (a unique path on protected off-host storage). Confirm the mount is present first. Only retain successful outputs; a failed pipeline can leave a partial file.

```bash
set -o pipefail
stage exec -T postgres pg_dump -U engram -d engram_cloud -Fc |
  age -r "${AGE_RECIPIENT:?}" -o "${BACKUP_FILE:?}"
```

Record the commit, time and secret versions with each successful backup. Define retention and check the latest successful timestamp daily. Back up the database password, JWT key, pepper and TOTP key in a separate recoverable vault. Keep the age decryption identity separate from the dumps and off the staging host. A volume alone is not a backup.

## Restore without touching staging

On an isolated **different host**, use the recorded checkout, the `compose` function above and a separate private HTTPS hostname. Inject a fresh database password and JWT key, the matching pepper and TOTP key, and **no bootstrap token**. Use a never-used project name; stop if its volume already exists. Supply the encrypted backup and a protected age identity via `AGE_IDENTITY` (identity path).

```bash
rehearse() { compose -p engram-rehearsal "$@"; }
rehearse up -d --wait postgres
set -o pipefail
age -d -i "${AGE_IDENTITY:?}" "${BACKUP_FILE:?}" |
  rehearse exec -T postgres pg_restore --exit-on-error --single-transaction -U engram -d engram_cloud
```

Only after both commands succeed, run `rehearse up -d --build cloud`. Repeat the HTTPS health and login checks. With an isolated client configured for rehearsal, check `engram sync --cloud --status --project <project>` against the recorded count, sync with the original test token and verify the observation in the dashboard. Record results and recovery time. On failure keep the endpoint closed and retry only in a new empty project.

**Rollback:** Close ingress and run `stage stop cloud`. Preserve the original volume; never use `down -v`. Rebuild the previous commit only against a compatible schema. Otherwise restore the pre-change backup into a fresh isolated deployment, reconcile any later writes and verify it before switching the proxy. Review the [production checklist](production-checklist.md) before considering real users.
