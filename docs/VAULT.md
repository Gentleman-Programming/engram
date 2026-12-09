# Engram Vault — user guide

The vault is a local, encrypted store of credentials and access targets: SSH
hosts, API keys for HTTP services and web logins. It is meant to let AI agents
*use* those entries later without ever being given the values. This guide
covers what exists today: the `engram vault` commands you run yourself.

For the design, the threat model and the limits of each guarantee, read
[VAULT-DESIGN.md](VAULT-DESIGN.md).

## What is built and what is not

Built:

- The encrypted vault file and the five commands below.
- Entry metadata (names, kinds, hosts, users) can be listed; secret values are
  never printed by any command.

Not built yet:

- The broker (`engram vault serve`) that lets an agent session use an entry.
  Until it exists, agents cannot use vault entries at all.
- Session switches (grants): turning access to an entry on or off for one
  agent session, from the terminal UI or the desktop panel.

## Secrets are typed only into a terminal

Every command that needs the vault passphrase or a secret value asks for it in
an interactive terminal, with echo off. There is no flag, positional argument
or environment variable that carries a passphrase or a secret.

If standard input is not a terminal (a pipe, a file, a script), the command
stops before reading anything:

```
engram vault: this command needs an interactive terminal; secrets are never read from arguments, pipes or environment variables
```

It exits with code 2. This is deliberate: an agent that runs `engram` through
a pipe can neither supply nor learn a passphrase. It is not a barrier against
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

Creates the vault. Asks for a new passphrase twice. An empty passphrase or two
different ones are refused and nothing is created.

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
    --user qa@example.com --origin https://staging.example.com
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
staging-admin  web-login  user=qa@example.com origin=https://staging.example.com  secret: yes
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

### Help

`engram vault`, `engram vault --help` and `engram vault <command> --help`
print the usage. An unknown command prints it to stderr and exits with code 2.

## Exit codes and messages

| Situation | Message on stderr | Exit code |
|---|---|---|
| Standard input is not a terminal | `engram vault: this command needs an interactive terminal; ...` | 2 |
| Invalid arguments or unknown command | `engram vault: <what is wrong>` | 2 |
| Wrong passphrase | `engram vault: wrong passphrase` | 1 |
| No vault yet | `engram vault: no vault found; run "engram vault init"` | 1 |
| Any other vault error | `engram vault: <error>` | 1 |

## Operating systems

- **Linux and macOS**: any terminal works. The vault directory has mode `0700`
  and the file `0600`.
- **Windows**: run the commands in a Windows console (Windows Terminal,
  PowerShell, `cmd`). Git Bash's default terminal (mintty) does not present a
  console to the program, so the commands refuse to run there; use
  `winpty engram vault ...` or another terminal. The vault directory
  and file get an access list with a single entry, for your user, and do not
  inherit permissions from the folder above.
- **Other systems**: the vault commands refuse to run.

## What the vault promises, and what it does not

The model is never given the secret: no command, and in future no agent tool,
returns a value. That is not the same as "the secret cannot be stolen". Agents
run as your operating-system user, so a determined process running as you can
defeat protections that live in the same account. See "Honest limit" in
[VAULT-DESIGN.md](VAULT-DESIGN.md) for the levels of protection and which one
this release delivers.

Choose a strong passphrase: the encryption of a copied vault file is only as
strong as the passphrase.
