# Device tokens for managed Engram Cloud

Sign in to the [managed dashboard](managed-startup.md) as a member or administrator.
Choose **Device tokens** (`/dashboard/tokens`), enter a device name, and select
**Create token**. Copy the secret now: the dashboard shows it only once. Use a
different token for each installation. These credentials authorize sync, not
dashboard login or administration.

## Connect a local installation

On the **client**, set the server URL and supply the token through your secret
manager as `ENGRAM_CLOUD_TOKEN`. For an interactive Bash session:

```bash
engram cloud config --server https://cloud.example.org
read -rsp 'Device token: ' ENGRAM_CLOUD_TOKEN
export ENGRAM_CLOUD_TOKEN
```

For background sync without that environment variable, the local data directory's
`cloud.json` (normally `~/.engram/cloud.json`) accepts a plaintext fallback.
Keep it readable only by your account (mode `0600` on Unix), preserve your
existing server URL and replace the placeholder locally:

```json
{"server_url":"https://cloud.example.org","token":"YOUR_DEVICE_TOKEN"}
```

`ENGRAM_CLOUD_TOKEN` overrides the file's token. Remove stale overrides when
switching credentials. Do not put a device token in the managed server's environment.

Local project enrollment is separate: run `engram cloud enroll my-project`
for a project you want to sync. Enrollment doesn't grant cloud permissions.
All devices share your current project access for both upload and download.

## Lost device or token

Check the device name, status and last use in **Device tokens**. Choose **Revoke**
beside the lost laptop to stop its sync without disconnecting your desktop.
An administrator can also revoke a token without seeing its secret. Create a
replacement if needed. Revocation doesn't erase data already stored locally.

If the dashboard cannot record the revocation in the audit log, the revocation
fails and the token remains active. Resolve the audit error, retry **Revoke**,
and confirm the device shows **Revoked**.
