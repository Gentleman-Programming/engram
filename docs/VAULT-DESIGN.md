# Engram Vault — design and threat model

Status: draft, not approved. Tracking document: `odd/tasks/engram-vault.md`.

## What it is

A local store of credentials and access targets that an AI agent can **use** but
never **read**. The user turns on switches that say which session may use which
entry. Everything is off by default. Once a switch is on, the agent uses the
entry without asking again.

## Two different guarantees

Password managers such as Bitwarden give one guarantee; the vault needs two.

| Guarantee | Adversary | How it is met |
|---|---|---|
| Vendor zero-knowledge | Gentleman Programming, Engram Cloud, anyone with a copy of the file | Secrets are encrypted on the user's machine with a key derived from the user's passphrase. The vault is never synced, exported or uploaded. |
| Agent non-disclosure | The model, and whatever it runs | The vault has no read operation. A broker process holds the key and performs the operation on the agent's behalf. |

The first is cryptography and is fully achievable. The second depends on a
process boundary and has limits, stated below.

## Architecture

```
user ──(TTY or desktop panel)──> engram vault CLI ──> vault file (encrypted)
                                                          │
agent ──(session token)──> broker (engram vault serve) ───┘
                              │  holds the key in memory only
                              ├─ SSH: runs/authenticates the connection
                              ├─ HTTP: proxy adds the credential for allowed hosts
                              └─ web login: fills and submits in one step
```

- **Vault file**: `<DataDir>/vault/`, separate from `engram.db`, so sync, export,
  cloud autosync and the Obsidian export cannot reach it by construction.
- **Broker**: started by the harness launcher (Gentle Shell), never by the
  agent. It is unlocked by the user. Each agent session gets its own random
  token; grants are attached to that token and die with the session.
- **Human surface**: secrets are typed only into a TTY prompt or the desktop
  panel. No CLI argument, MCP tool or HTTP route accepts a secret value.
- **Agent surface**: list entry names and kinds, and use a granted entry.
  Nothing returns a value.

## Entry kinds

| Kind | Stored | How the agent uses it | What the agent ends up holding |
|---|---|---|---|
| `ssh-target` | name, host, port, user; optionally a private key | `ssh` through the broker to that host and user only | A shell on that host. The key never leaves the broker. |
| `http-credential` | name, secret, allowed hosts, header template | Requests through the local proxy; the broker adds the header for allowed hosts only | Responses. Never the credential. |
| `web-login` | name, username, password, allowed origin | A vault-owned tool fills and submits the login form in one step | A logged-in browser session for that origin. |

An `ssh-target` without a key covers hosts that authenticate the device itself
(signed devices, Tailscale SSH). The vault then stores only the permission.

## Grants (the switches)

- A grant is `(session, entry)`. No grant, no use. Default: none.
- A grant is bound to the entry as it was when granted: its kind and its
  destination fields (host, user and port for an `ssh-target`; the bound
  hosts or origin for other kinds). If the entry is later replaced by another
  destination under the same name, the grant no longer applies until the user
  grants it again; the agent gets the same refusal as for an entry it was
  never granted, and the entry is hidden from its list.
- Only the user creates grants, from the TUI (`/gentle:customize`) or the
  desktop panel. The desktop RPC that sets them is not callable by the agent.
- "Default grants" per project may be saved by the user so that new sessions in
  that project start with them on.
- A granted use needs no confirmation. Every use is written to an audit log
  (time, session, entry, destination, outcome; never a value).

## Threat model

Assets: secret values; the vault key; the grants.

| # | Threat | Mitigation | Residual risk |
|---|---|---|---|
| 1 | Secret appears in the model context, transcript, logs or Engram memories | No read operation; values are never arguments or output; secret type redacts itself when printed | None known |
| 2 | Prompt injection asks the agent to reveal a secret | Same as 1: the agent has nothing to reveal | None known |
| 3 | Vault file is copied or backed up | Authenticated encryption with a passphrase-derived key | Weak passphrase |
| 4 | Vault leaves the machine through sync, export or cloud | Separate file outside every sync and export path; test that pins it | None known |
| 5 | Agent uses a credential against another destination | Each entry is bound to hosts or an origin; the broker refuses others | None known |
| 6 | Agent grants itself access | Grants are set only through the human surface; broker binds them to a session token the agent does not choose | Agent drives the desktop UI through computer use, if the user allowed that |
| 7 | Agent reads the vault file or the key from disk | File is encrypted; key exists only in broker memory after unlock; harness denies the vault directory | None for the file itself |
| 8 | Agent reads the broker's memory or attaches a debugger | Broker marks itself non-dumpable and tightens its process ACL | **Same OS user**: a determined process can defeat this on some systems |
| 9 | Agent reads a password after the login form is filled | Fill and submit are one broker step; the agent cannot run page scripts in between | Page scripts of the target site see the password, as with any login |
| 10 | Agent abuses what a grant gives (shell on the VPS, logged-in session) | Out of scope: that is the capability the user granted. Use least-privilege accounts and isolated test tenants | By design |
| 11 | Ambient credentials bypass the vault (user's `ssh-agent`, `~/.ssh/config`) | Harness removes `SSH_AUTH_SOCK` and similar from agent subprocesses and denies remote commands that do not go through the broker | Lexical guards are bypassable without a sandbox |
| 12 | Another process impersonates the broker's socket (renames it and binds its own) | Request proofs bound to one request, a one-minute window and single-use nonces; response proofs checked before the command reports anything | It can still make administrative commands fail, which is loud: the command reports that the reply did not come from the broker |
| 13 | One session takes another session's token | Not mitigated at this level: the token is in the agent's environment, which another process of the same user can read | Sessions separate cooperating agents, not hostile ones |

### Honest limit

Rows 8, 11, 12 and 13 share one cause: the agent and the broker run as the same
operating-system user, and Gentle Shell is not a sandbox
(`docs/permission-modes.md`). Three levels are possible:

1. **Level 1 — no disclosure path.** Rows 1 to 7. Stops accidental leaks and
   ordinary prompt injection. This is what the first release delivers.
2. **Level 2 — hardened broker.** Row 8 mitigations. Raises the cost of a
   deliberate attack; not a guarantee.
3. **Level 3 — real boundary.** The agent runs in an OS sandbox, or the broker
   runs as a different OS user. Only this level supports the claim "cannot be
   read in any way".

Until level 3 exists, documentation must say "the model is never given the
secret", not "the secret cannot be stolen".

## Cryptography

- Standard library only; no new dependency.
- Key derivation: PBKDF2-HMAC-SHA256, 600,000 iterations, 16-byte random salt.
- A random 256-bit data key encrypts the payload; the passphrase-derived key
  wraps the data key. Changing the passphrase rewraps the data key only.
- Cipher: AES-256-GCM, random 96-bit nonce per write, header bound as
  additional authenticated data so parameters cannot be downgraded.
- Writes are atomic (temporary file, then rename); file mode `0600`, directory
  `0700` on POSIX.
- The iteration count in a vault file is accepted only between the default and
  ten times the default.

Known limits of the file format:

- Changing the passphrase does not revoke an older copy of the file: the data
  key is unchanged, so the old copy and the old passphrase still unlock it.
  Revocation needs a rotation that creates a new data key (not built yet).
- Replacing the file with an older valid copy is not detected.
- A header altered by someone who also recomputes its checksum is reported as a
  wrong passphrase, not as tampering. Either way the vault does not open.

## Operating systems

The vault must work on Linux, macOS and Windows.

| Piece | Linux and macOS | Windows |
|---|---|---|
| File protection | mode `0600`, directory `0700` | protected ACL with one entry, for the owner |
| Broker transport | Unix domain socket inside the vault directory | Unix domain socket inside the vault directory (Windows 10 1803 or later); the directory's owner-only ACL controls access |
| Ambient SSH credentials to remove | `SSH_AUTH_SOCK` | OpenSSH agent named pipe |
| Broker hardening | non-dumpable process | restricted process ACL |

## Broker (first version)

`engram vault serve` runs in the foreground in a terminal, asks for the
passphrase and keeps the vault open in memory. It listens on a Unix domain
socket, `broker.sock`, inside the vault directory, and speaks HTTP over it.

**Two kinds of caller.**

- *Agent*: sends a session token (`Authorization: Bearer ...`). It can list
  the entries granted to its session and use them. It learns nothing about
  entries it was not granted, including whether they exist.
- *Administrator* (the human, later the harness): creates sessions and sets
  grants. Administrative commands read the passphrase from a terminal, like
  the other human commands, and open the vault locally. The passphrase is
  never sent. Both directions are authenticated with a proof key derived from
  the data key (HKDF-SHA256, info `engram vault admin proof v1`), which never
  leaves `internal/vault`:
  - *Request proof.* The caller picks a random 16-byte nonce, takes the
    current Unix time in nanoseconds and sends
    `X-Vault-Proof: <nonce hex>:<nanoseconds>:<proof hex>`, where proof is
    `HMAC(proof key, "req", nonce, nanoseconds, method, path, body)`, every
    field length-prefixed. The broker first checks that the time is within 60
    seconds of its own clock, then verifies the proof and that the nonce was
    not used, in one step. It remembers a nonce only after its proof verified
    and forgets it once its time is more than 60 seconds old, so a caller
    without the key can add nothing to the broker's memory, and a captured
    request cannot be replayed.
    Before any of that, the broker refuses a request stamped before it
    started. Used nonces live only in its memory, so without this a request
    held back by something on the socket, or already delivered to an earlier
    broker, could be replayed against a broker restarted within the minute,
    and stopping the broker would not end every session and grant.
  - *Response proof.* Every answer to a request whose proof verified carries
    `X-Vault-Response-Proof: HMAC(proof key, "resp", nonce, status, body)`.
    The command checks it against the exact status and body before it prints
    anything. Answers to requests whose proof failed carry no response proof,
    so the broker signs nothing for a caller without the key.

  Why the response is authenticated: a process running as the same user can
  rename `broker.sock` (a Unix socket stays connectable after a rename) and
  bind its own socket in its place. Without a response proof it could pass
  requests through and answer one of them, such as a revoke, with a forged
  success, so the human would believe a grant was removed while it is still
  active. With it, the forged answer is refused and the command says the
  reply did not come from the broker that holds the vault.

Sessions and grants live only in the broker's memory. Stopping the broker
ends every session and turns every switch off. A revoke always removes the
grant, even if its audit line cannot be written: refusing it would leave the
switch on.

**SSH targets.** The agent sends an entry name and one command line. The
broker runs the system `ssh` client itself, with a fixed set of options (batch
mode, no terminal, no agent or port forwarding, no local commands), the port
and user from the entry, and `--` before the host. Nothing the agent sends can
become an `ssh` option. Output is streamed back and the remote exit status is
returned. The connection authenticates with whatever the broker's own
environment has (the user's SSH agent, device authentication); the harness
removes those from the agent's environment. Targets with a stored private key
are not supported in this version.

**Audit log.** `audit.log` in the vault directory, one JSON line per attempt,
granted or denied: time, session, entry, operation, destination, command and
outcome. Never a secret value. A run gets a `started` line before `ssh`
starts, so it is on record even if the broker dies while it runs; if that
line cannot be written, `ssh` does not run. A second line records the
outcome. An entry name that is not a valid name is not written; the line
only marks it invalid, so a caller cannot fill the log with it.

## Broker driven by a harness

A harness (Gentle Shell) gives the user a panel with switches. For that it has
to administer the broker without asking for the passphrase on every change.

`engram vault serve --stdio` is the broker started as a child process of the
harness, administered over the child's standard input and output. The
protocol (version 2) is specified in `docs/VAULT.md`, "Driving the broker from
a harness". In short:

1. The harness asks the user for the passphrase once, with hidden input, and
   writes it as the first line of the child's standard input. This is the only
   place where the passphrase is read from a pipe; every other command still
   requires a terminal.
2. The second line is a channel key: 32 random bytes the harness generated.
3. Every later line, in both directions, is `<mac> <json>` with an
   HMAC-SHA256 under that key and a direction label, and request ids must
   only go up. A line that does not verify, or reuses an id, changes nothing
   and is audited as refused.
4. Requests: create a session, grant, revoke, list grants, list entries
   (names and metadata, never values).
5. When standard input closes, the broker stops. If the harness exits, every
   session and switch goes with it.

The pipe is not private. On Linux another process of the same user can open
`/proc/<pid>/fd/0` of the broker, or the matching descriptor of the harness,
with read-level ptrace access that Yama does not restrict; on Windows a
process of the same user may be able to duplicate the handle. This was reproduced in WSL:
a separate process wrote a `grant` line into the pipe of the first version and
the broker applied it, and the same route could read replies. Hence:

- every line is authenticated with the channel key, so a writer without the
  key changes nothing and cannot replay a line it saw;
- session tokens never travel on the pipe: the harness chooses each token,
  sends only its SHA-256, and no reply carries a token. The broker keeps only
  token hashes, also for sessions created over the socket;
- on Linux the broker sets `PR_SET_DUMPABLE` to 0 before it reads the
  passphrase, in both serve modes, so other processes of the user cannot
  open its `/proc/<pid>/fd` entries or read its memory.

The passphrase line is still exposed to a process that reads the pipe in the
instant it is written: the same exposure as typing it into a terminal that
another process of the same user can read. Not built: a restrictive process
ACL for the broker on Windows, and hardening of the harness process.

The harness keeps the channel key and the session tokens in its own memory.
It does not put tokens in the agent's environment: the agent gets tools
(`vault_entries`, `vault_ssh`) that the harness executes by running
`engram vault ssh` with the token set only for that one child process. The
model therefore never holds the token.

What this costs: the harness process holds the passphrase for an instant and
the channel key and session tokens for as long as it runs. A process of the
same user that can read the harness's memory or attach to it gets those; this
is the same-user limit again, not a new one.

## Where each piece lives

| Project | Piece |
|---|---|
| Engram | `internal/vault` (store, crypto), `engram vault` CLI, broker, SSH and HTTP brokering, audit log |
| Gentle Shell | Session grants, tool-call guard, environment injection, TUI and desktop panel |
| Gentle AI | Installer rules that deny the vault directory in other agents |

## Non-goals

- Syncing or sharing vaults between machines or people.
- Injecting secrets as environment variables into arbitrary commands. It cannot
  be made non-disclosing.
- Protecting against an attacker who already controls the user's OS account
  outside the agent.
