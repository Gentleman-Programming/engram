# Start Engram Cloud with managed authentication

Use this for a new PostgreSQL deployment. It does not migrate an existing
administrator. Before enrollment, leaving `ENGRAM_CLOUD_AUTH_MODE` unset or
setting it to `legacy` preserves legacy authentication. An explicitly empty
or unknown mode stops startup. Never run legacy and managed servers together
against the same database.

1. Set `ENGRAM_DATABASE_URL` and `ENGRAM_CLOUD_AUTH_MODE=managed`. Remove
   `ENGRAM_CLOUD_TOKEN`, `ENGRAM_CLOUD_ADMIN`, `ENGRAM_CLOUD_INSECURE_NO_AUTH`
   and `ENGRAM_CLOUD_ALLOWED_PROJECTS` from the server. Managed startup rejects
   a nonblank global allowlist. Sync uses individual device tokens and project
   grants only.
2. Provision three independent random secrets through a secret manager.
   Keep them stable across restarts and identical on every replica:

   | Variable | Required value |
   | --- | --- |
   | `ENGRAM_JWT_SECRET` | At least 32 bytes, not the development default. Rotating it invalidates web sessions, not device tokens. |
   | `ENGRAM_CLOUD_TOKEN_PEPPER` | At least 32 bytes. Changing it invalidates existing device tokens. |
   | `ENGRAM_CLOUD_TOTP_KEY` | Exactly 32 random bytes encoded with standard padded base64. Back it up securely; it decrypts enrolled authenticator seeds. |

3. For initial setup only, supply a random `ENGRAM_CLOUD_BOOTSTRAP_TOKEN`
   of at least 32 bytes. Never reuse any of the three secrets above, including
   the raw or base64-encoded TOTP key. Run `engram cloud serve` behind HTTPS.
   Open `/dashboard/bootstrap`, enter the token and administrator username,
   choose a password, scan the QR code and verify an authenticator code.
   Store the one-time backup codes securely.
4. Remove the bootstrap token and restart. Sign in at `/dashboard/login`
   with username, password and authenticator code. The database remembers
   enrollment: restoring the bootstrap token cannot reopen setup, and
   legacy startup is refused even in insecure mode. Device tokens cannot
   sign in to the dashboard.
