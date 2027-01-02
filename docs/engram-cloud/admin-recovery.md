# Recover a managed dashboard administrator

Use this procedure when an administrator has lost access to their authenticator and backup codes. Verify the administrator's identity and the exact username first. Anyone with console access and database write privileges can initiate a reset, so restrict both.

1. On a trusted server terminal, confirm that `ENGRAM_DATABASE_URL` points to the intended cloud database. Managed dashboard bootstrap must already be complete. This command cannot create the first administrator, enable a disabled account, or promote a member.
2. Replace `alice` with the affected administrator's username:

   ```sh
   engram cloud bootstrap recover-admin --username alice
   ```

   Recovery does not query the terminal for its background color, so terminals that ignore color queries no longer delay startup.

3. Enter a fresh, unique temporary password twice at the hidden prompts. Do not pass it in arguments, environment variables, or a pipe. After confirmation of issuance, deliver it privately to the administrator.
4. Have the administrator open `/dashboard/login` over HTTPS, enter their username and temporary password, and leave the old second factor blank. Signing in consumes the password and starts a restricted 10-minute setup session, not a dashboard session.
5. The administrator must choose a different password, enroll a new authenticator, confirm a valid TOTP, and save the new backup codes securely. Then sign in normally. If setup is interrupted or expires, repeat the console procedure with a fresh temporary password.

Issuance invalidates the account's existing dashboard sessions, previous setup session, old password, TOTP and backup codes. It does not revoke individual API tokens or change project grants. Check `recovery.issue` (source `console`), `recovery.start` and `recovery.finish` in the authentication audit trail. Successful issuance and its audit event commit together.
