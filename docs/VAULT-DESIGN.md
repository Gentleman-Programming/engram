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
                              ├─ HTTP: makes one request, adds the credential for allowed hosts
                              └─ web login: logs in, in its own browser, and hands back the session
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
| `http-credential` | name, secret, allowed hosts, header template | Asks the broker to make one HTTPS request; the broker adds the header for allowed hosts only (not a proxy) | Responses, with the credential removed. Never the credential. |
| `web-login` | name, username, password, allowed origin, login path (optional, default `/`) | Asks the broker to log in; the broker types into a browser of its own, which the agent cannot reach, and submits | The session for that origin (cookies and localStorage, as Playwright storage state). Never the password. |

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
| 5 | Agent uses a credential against another destination | Each entry is bound to hosts or an origin; the broker refuses others and never follows a redirect with a credential | An allowed host that forwards what it receives (see "HTTP credentials") |
| 6 | Agent grants itself access | Grants are set only through the human surface; broker binds them to a session token the agent does not choose | Agent drives the desktop UI through computer use, if the user allowed that |
| 7 | Agent reads the vault file or the key from disk | File is encrypted; key exists only in broker memory after unlock; harness denies the vault directory | None for the file itself |
| 8 | Agent reads the broker's memory or attaches a debugger | Broker marks itself non-dumpable and tightens its process ACL | **Same OS user**: a determined process can defeat this on some systems |
| 9 | Agent reads a password after the login form is filled | The login runs in the broker's own browser, driven over a private pipe; the agent gets only cookies and localStorage, and none that holds the password | Page scripts of the target site see the password, as with any login. A same-user process can read that browser's memory or profile while it runs |
| 10 | Agent abuses what a grant gives (shell on the VPS, logged-in session) | Out of scope: that is the capability the user granted. Use least-privilege accounts and isolated test tenants | By design |
| 11 | Ambient credentials bypass the vault (user's `ssh-agent`, `~/.ssh/config`) | Harness removes `SSH_AUTH_SOCK` and similar from agent subprocesses and denies remote commands that do not go through the broker | Lexical guards are bypassable without a sandbox |
| 12 | Another process impersonates the broker's socket (renames it and binds its own) | Request proofs bound to one request, a one-minute window and single-use nonces; response proofs checked before the command reports anything | It can still make administrative commands fail, which is loud: the command reports that the reply did not come from the broker |
| 13 | One session takes another session's token | A harness hands the token on the command's standard input (`ENGRAM_VAULT_SESSION=-`), never in an environment; the broker keeps only its hash | The token is in the memory of the harness and of each short-lived command, which a process of the same user can read. Sessions separate cooperating agents, not hostile ones |
| 14 | A web login types the password into another site | The page and the form's action must both be on the allowed origin before anything is typed; a redirect elsewhere is refused | A site on the allowed origin that forwards what it receives |
| 15 | The session handed back is used beyond the test | Out of scope: a session acts as that user until it expires, like row 10. Use accounts of an isolated test tenant | By design |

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

## HTTP credentials (first version)

**Decision: a request operation, not a proxy.** The agent asks the broker to
make one request (`POST /v1/http`, `engram vault http`), in the same shape as
the SSH use. There is no CONNECT proxy and no TLS interception. A proxy that
adds a header to HTTPS traffic has to terminate TLS, which needs a local
certificate authority that every client of the agent trusts; that CA would be
a new secret on disk and a way to read any TLS traffic of the user. A request
operation needs none of that: the broker is the TLS client, checks the server
certificate against the system roots, and the agent sees only the response.
The cost is that an agent cannot point an arbitrary program at the
credential; it uses the broker's command or route.

Rules, all enforced in the broker:

1. The entry must be granted, exist, be an `http-credential` and still have
   the allowed hosts and template it had when granted. Otherwise the agent
   gets the same refusal as for an entry it was never granted, on this route
   and on the SSH route.
2. The URL must be `https`, with no user name or password. Its host is
   compared, lowercased and with one trailing dot removed, against the
   allowed hosts normalized the same way; a non-ASCII host is refused. An
   allowed host without a port allows only port 443; `host:port` allows only
   that port. There are no wildcards or suffix matches, and an IP address
   matches only if it is listed as written.
3. The header comes from the entry's template, `Name: value with {secret}`.
   The secret is borrowed from the vault for the duration of the request and
   zeroed after. A template the broker cannot send (a header it owns, such as
   `Host`, `Connection` or `Proxy-*`), or a secret that cannot be a header
   value, is refused and audited as `entry_invalid`. So is a secret that
   starts or ends with a space or tab: servers trim those from header values,
   so an echo would come back without them and the redaction would miss it.
   Each case has its own message: a bad template points at `--header`, a bad
   secret says to store the entry again with a credential without leading or
   trailing blanks or control characters. Neither repeats the secret.
4. The caller may not send the template's header (in any case), `Host`,
   `Proxy-*`, `Connection`, `Transfer-Encoding`, `Content-Length`,
   `Accept-Encoding`, `Upgrade`, `TE`, `Trailer`, `Range` or `If-Range`, nor
   `Authorization` and `Cookie` when the template sets one of them; nor any name or value with
   CR, LF or NUL. Methods: GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS.
5. Redirects are never followed: a 3xx is returned as it came, so the
   credential goes to no host, and no path, the caller did not name.
6. The request body is at most 1 MiB. The broker waits at most 30 seconds for
   the response headers and at most 60 seconds for each wait for more body
   bytes from the host (time spent writing to a slow caller does not count),
   gives the whole request (sending the body included) at most 5
   minutes, streams the body and cuts it at 10 MiB, saying so in the last
   frame (the limit counts the decoded body). A time limit ends the request
   with an error frame and an `error` audit line. A failed request is
   reported with a fixed message per kind of failure (certificate did not
   verify, could not connect, connection failed, malformed response, timed
   out, a proxy setting that is not valid so nothing was sent; anything else
   is only "the request failed"), never with the transport's error text, which can quote bytes the
   host sent in an escaped form the redaction would not match. The request is cancelled when the caller disconnects. The
   transport is used only for these requests; TLS verification is always on,
   and the process's HTTPS proxy settings are honored.
7. The response comes back as NDJSON frames: the status and headers, then
   the body in base64 frames, then an end or error frame. Hop-by-hop response
   headers are dropped; the others, `Set-Cookie` included, are kept.
8. Every occurrence of the exact secret bytes in a response header value or
   in the body is replaced with `[redacted]`, also when it is split across
   reads. When the body is cut at the limit, an ending that could be the
   start of the secret is dropped. The broker asks for gzip and decodes it
   itself, reading every `Content-Encoding` line and every comma-separated
   value: a response is passed on only with no encoding, `identity`, or a
   single `gzip`. Any other encoding, or more than one layer, is not passed
   on, because the redaction could not see inside it. Neither is a
   partial response (`206` or a `Content-Range` header): an echoed secret
   returned in ranges would reach the agent in pieces no single response
   contains. A response header whose name contains the secret, in any case,
   is dropped.
9. The audit log gets a `started` line before the request is sent and an
   outcome line after: operation `http`, destination
   `METHOD host[:port]/path` without the query string (cut at 256 bytes), and
   outcome `status:NNN`, `denied`, `entry_invalid` or `error`.

Honest limits:

- The response of an allowed host is trusted not to transform the credential.
  Only the exact bytes are recognized: a host that returns it encoded
  (base64, JSON-escaped, URL-encoded, reversed) gets it past the redaction. Grant credentials only for hosts you
  trust with them, which you already do by giving them the credential.
- The agent can make the allowed host act for it: any request the API
  accepts with that credential, the agent can make. That is the point of the
  grant. Use credentials scoped to what the agent needs.
- DNS is resolved by the broker when the request is made. Whoever controls
  name resolution on the machine, or the allowed host's DNS, decides which
  server gets the request; TLS verification is what ties it to the host name.
- The header value is a Go string while the request is built and sent, so
  that copy cannot be zeroed; it is left to the garbage collector.

## Web login (first version, isolated mode)

**Decision: the vault logs in with a browser of its own and hands the agent
the session.** The agent asks (`POST /v1/login`, `engram vault login`); the
broker starts an installed Chromium-based browser, types the user name and
the password there, submits, and returns the cookies and localStorage the
site set, in Playwright's storage state shape. The agent loads that into its
own browser.

**Decision (2026-12-10): typing into the agent's own browser is not offered.**
In that browser the agent controls the page. A live check of one agent
browser showed it accepts a script that runs before the page's own scripts,
so the agent could record the password while it is typed; the only promise
left would be that the model is not given the password as text, which is not
the guarantee this vault makes. The same check showed that a session can be
loaded into such a browser from outside (cookies and localStorage can be
set), so the isolated mode works with it. To record a complete login on
video, use a demo account whose password does not matter, without the vault.

Why a private pipe and not a debugging port: a DevTools port on localhost is
reachable by every process of the user, the agent included, and gives full
control of the browser (read the fields, run scripts, read cookies). The
broker starts the browser with `--remote-debugging-pipe` and never with
`--remote-debugging-port`. On Linux and macOS the protocol runs over file
descriptors 3 and 4, passed with `exec.Cmd.ExtraFiles`; on Windows over two
anonymous pipes whose handles are inherited explicitly
(`--remote-debugging-io-pipes`, `SysProcAttr.AdditionalInheritedHandles`)
while the broker's ends are not inheritable. Messages are JSON, each ended
by a NUL byte.

The browser: `ENGRAM_VAULT_BROWSER` in the broker's environment if set (a
human setting), else the usual install locations of Chrome, Edge and
Chromium, then, on Linux, their names on `PATH`. It runs with a new profile
directory inside the vault directory (owner-only, and denied to agents by
the harness), with sync, extensions, background networking, component
updates and pings off, headless unless the request asks to show it. Its
output is discarded, since it can echo page console text.

Flow, all in the broker:

1. The entry must be granted, exist, be a `web-login` and still have the
   origin and login path it had when granted; otherwise the same refusal as
   on the other routes. Its origin must be `https`, or `http` for
   `localhost` and `127.0.0.1` only: that traffic stays on the machine, so
   an app running locally can be tested (the store accepts exactly the same
   origins). A host that is not ASCII must be stored in its `xn--`
   (punycode) form. Origins are compared as the browser reports them:
   lower-case host, no trailing dot, no default port; stored data is not
   rewritten. An entry that cannot be used (not https, a non-ASCII host, no
   user name, no password) gets its own fixed message.
2. Open origin plus login path; poll until the document has loaded (a single
   load event proved unreliable). If the page is not on the allowed origin,
   for example after a redirect to an identity provider, stop.
3. In an isolated world (the page's scripts cannot replace the functions it
   calls), find the first visible password field and, in the same form, the
   last visible text or email field before it; a form built by scripts gets
   up to 5 seconds to appear. Refuse if the form's resolved action is on
   another origin.
4. Focus each field through the protocol (`DOM.focus`), check that it has
   focus and the page is still on the origin, and type with
   `Input.insertText`. Submit with `requestSubmit()` evaluated in the page:
   key and bare mouse events proved unreliable in a visible window. The
   action origin is checked again just before submitting.
5. Poll until the page shows the result: a new document, or the same one
   without a visible password field. A new document still showing a password
   field means the login failed (wrong credentials, a second factor, a
   captcha); a page on another origin is refused.
6. Read the cookies the browser would send to the allowed origin
   (`Network.getCookies` for the origin's URLs only, kept only if their
   domain is the origin's host or a parent of it) and the origin's
   localStorage, read in one evaluation together with the document's origin;
   if that origin is no longer the allowed one (the page moved on after
   the last check) the result is refused. If any cookie or storage name or
   value holds the password, the whole result is refused: a site that keeps
   the password client-side would hand it to the agent. "Holds" means: the
   exact bytes, or the bytes after percent-decoding up to three rounds,
   each round tried with `+` kept and read as a space, and with `%XX` above
   7F read as UTF-8 (`encodeURIComponent`) and as Latin-1 plus `%uXXXX`
   (JavaScript's `escape`), in upper- or lower-case hex.
7. Close the browser (`Browser.close`, then kill after 3 seconds), wait for
   it, and remove the profile, retrying for a few seconds because Windows
   keeps its files locked for a moment. This runs on every outcome, when the
   caller disconnects, and when the broker closes.

The whole login is bounded at 60 seconds. One login runs at a time per
broker; a login waiting for its turn counts the wait in its 60 seconds and,
when they run out, fails as `timeout` without starting a browser. When a
broker starts, it removes `login-*` profile directories that a killed broker
left in the vault directory; a link with that name is removed as a link,
never followed, and other files are left alone. Failures are fixed messages by class; nothing from the page (text,
title, URL beyond the origin, screenshots, console) reaches the agent, and
the user name and password appear in no message, log line or audit line.
The audit log gets a `started` line before the browser starts (no line, no
browser) and an outcome line: `ok`, `denied`, `entry_invalid`, or
`error:<class>`; the destination is the origin plus the login path.

Changing the login path or the origin of an entry ends its grants, as a
changed allowlist does.

Honest limits:

- What the agent receives is a session. A session cookie is not the
  password, but it acts as that user until it expires or the site ends it.
  Use accounts of an isolated test tenant.
- Not supported: second factors, captchas, logins split over several pages,
  identity providers on another origin, and sites that keep the session in
  something other than cookies and localStorage (sessionStorage, IndexedDB,
  memory).
- A password stored client-side in another encoding (base64, encrypted)
  is not recognized and would be handed over.
- The broker's browser runs as the same operating-system user: a determined
  process of that user can read its memory or its profile files while the
  login runs. This is the same-user limit of "Honest limit" above.
- The password is a Go string while it is sent to the browser, which cannot
  be zeroed; it is left to the garbage collector.
- With `--show`, the window shows the login to anyone at the screen.
- A page whose post-login view still shows a password field (a "change
  password" form) is reported as still on the login page.
- If the agent can change what the allowed origin serves (for example, it
  deploys the app under test), a page script can send the password anywhere
  as it is typed. The vault cannot prevent that. Grant a web-login only for
  an origin the agent cannot modify, or use an account whose password is
  worthless elsewhere.
- The user name is not treated as secret: it is listed with the entry, and a
  site cookie may contain it. During the run the browser profile holds the
  user name on disk; the password was not found there.
- The browser itself may contact its vendor's servers despite the flags that
  turn background networking off.
- A vault written with `login_path` and then modified by an older binary,
  which does not know the field, loses it; the entry then logs in at `/`.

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
| Engram | `internal/vault` (store, crypto), `engram vault` CLI, broker, SSH and HTTP brokering, web login, audit log |
| Gentle Shell | Session grants, tool-call guard, environment injection, TUI and desktop panel |
| Gentle AI | Installer rules that deny the vault directory in other agents |

## Non-goals

- Syncing or sharing vaults between machines or people.
- Injecting secrets as environment variables into arbitrary commands. It cannot
  be made non-disclosing.
- Protecting against an attacker who already controls the user's OS account
  outside the agent.
