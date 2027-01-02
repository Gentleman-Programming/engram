# Migrate an existing Engram Cloud administrator

Upgrading does not switch authentication. Leave `ENGRAM_CLOUD_AUTH_MODE` unset
or set it to `legacy` until you schedule a maintenance window. **Only run
`commit-managed` after every client and the administrator have passed the
checks below.** The database marker prevents a return to legacy authentication.

## 1. Test each client in legacy mode

- If you only have global credentials, first configure a dedicated
  `ENGRAM_CLOUD_TOKEN_PEPPER` and create an enabled human administrator in
  legacy mode (`engram cloud bootstrap admin --username alice --issue-token`).
  Secure the token shown once. Otherwise use your existing administrator.
  If several administrators exist, choose one enabled human administrator
  for the rehearsal. Use that same account through cutover.
- Check each user's project grants and provide a separate individual token
  for each installation that still uses a global token. Keep existing individual
  tokens. Follow the [client configuration instructions](device-tokens.md#connect-a-local-installation);
  `ENGRAM_CLOUD_TOKEN` on the client overrides `cloud.json`.
- On **every device**, upload a harmless change in an enrolled, authorized
  project and confirm another client receives it. Send a different change back
  and verify it arrives. Check project restrictions too. Stop here if any test
  fails; the console cannot verify your devices for you.

## 2. Stop all replicas and prepare the existing account

Stop every replica and prevent automatic restarts. Save the legacy configuration
and take a protected database backup **before preparation**. Test the
[restore procedure](auth-modes.md#restore-the-pre-migration-backup) before
proceeding. Never run both modes against one database.

On the operator console and the private server, use the same `ENGRAM_DATABASE_URL`,
`ENGRAM_CLOUD_AUTH_MODE=managed` and [three independent keys](managed-startup.md).
**Keep the existing token pepper unchanged.** Unset `ENGRAM_CLOUD_BOOTSTRAP_TOKEN`,
`ENGRAM_CLOUD_TOKEN`, `ENGRAM_CLOUD_ADMIN`, `ENGRAM_CLOUD_ALLOWED_PROJECTS` and
`ENGRAM_CLOUD_INSECURE_NO_AUTH` on these hosts. Do not follow new-install bootstrap.

```sh
engram cloud bootstrap prepare-admin --username alice
```

Substitute the existing administrator's username throughout. Enter and confirm a
one-time password at the hidden terminal prompts. Never put passwords or codes in
arguments. Preparation neither creates a second administrator nor commits the
migration. If setup is interrupted, stop the server and repeat preparation for
the **same** administrator.

## 3. Rehearse privately

Run one isolated `engram cloud serve` instance behind private HTTPS. At
`/dashboard/login`, enter the username and temporary password. Choose a different
password, enroll an authenticator and save the backup codes securely. Sign in
again with the new password and a fresh authenticator code. Check administrator
access, existing projects and grants. Repeat the two-way sync checks from step 1
on **every device** against the private instance with individual tokens. If any
check fails, do not commit. Stop the private instance.

**Rollback before commit:** if a check fails, keep all managed instances stopped,
restore the legacy server configuration and restart in legacy mode. This does not
undo account preparation. Do not delete database rows or rotate tokens.

## 4. Commit with all servers stopped

```sh
engram cloud bootstrap commit-managed --username alice
```

Enter the new dashboard password and an unused six-digit authenticator code.
Wait for the next code if you just signed in. Backup codes and temporary passwords
cannot authorize this step. Both console commands use PostgreSQL directly.

After success, start every replica with the tested managed configuration. Verify
dashboard login and two-way sync again. Global credentials no longer work, and
legacy or unset mode cannot start. Neither command issues or revokes device tokens.
For lost dashboard access after commit, use [administrator recovery](admin-recovery.md).
Returning to legacy requires a [pre-migration restore](auth-modes.md#restore-the-pre-migration-backup), not a configuration change.
