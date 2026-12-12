# Engram Vault — user guide

The vault is a local, encrypted store of credentials and access targets: SSH
hosts, API keys for HTTP services and web logins. It lets AI agents *use*
entries you allow without ever being given the values. This guide covers what
exists today: the `engram vault` commands, and the broker that lets an agent
run commands on an SSH target and call an HTTPS API with a credential you
granted.

For the design, the threat model and the limits of each guarantee, read
[VAULT-DESIGN.md](VAULT-DESIGN.md).

## What is built and what is not

Built:

- The encrypted vault file and the commands to manage it.
- Entry metadata (names, kinds, hosts, users) can be listed; secret values are
  never printed by any command.
- The broker (`engram vault serve`): sessions, grants, an audit log, SSH to
  granted `ssh-target` entries that have no stored key, and HTTPS requests
  with granted `http-credential` entries, and web logins with granted
  `web-login` entries in a browser of the broker's own. See
  [Letting an agent use an entry](#letting-an-agent-use-an-entry),
  [Calling an API with an http-credential](#calling-an-api-with-an-http-credential) and
  [Logging in to a web app with a web-login](#logging-in-to-a-web-app-with-a-web-login).
- `engram vault serve --stdio`, the broker started and administered by a
  harness. See [Driving the broker from a harness](#driving-the-broker-from-a-harness).

Not built yet:

- SSH targets with a stored private key. Those entries can be stored and
  granted, but an agent cannot use them yet.
- Web logins that type into the agent's own browser, and logins with a second
  factor, a captcha, several steps or an identity provider on another origin.
- Session switches in the terminal UI or the desktop panel. A harness can
  build them on `engram vault serve --stdio`; without one, grants are set
  with `engram vault grant` and `engram vault revoke`.

## Secrets are typed only into a terminal

Every command that needs the vault passphrase or a secret value asks for it in
an interactive terminal, with echo off. There is no flag, positional argument
or environment variable that carries a passphrase or a secret. The one
exception is `engram vault serve --stdio`, which reads the passphrase from a
pipe written by the harness that started it; see
[Driving the broker from a harness](#driving-the-broker-from-a-harness).

If standard input is not a terminal (a pipe, a file, a script), the command
stops before reading anything:

```
engram vault: this command needs an interactive terminal; secrets are never read from arguments, pipes or environment variables
```

It exits with code 2. This is deliberate: an agent that runs `engram` through
a pipe can neither supply nor learn a passphrase (`serve --stdio` reads one,
but only to unlock the vault; it never prints one). It is not a barrier against
a program that creates its own pseudo-terminal; what protects the values is
that no command prints one.

If you type a secret where an argument goes, the command refuses it and does
not repeat it in the error message.

## Where the vault lives

`<data directory>/vault/vault.json`. The data directory defaults to `~/.engram`
and is set with `ENGRAM_DATA_DIR`. The vault is a separate file from
`engram.db`; sync, export, cloud and the Obsidian export do not read it.

## Commands

### `engram vault init`

Creates the vault. Asks for a new passphrase twice. An empty passphrase, two
different ones, or one shorter than 12 characters are refused and nothing is
created. The same rule applies when the passphrase is changed; a vault created
with a shorter passphrase still opens.

The passphrase is the only thing that protects a copy of the vault file:
whoever copies it, an agent with a shell included, can try passphrases on
another machine at the speed their hardware allows. Use several unrelated
words, or a long generated one kept in a password manager.

```
$ engram vault init
New passphrase:
Repeat new passphrase:
Vault created in /home/you/.engram/vault.
```

There is no way to recover a forgotten passphrase.

### `engram vault add <name> --kind KIND [options]`

Adds an entry. Asks for the vault passphrase, then for the secret value when
the kind has one. Names are 1-64 letters, digits, `.`, `_` or `-`, starting
with a letter or digit. If an entry with that name exists, the command fails
unless you pass `--replace`.

| Option | Applies to | Meaning |
|---|---|---|
| `--kind KIND` | all (required) | `ssh-target`, `http-credential` or `web-login` |
| `--host H` | `ssh-target` | Host name or IP address |
| `--port N` | `ssh-target` | Port, 1-65535 |
| `--user U` | `ssh-target`, `web-login` | Login user, or the user name of the web login |
| `--allow-host H` | `http-credential` | A host the credential may be sent to; repeat for more |
| `--header TEMPLATE` | `http-credential` | The header to send, with `{secret}` where the value goes |
| `--origin URL` | `web-login` | The only origin the login may be used on, e.g. `https://app.example.com` |
| `--login-path P` | `web-login` | The path of the login page on that origin, e.g. `/login` (default `/`), at most 2048 bytes; a query (`?...`) is allowed; no scheme, host, fragment (`#`), backslash, encoded slash (`%2f`, `%5c`), `..` segment, control or bidirectional characters |
| `--secret` | `ssh-target` | Also store a secret (one line); the other kinds always ask for theirs |
| `--replace` | all | Overwrite an existing entry with the same name |

The vault checks that each kind has what it needs (for example a host and a
user for an SSH target) and reports what is missing.

An SSH target to a host that authenticates your device (Tailscale SSH, signed
devices) needs no secret:

```
$ engram vault add vps --kind ssh-target --host 100.64.0.1 --user deploy
Vault passphrase:
Added entry "vps" (ssh-target).
```

An API key that may only be sent to GitHub's API:

```
$ engram vault add github-api --kind http-credential \
    --allow-host api.github.com --header "Authorization: Bearer {secret}"
Vault passphrase:
Secret value for "github-api":
Added entry "github-api" (http-credential).
```

A web login bound to one origin:

```
$ engram vault add staging-admin --kind web-login \
    --user qa@example.com --origin https://staging.example.com --login-path /login
Vault passphrase:
Secret value for "staging-admin":
Added entry "staging-admin" (web-login).
```

The secret prompt reads one line. A multi-line value, such as a PEM private
key, cannot be entered this way.

### `engram vault list`

Asks for the passphrase and prints one line per entry: name, kind, the
non-secret metadata and whether it holds a secret. Values are never printed.

```
$ engram vault list
Vault passphrase:
github-api  http-credential  allow-host=api.github.com header="Authorization: Bearer {secret}"  secret: yes
staging-admin  web-login  user=qa@example.com origin=https://staging.example.com login-path=/login  secret: yes
vps  ssh-target  host=100.64.0.1 user=deploy  secret: no
```

### `engram vault remove <name>`

Asks for the passphrase and removes the entry.

```
$ engram vault remove vps
Vault passphrase:
Removed entry "vps".
```

### `engram vault passphrase`

Changes the passphrase. Asks for the current one, then the new one twice.

```
$ engram vault passphrase
Vault passphrase:
New passphrase:
Repeat new passphrase:
Passphrase changed.
```

### Broker commands

`serve`, `session`, `grant`, `revoke` and `grants` are described in
[Letting an agent use an entry](#letting-an-agent-use-an-entry). `serve
--stdio` is described in
[Driving the broker from a harness](#driving-the-broker-from-a-harness).

### Help

`engram vault`, `engram vault --help` and `engram vault <command> --help`
print the usage. An unknown command prints it to stderr and exits with code 2.

## Exit codes and messages

| Situation | Message on stderr | Exit code |
|---|---|---|
| Standard input is not a terminal (human commands) | `engram vault: this command needs an interactive terminal; ...` | 2 |
| Invalid arguments or unknown command | `engram vault: <what is wrong>` | 2 |
| `ENGRAM_VAULT_SESSION` not set (agent commands) | `engram vault: ENGRAM_VAULT_SESSION is not set; ...` | 2 |
| Wrong passphrase | `engram vault: wrong passphrase` | 1 |
| No vault yet | `engram vault: no vault found; run "engram vault init"` | 1 |
| No broker running | `engram vault: no broker is running; start one with "engram vault serve"` | 1 |
| An administrative request was sent but no complete reply came back | `engram vault: no reply from the broker; the change may or may not have been applied. ...` | 1 |
| An administrative reply without a valid broker signature | `engram vault: the reply did not come from the broker that holds this vault; ...` | 1 |
| The broker did not accept an administrative proof | `engram vault: the broker refused the request as not authorized: ...` | 1 |
| The broker refused a request | `engram vault: <message from the broker>` | 1 |
| `engram vault ssh` ran the command | the command's own output | the remote exit status |
| `engram vault http` got an HTTP response (any status, 4xx and 5xx included) | `HTTP <status>` and the response headers; the body on stdout | 0 |
| `engram vault http` request failed after the broker accepted it, or the body was cut at 10 MiB | `engram vault: <reason>` | 1 |
| `engram vault login` logged in | nothing; the session JSON on stdout | 0 |
| `engram vault login` was refused or the login failed | `engram vault: <reason>` | 1 |
| Any other vault error | `engram vault: <error>` | 1 |

## Operating systems

- **Linux and macOS**: any terminal works. The vault directory has mode `0700`
  and the file `0600`. The broker socket, `broker.sock`, has mode `0600`.
- **Windows**: run the commands in a Windows console (Windows Terminal,
  PowerShell, `cmd`). Git Bash's default terminal (mintty) does not present a
  console to the program, so the commands refuse to run there; use
  `winpty engram vault ...` or another terminal. The vault directory
  and file get an access list with a single entry, for your user, and do not
  inherit permissions from the folder above. The broker listens on a Unix
  domain socket in that directory, which needs Windows 10 version 1803 or
  later; the directory's access list controls who can connect. The agent
  commands (`entries`, `ssh`, `http`, `login`) need no console. `engram vault ssh` runs the
  OpenSSH client that ships with Windows (`ssh` on the `PATH` of the terminal
  where the broker runs).
- **Other systems**: the vault commands refuse to run.

## Letting an agent use an entry

The broker is a process you run in a terminal. It keeps the vault unlocked in
memory and lets agent sessions use the entries you grant them, without giving
them the values. Everything is off by default: a new session can use nothing.

### The flow

1. Start the broker in a terminal of your own and leave it running:

   ```
   $ engram vault serve
   Vault passphrase:
   engram vault: broker listening on /home/you/.engram/vault/broker.sock
   ```

   It runs in the foreground until you press Ctrl+C (or it receives SIGTERM).

2. In another terminal, create a session for the agent. The token is printed
   alone on stdout, so you can capture it:

   ```
   $ engram vault session deploy-check
   Vault passphrase:
   3f9c...e1a0
   engram vault: created session "deploy-check"; give the token above to the agent as ENGRAM_VAULT_SESSION. It can use only the entries you grant to this session.
   ```

3. Grant the session the entries it may use:

   ```
   $ engram vault grant deploy-check vps
   Vault passphrase:
   Granted "vps" to session "deploy-check".
   ```

   `engram vault revoke deploy-check vps` takes it back, and `engram vault
   grants` lists every session and its grants (never tokens). Revoking stops
   new uses; it does not stop a command that is already running. Stop the
   broker to end those. A revoke always takes the grant away, even when the
   audit log cannot be written; the broker then reports the failed write on
   its standard error.

   A grant covers the entry as it was when you granted it: its kind and its
   destination (host, user and port for an `ssh-target`). If you later store
   another destination under the same name, the grant stops working, the
   agent no longer sees the entry, and `engram vault grants` shows it as
   `vps (entry changed; grant again)`. Grant it again to cover the new
   destination. Storing the entry again with the same destination keeps the
   grant.

4. Start the agent with the token in its environment:

   ```
   $ ENGRAM_VAULT_SESSION=3f9c...e1a0 your-agent
   ```

5. The agent lists what it may use and runs commands on a granted SSH target.
   These commands need no terminal and no passphrase:

   ```
   $ engram vault entries
   vps  ssh-target  host=100.64.0.1 user=deploy  secret: no
   $ engram vault ssh vps -- systemctl status app
   ...output of the command on the host...
   ```

   `engram vault ssh` joins the words after `--` with single spaces into one
   command line, streams its standard output and standard error as they are
   produced, and exits with the remote exit status. Without `--`, or with
   nothing after it, it is a usage error (exit code 2).

Session, grant, revoke and grants ask for your passphrase to prove to the
broker that you are the vault's owner. The passphrase is not sent: the command
unlocks the vault locally and sends a proof that is valid for that one request
only, for one minute, only once, and only by a broker that was already
running when the command started. The broker signs its answer with the
same key, and the command checks that signature before it prints anything, so
a program that took the broker's place cannot tell you a change was made when
it was not. If no broker is running they stop before asking for the
passphrase.

Session and grant names are checked before anything is sent. An invalid name
is refused with a message that says which name is wrong, without repeating
it, in case it is a secret typed in the wrong place.

If an administrative command prints

```
engram vault: the reply did not come from the broker that holds this vault; stop the broker, check the vault directory, and start it again
```

the answer was missing the broker's signature or the signature did not match.
Something other than your broker answered on its socket, or changed the
answer on the way. Do not trust what it reported: stop your broker (Ctrl+C),
look in the vault directory for files you did not expect, start the broker
again and repeat the command. Nothing was printed from the unsigned answer.

If it prints

```
engram vault: no reply from the broker; the change may or may not have been applied. Check with "engram vault grants".
```

the request was sent but no complete answer came back: the connection
dropped, or something on the socket kept the request. Run
`engram vault grants` to see what the broker holds now, and repeat the
command if the change is missing. If `grants` prints the "reply did not come
from the broker" message above, restart the broker first. The admin commands
and `engram vault entries` wait 10 seconds for an answer; `engram vault
entries` then prints `engram vault: the broker did not answer`.
`engram vault ssh` has no such limit, because a command may run for long.

If `engram vault session` got no reply and the name turns out to be taken
when you check, the session was created but its token never reached you, and
it cannot be shown again. Create a session with another name.

`engram vault session`, `grant` and `revoke` cannot trust a "not
authorized" reply, because the broker does not sign refusals of requests it
could not authenticate. They print `a reply said the request was not
authorized, but it could not be verified; the change may or may not have
been applied. ...`; check with `engram vault grants`. `engram vault grants`
prints `the broker refused the request as not authorized: ...`. A real
refusal means the broker did not accept the proof. The proof carries the time, and the broker
accepts it only within a minute of its own clock. The command and the broker
run on the same machine and read the same clock, so this only happens if the
clock jumps between the moment you start the command and the moment it is
sent, or if something changed the request on the way.

The broker also refuses every request stamped before it started. If the
system clock is set backward after `engram vault serve` starts, every admin
command is refused until the clock passes the broker's start time again.
Restarting the broker fixes it at once.

### What the agent can and cannot do

The agent can:

- list the entries granted to its session: names, kinds and metadata;
- run one command at a time on a granted `ssh-target`, as the user and on the
  host and port stored in the entry;
- make one HTTPS request at a time with a granted `http-credential`, to a host
  and port the entry allows;
- log in with a granted `web-login` in the broker's own browser and receive
  the resulting session (cookies and localStorage), never the password.

Through the broker, the agent cannot:

- read a secret value: no broker request returns one;
- create sessions or grants, or change them: those requests need the proof
  that only the passphrase gives;
- learn which entries exist beyond its grants: an entry that is not granted,
  does not exist, or is not of the kind the command uses gets the same
  refusal;
- pass options to `ssh`: the broker runs the system `ssh` client with a fixed
  set of options (`-T`, `BatchMode=yes`, `ForwardAgent=no`,
  `ClearAllForwardings=yes`, `PermitLocalCommand=no`), the port and user from
  the entry, and `--` before the host. The agent's command is one argument
  after the host, and standard input is empty.

These limits hold against what the agent sends to the broker. They do not
make the agent's other actions safe: an agent runs as your operating-system
user, and a program running as you can do what you can do outside the broker
(see the same-user limit under
[What the vault promises](#what-the-vault-promises-and-what-it-does-not)).

The session token is an identifier the agent holds, not a secret kept from
it. What the agent can do with it is limited by the grants you set. Anyone who
has the token can do what the session may do while the broker runs.

Sessions keep cooperating agents apart: each uses its own token and gets its
own grants. They do not keep a hostile agent out of another session. The
token sits in the agent's environment, and another process running as the
same user can read that environment and use the token.

### Only keyless SSH targets, with the broker's credentials

In this version only `ssh-target` entries without a stored secret work.
Granting one with a stored key is allowed, but using it is refused with
`ssh targets with a stored key are not supported yet`.

The connection authenticates with the credentials of the terminal where the
broker runs: your SSH agent, your `~/.ssh` configuration and keys, or device
authentication such as Tailscale SSH. The agent never sees those credentials,
but what they can reach is what a granted target can reach.

The broker runs the `ssh` it finds on its own `PATH` and that program reads
your own ssh configuration (`~/.ssh/config`). A process that can edit that
file or put another `ssh` earlier on that `PATH` can redirect a granted
connection, for example to another host or through a command of its choice.
Any process running as your user can do that. This is the same-user limit
described below; the broker does not defend against it.

### The session token

An agent command reads the token from `ENGRAM_VAULT_SESSION`. A process's
environment is inherited by its children and, on Linux, readable by any
process of the same user (`/proc/<pid>/environ`), so a harness should not put
the token there. Set `ENGRAM_VAULT_SESSION=-` and write the token followed by
a line feed as the first line of the command's standard input; the command
reads that line only, at most 256 bytes, and leaves what follows for
`--data-stdin`. If standard input does not start with a token line the command
stops with exit code 2:

```
engram vault: ENGRAM_VAULT_SESSION is "-" but standard input does not start with a session token line
```

Setting the token itself in the variable still works, for a person trying the
commands by hand.

### The audit log

The log is a record for the user, written by the broker as the same
operating-system user the agent runs as. A process of that user can delete or
rewrite it, or put back an older copy of the vault file. Treat it as best
effort, not as evidence against a hostile process.


`audit.log` in the vault directory gets one JSON line for every
`engram vault ssh`, `engram vault http` or `engram vault login` attempt that
was refused, two lines for every run, request or login (one with outcome
`started` written before ssh starts, the request is sent or the browser
starts, and one with the outcome when it ends), one line for
every
session created and every grant added or removed, and one line for every
administrative request refused because its proof was missing, stale, reused
or wrong. Listing entries is not recorded.

```
{"time":"2026-12-09T14:02:11Z","session":"deploy-check","entry":"vps","operation":"ssh","destination":"deploy@100.64.0.1","command":"systemctl status app","outcome":"exit:0"}
```

Fields: `time` (RFC 3339, UTC), `session` (empty when the token was unknown,
and for refused administrative requests), `entry`, `operation` (`ssh`, `http`, `login`,
`session-create`, `grant-add`, `grant-remove`, `grants-list`, which only
appears for refused requests, and `stdio-request`, a refused line on the
harness channel), `destination`
(`user@host`, with `:port` when the entry has one; for `http`,
`METHOD host[:port]/path` without the query string, cut at 256 bytes; for
`login`, the allowed origin and the login path; only
when the entry was granted and found), `command`, and `outcome` (`exit:N`,
`status:NNN` for an HTTP response, `ok` for a login that handed back a
session, `error:<class>` for a failed login (`no_browser`, `page_not_loaded`,
`page_origin`, `no_form`, `form_origin`, `still_on_login_page`,
`left_origin`, `session_holds_password`, `timeout`, `cancelled`,
`browser_failed`), `denied`, `entry_invalid` for a granted
entry the broker cannot use as stored, `error`, or `ok` for administrative
changes, `started` before a run). For an `ssh`, `http` or `login`
request whose entry is not a valid entry name, `entry` is empty and
`"entry_invalid":true` is added, so the log does not hold the text sent. For
a refused request (`denied`) the
command is cut to its first 256 bytes and `"command_truncated":true` is
added; a command that ran is recorded whole. It never contains a token, a
proof, the passphrase or a secret value. If the `started` line cannot be
written, the broker refuses to run the command; sessions and grants are
refused too. A revoke still takes effect.

On Linux and macOS the file has mode `0600`; on Windows it inherits the vault
directory's owner-only access list.

### Calling an API with an http-credential

An `http-credential` holds a secret, the hosts it may be sent to and the
header that carries it. The agent asks the broker to make one HTTPS request;
the broker adds the header and returns the response with the secret removed.
It is not a proxy: other programs cannot send traffic through it.

1. Store the credential (you, in a terminal):

   ```
   $ engram vault add github-api --kind http-credential \
       --allow-host api.github.com --header "Authorization: Bearer {secret}"
   ```

   `--allow-host api.github.com` allows only `https://api.github.com` on port
   443; write `--allow-host api.example.com:8443` to allow that port instead.
   There are no wildcards: list each host.

2. Grant it to the session: `engram vault grant deploy-check github-api`.

3. The agent calls the API:

   ```
   $ engram vault http github-api https://api.github.com/user
   HTTP 200
   Content-Type: application/json; charset=utf-8
   ...
   {"login":"you",...}
   ```

   The response body goes to stdout; `HTTP <status>` and the response headers
   go to stderr. Options: `--method M` (GET by default; GET, HEAD, POST, PUT,
   PATCH, DELETE or OPTIONS), `--header "Name: value"` (repeatable) and
   `--data-stdin`, which sends standard input as the body (at most 1 MiB):

   ```
   $ echo '{"title":"deploy ok"}' | engram vault http github-api \
       --method POST --header "Content-Type: application/json" --data-stdin \
       https://api.github.com/repos/you/app/issues
   ```

   Any HTTP response exits with code 0, a 404 or a 500 included: read the
   status on stderr. A refusal by the broker or a failed request exits with
   code 1 and the reason. Failures are reported as fixed messages, such as
   `the request failed: the server's TLS certificate did not verify`,
   `could not connect to the host`, `the connection to the host failed`,
   `the host sent a malformed response`, `timed out` or `the proxy setting
   (HTTPS_PROXY, HTTP_PROXY or ALL_PROXY) is not valid; the request was not
   sent`, and only `the request failed` for anything else; the broker does not
   pass on the transport's own error text. The time limits: 30 seconds for
   the response headers, 60 seconds for each wait for more body data from
   the host (a slow reader on your side does not count), and 5 minutes for
   the whole request.

What the broker enforces:

- only `https://` URLs, without a user name or password, to a host and port
  the entry allows (host names compared in lower case, one trailing dot
  ignored; non-ASCII host names are refused);
- the agent cannot send the credential's own header, `Host`, `Proxy-*`,
  `Connection`, `Transfer-Encoding`, `Content-Length`, `Accept-Encoding`,
  `Upgrade`, `TE`, `Trailer`, `Range` or `If-Range`, nor `Authorization` and
  `Cookie` when the credential uses one of them;
- redirects are returned, never followed, so the credential is not sent
  anywhere the agent did not name;
- the secret is replaced with `[redacted]` wherever it appears in the
  response headers or body, and a header whose name contains it is dropped; a
  response with any content encoding other than none, `identity` or a single
  `gzip` (which the broker decodes), and a partial response (`206` or
  `Content-Range`), are not passed on;
- a secret that starts or ends with a space or tab, or holds a control
  character, cannot be used: the request is refused with a message saying
  so; store the entry again with a credential without them;
- the response body is cut at 10 MiB; the command then exits with code 1
  after printing what arrived;
- the server certificate is always verified.

If you change an entry's allowed hosts or header later, the grant stops
working until you grant it again, as for SSH targets.

What it cannot promise: an allowed host that returns the credential in
another form (base64, JSON-escaped, URL-encoded) gets it past the redaction, and the agent
can make any request the API accepts with that credential. Grant API keys
scoped to what the agent needs. See "HTTP credentials" in
[VAULT-DESIGN.md](VAULT-DESIGN.md).

### Logging in to a web app with a web-login

A `web-login` holds a user name, a password, the one origin it may be used
on and the path of the login page there. The agent asks the broker to log
in; the broker opens the login page in a browser of its own, which the agent
cannot reach, types the user name and the password, submits the form, and
hands back the session the site set. The agent gets cookies and
localStorage, never the password.

1. Store the login (you, in a terminal):

   ```
   $ engram vault add staging-admin --kind web-login \
       --user qa@example.com --origin https://staging.example.com --login-path /login
   ```

   The store accepts `https://host[:port]` origins, and `http://` only for
   `localhost` and `127.0.0.1`, so an app running on this machine can be
   tested; a login uses the same rule.

2. Grant it to the session: `engram vault grant deploy-check staging-admin`.

3. The agent logs in and saves the session:

   ```
   $ engram vault login staging-admin > state.json
   ```

   `--show` opens a visible browser window instead of a headless one, for
   sites that behave differently headless. The window shows the login to
   anyone at the screen.

4. The agent loads the session in its own browser, for example in
   Playwright:

   ```js
   const context = await browser.newContext({ storageState: "state.json" });
   ```

   Any tool that reads Playwright's storage state format can use it:
   `{"cookies":[{"name","value","domain","path","expires","httpOnly","secure","sameSite"}],"origins":[{"origin","localStorage":[{"name","value"}]}]}`.

What the broker does, in order:

1. starts an installed Chrome, Edge or Chromium with a new, empty profile in
   the vault directory, and drives it over a private pipe (never a network
   port);
2. opens the allowed origin plus the login path and waits for it to load;
3. refuses if the page is not on the allowed origin (a redirect to an
   identity provider, for example), finds the first visible password field
   and the visible text or email field before it in the same form, and
   refuses if the form posts to another origin;
4. types the user name and the password, submits the form, and waits until
   the page is on the allowed origin without a visible password field;
5. reads the cookies the browser would send to the allowed origin and that
   origin's localStorage, and refuses the whole result if the page has left
   the origin or if any name or value holds the password: as typed, or after
   percent-decoding up to three times (`encodeURIComponent`, `escape`, form
   encoding with `+`, either hex case);
6. closes the browser (kills it if it does not close) and deletes the
   profile.

Failures are fixed messages, exit code 1: `no Chromium-based browser was
found; ...`, `the login page could not be loaded`, `the login page is not on
the allowed origin`, `no login form was found on the login page`, `the login
form posts to another origin`, `still on the login page after submitting:
wrong credentials, a second factor or a captcha`, `the site left the allowed
origin after submitting`, `the site keeps the password in its cookies or
local storage, so the session is not handed over`, `the login did not finish
within 1m0s`, `the browser failed`. Nothing from the page (text, title, URL
beyond the origin, screenshots, console output) reaches the agent.

Limits:

- A whole login takes at most 60 seconds. A page built by scripts gets up to
  5 seconds after it loads to show its form. A page that logs in without
  loading a new document and keeps its password field visible is reported as
  still on the login page only when the 60 seconds run out.
- One login runs at a time per broker; a second waits for the first, and the
  wait counts in its 60 seconds.
- Origins are compared as the browser reports them (lower-case host, no
  trailing dot, no default port). A host that is not ASCII must be stored in
  its `xn--` form.
- If the agent can change what the allowed origin serves (it deploys the
  app, for example), a page script can send the password anywhere. Grant a
  web-login only for an origin the agent cannot modify, or use an account
  whose password is worthless elsewhere.
- The user name is not secret: it is listed with the entry, a site cookie
  may hold it, and the browser profile holds it on disk during the run.
- The browser may contact its vendor's servers despite the flags.
- An older engram binary that modifies the vault drops `login_path`.
- A broker that was killed during a login leaves its profile directory; the
  next broker start removes it.
- The browser is found in this order: the program named by
  `ENGRAM_VAULT_BROWSER` in the broker's environment (set it where you start
  the broker; the agent cannot choose it), then the usual install locations
  of Chrome, Edge and Chromium, then, on Linux, `google-chrome`, `chromium`,
  `chromium-browser` or `microsoft-edge` on the `PATH`.
- A session cookie is not the password, but it acts as that user until it
  expires or the site ends it. Use accounts of an isolated test tenant.
- Not supported: second factors, captchas, logins split over several pages,
  identity providers on another origin, and sites that keep the session in
  anything other than cookies and localStorage.

If you change an entry's origin or login path later, the grant stops working
until you grant it again. See "Web login" in [VAULT-DESIGN.md](VAULT-DESIGN.md).

### Stopping the broker turns everything off

Sessions and grants live only in the broker's memory. When you stop it, every
session ends, every grant is gone, any command or login still running is stopped, the
socket file is removed and the vault key is cleared from memory. The next
`engram vault serve` starts with no sessions.

Only one broker runs per vault. A second `engram vault serve` fails with
`a broker is already running for this vault`. A socket file left behind by a
broker that crashed is replaced on the next start.

## Driving the broker from a harness

This section is for people building a harness (such as Gentle Shell) that
gives the user switches for agent sessions. The harness starts the broker as
its own child process and administers it over the child's standard input and
output:

```
engram vault serve --stdio
```

It never prompts. If standard input is a console, it refuses with exit code 2:
it is meant to be started by a program. `engram vault serve` without
`--stdio` is unchanged and still requires a terminal.

From Git Bash on Windows (mintty), standard input is a pipe, not a console, so
`serve --stdio` is not refused there, and anything typed into it would be
echoed on the screen. Only start it from a program.

### Why every line is authenticated

**This is the only place where Engram reads the passphrase from a pipe.** The
pipe is not private: on Linux another process of the same user can open
`/proc/<pid>/fd/0` of the broker or the matching descriptor of the harness,
and on Windows a process of the same user may be able to duplicate the handle. So:

- every line after the passphrase, in both directions, carries an HMAC made
  with a channel key that only the harness and the broker know; a line
  without a valid one changes nothing;
- session tokens never travel on the pipe: the harness chooses each token and
  sends only its SHA-256, and no answer contains a token;
- the passphrase line is the one thing a process that reads the pipe could
  still capture, in the instant it is written. That is the same exposure as
  typing the passphrase into a terminal that another process of the same user
  can read.

On Linux the broker makes itself non-dumpable (`PR_SET_DUMPABLE` set to 0)
before it reads the passphrase, in both `serve` and `serve --stdio`, so other
processes of the user cannot open its `/proc/<pid>/fd` entries or read its
memory. If that call fails, the broker says so on standard error and goes on.
Not built: the Windows equivalent (a restrictive ACL on the broker process),
and hardening of the harness process itself, which holds the channel key and
the tokens.

The harness must:

- ask the user for the passphrase with hidden input (no echo, not in a log or
  a transcript), write it to the child at once, and not keep it;
- generate the channel key and every session token from a cryptographic
  random source, 32 bytes each, and keep them only in memory;
- never hand the pipe, the key or a token to the agent. The agent gets tools
  that the harness runs with `engram vault ssh`. The harness sets
  `ENGRAM_VAULT_SESSION=-` for that child and writes the token as the first
  line of its standard input, so the token is in no environment (see
  "The session token" below).

### Protocol (version 2)

1. Line 1 of standard input is the passphrase. The trailing `\n` or `\r\n` is
   removed; nothing else is trimmed, so spaces and any characters are part of
   the passphrase.
2. Line 2 is the channel key: 32 random bytes as 64 lowercase hex characters.
   A missing or malformed key gets an error line and exit 1.
3. Every line after that, in both directions, is `<mac> <json>`: the mac is 64
   lowercase hex characters, then one space, then the JSON object. The JSON
   bytes are exactly the bytes between the space and the end of the line
   (`\n`, or `\r\n` from the harness).

   - Lines from the harness: `mac = HMAC-SHA256(key, "engram-vault-stdio req\n" + json)`.
   - Lines from the broker: `mac = HMAC-SHA256(key, "engram-vault-stdio resp\n" + json)`.

   The harness must check the mac of every line it reads, comparing in
   constant time, and drop a line that does not verify. An error that happens
   before the key could be read (for example, standard input closed after the
   passphrase, or a malformed key) is written as a bare `{"error":"..."}`
   line with no mac.
4. The broker opens the vault and starts exactly as `engram vault serve`, then
   writes the ready line:

   ```
   <mac> {"ready":true,"socket":"/home/you/.engram/vault/broker.sock","dir":"/home/you/.engram/vault"}
   ```

   Both paths are absolute. On any failure (no vault, wrong passphrase, a
   broker already running, ...) it writes `<mac> {"error":"<message>"}`
   instead and exits 1. The message never contains the passphrase.
5. Then each line the harness writes is one request, and the broker writes
   exactly one line for each, in the same order. `id` is an integer the
   harness chooses; each must be greater than every id already accepted on
   this channel (the first must be greater than 0). It is echoed back. The
   JSON of each request and answer:

   | Request | Answer |
   |---|---|
   | `{"id":1,"op":"session","name":"deploy-check","token_sha256":"<64 hex>"}` | `{"id":1,"ok":true}` |
   | `{"id":2,"op":"grant","session":"deploy-check","entry":"vps"}` | `{"id":2,"ok":true}` |
   | `{"id":3,"op":"revoke","session":"deploy-check","entry":"vps"}` | `{"id":3,"ok":true}` |
   | `{"id":4,"op":"grants"}` | `{"id":4,"ok":true,"sessions":[{"name":"deploy-check","entries":["vps"],"changed":["vps"]}]}` |
   | `{"id":5,"op":"entries"}` | `{"id":5,"ok":true,"entries":[{"name":"vps","kind":"ssh-target","metadata":{"host":"100.64.0.1","user":"deploy"},"has_secret":false}]}` |

   For `session`, the harness generates the token (32 random bytes; the agent
   presents it as 64 lowercase hex characters in `ENGRAM_VAULT_SESSION`) and
   sends `token_sha256`, the SHA-256 of that token text, as 64 lowercase hex
   characters. The broker keeps only that hash, for every session, and checks
   an agent's token by hashing it.

   `changed` is present only when a granted entry was replaced by another
   destination (see grants above). `entries` lists every entry in the vault,
   granted or not, with its metadata and whether it has a secret, never a
   value.

   A refused request gets `{"id":N,"ok":false,"error":"<message>"}`, with the
   same messages as the terminal commands (for example
   `no session named "ghost"`). A line that is not a JSON object, or has a
   field of the wrong type, gets `each request must be one JSON object on one
   line`, and an unknown `op` gets `unknown op "..."; ...`.

   A line with a missing or wrong mac gets
   `{"id":0,"ok":false,"error":"the request is not authenticated with the channel key"}`;
   a line whose `id` is missing, not an integer, or not greater than every id
   already accepted gets
   `{"id":0,"ok":false,"error":"the request id must be an integer greater than every id already used on this channel"}`.
   Neither changes anything, and both are recorded in the audit log as
   `"operation":"stdio-request","outcome":"denied"`. The broker keeps running
   after any refusal.
6. When the harness closes the child's standard input (or exits), the broker
   stops exactly as on Ctrl+C: every session and grant ends, running commands
   are stopped, the socket is removed, the vault key is cleared, and the
   process exits 0. SIGINT and SIGTERM stop it too.

Standard output carries only these protocol lines. Anything for a human goes
to standard error. Neither ever holds the passphrase, the channel key or a
session token.

Requests on this channel go through the same broker operations as the
terminal commands, with the same rules and the same audit lines
(`session-create`, `grant-add`, `grant-remove`): session creation and grants
are refused if the audit log cannot be written, and a revoke always takes
effect. While it runs, the socket serves agents and the terminal commands
(`engram vault grants`, `grant`, ...) exactly as with `engram vault serve`.

## What the vault promises, and what it does not

The model is never given the secret: no command and no broker request
returns a value. That is not the same as "the secret cannot be stolen". Agents
run as your operating-system user, so a determined process running as you can
defeat protections that live in the same account. See "Honest limit" in
[VAULT-DESIGN.md](VAULT-DESIGN.md) for the levels of protection and which one
this release delivers.

Choose a strong passphrase: the encryption of a copied vault file is only as
strong as the passphrase.
