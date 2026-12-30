# Issue or reset managed dashboard access

Sign in as a dashboard administrator in managed mode. Under **Managed Users**,
create a user or open an existing username. Enable the account if necessary.
You cannot reset your own access here.

1. Verify the recipient's identity. Under **Dashboard Access**, choose
   **Issue Temporary Password**. This immediately replaces any previous
   password, authenticator and recovery codes and invalidates the user's
   dashboard sessions. Project permissions and device tokens do not change.
2. Copy the password now and deliver it with the username over a secure
   channel. No email is sent. Only the response to
   `POST /dashboard/admin/users/{principalID}/provisional` displays it.
   The audit event `recovery.issue` identifies the administrator and target,
   not the password.
3. Have the user sign in at `/dashboard/login` with that username and
   temporary password, leaving the code blank. This consumes the password
   and opens setup only. Choose a different password, enroll an authenticator,
   verify a TOTP code and save the recovery codes securely. Sign in again
   with the new credentials.

If the password is lost or setup is interrupted, issue another one. Neither
a device token nor a legacy dashboard session can perform this reset.

## Device access

Each user [creates their own device tokens](device-tokens.md). Administrators
can revoke them under **Managed Users**, but cannot issue them for another
account. In managed mode, `POST /dashboard/admin/users/{principalID}/tokens`
returns 403 for another user.
