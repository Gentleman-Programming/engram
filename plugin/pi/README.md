# Engram for Pi

<p align="center">
  <img width="960" alt="Engram — One Brain. Local or Cloud." src="https://raw.githubusercontent.com/Gentleman-Programming/engram/main/assets/branding/engram-banner.png" />
</p>

<p align="center">
  <a href="https://www.npmjs.com/package/gentle-engram"><img alt="npm" src="https://img.shields.io/npm/v/gentle-engram?color=blue" /></a>
  <a href="https://github.com/Gentleman-Programming/engram"><img alt="GitHub stars" src="https://img.shields.io/github/stars/Gentleman-Programming/engram?style=flat&color=yellow" /></a>
  <a href="https://github.com/Gentleman-Programming/engram/graphs/contributors"><img alt="Contributors" src="https://img.shields.io/github/contributors/Gentleman-Programming/engram?color=brightgreen" /></a>
  <a href="https://github.com/Gentleman-Programming/engram/actions"><img alt="CI" src="https://img.shields.io/github/actions/workflow/status/Gentleman-Programming/engram/ci.yml?label=CI" /></a>
  <a href="https://github.com/Gentleman-Programming/engram/blob/main/LICENSE"><img alt="License" src="https://img.shields.io/github/license/Gentleman-Programming/engram" /></a>
  <a href="https://www.youtube.com/c/GentlemanProgramming"><img alt="YouTube" src="https://img.shields.io/badge/YouTube-Gentleman%20Programming-red?logo=youtube&logoColor=white" /></a>
</p>

**Give every Pi session the same brain — local by default, cloud when you want it, and searchable across agents.**

Pi is great at doing the work in front of it. The problem is everything around the work: what the agent learned yesterday, which architecture decision was accepted, why a bug was fixed a certain way, what the user prefers, and what should survive when the context window compacts.

Engram is persistent memory for AI coding agents. `gentle-engram` connects Pi to that memory so your agent can save the useful parts of a session and retrieve them later — without stuffing raw tool output back into the prompt.

## Shared daemon lifecycle

Without an explicit `ENGRAM_URL` or session-owned mode, the companion starts the
local server with `engram run -d`. The standard `engram ps`, `stop`, `logs` and
`restart` commands can manage that daemon. This is a bounded capability probe,
not a SemVer assumption: supported releases and source builds reporting `main`
both use it, while older cores or a failed daemon handoff fall back to detached
`engram serve`.

## Opt-in session-owned HTTP transport

Unset `ENGRAM_SERVER_MODE` to retain the existing shared-daemon behavior. To use
an EOF-bound private child with supporting published core and companion releases:

```sh
env -u ENGRAM_URL -u ENGRAM_PORT -u ENGRAM_SOCKET ENGRAM_SERVER_MODE=session-owned pi
```

Only literal `session-owned` is accepted when the variable is present; empty,
whitespace and other values fail closed. Explicit URL, port or socket environment
variables (even empty ones) conflict with owned mode. Managed external URLs and
shared daemons remain unchanged when the mode is absent; they are never stopped
on companion shutdown.

The companion spawns `engram serve --session-owned` non-detached, retains its
stdin pipe, and supplies a fresh random 256-bit hex `ENGRAM_TOKEN` to that child.
The CLI rejects conflicting transport configuration and missing/invalid tokens
before opening the store. It binds only `127.0.0.1:0`, then emits one newline-ended
JSON record on stdout (at most 1024 bytes):

```json
{"protocol":"engram-session-owned-v1","endpoint":"http://127.0.0.1:49152","pid":1234,"instance_id":"00000000000000000000000000000000"}
```

The record contains runtime identity, **not credentials**. No extra fields,
nonliteral loopback URLs, invalid ports or mismatched child PIDs are accepted.
All HTTP routes, including health, reads, writes and recovery lookups, require
`Authorization: Bearer <ENGRAM_TOKEN>`. The token stays private to the child and
companion; do not log it or place it in the readiness record.

Closing the owning pipe or losing the parent also cancels startup waits for the
instance-identity and migration locks, before identity publication or opening
SQLite. Startup remains synchronous; no store work is abandoned in a goroutine.
After startup, EOF stops the server through normal background-work cleanup and
HTTP drain. Shared/default startup retains its existing lock-wait behavior. Companion shutdown allows six seconds
for EOF cleanup, then signals only the exact retained live child (SIGTERM, then
SIGKILL after a further second). Reload closes the transport without ending the
conversation. Multiple hosted roots sharing this module retain the child until
the last owner shuts down, including roots without a valid session ID.

The package advertises `engram.sessionOwned: 1` alongside `engram.startupPolicy: 1`.
Bundled launchers must require this capability and the actual CLI/readiness protocol,
not schema equality, a guessed release version or store identity. The previously
published companion 0.4.2 does not advertise this new capability; the source metadata
is not a claim that a supporting release has already been published.
An older core that rejects the flag or returns unsupported readiness disables
memory with upgrade guidance; there is no fallback to shared-port adoption.
This source change does not publish a release or provide a new Shell migration
command. Use Shell's supported bundled upgrade path when it is available; never
repair an admission failure by deleting the store or killing a process by port.

## Local bridge ownership protocol

Native Engram exposes a session-scoped responder on the local `pi.events` bus after
`session_start`. This is routing context, **not authentication**, and does not itself
suppress any Claude hooks. Consumers must route to the bus for the exact Pi runtime
session; ownership of a parent never establishes ownership of a nested session.

- Request channel: `engram:bridge:claim:v1`
- Request fields: `{ runtimeSessionId: string, nonce: string, operation: "session-register" | "prompt-capture", promptDigest?: string }`
- Reply channel: `engram:bridge:decision:v1`
- Reply fields: the exact three required request fields, the supplied `promptDigest`
  when it is a string, and `status: "owned" | "unknown"`.

Runtime IDs are opaque and compared without trimming. Nonces must be nonblank
strings of at most 256 JavaScript string units; consumers generate a fresh nonce
per query and correlate all three fields. Invalid requests and foreign IDs receive
no reply. Since `emit` does not await listeners, subscribe before emitting and use
a bounded consumer timeout (allow for the responder's 1000 ms decision budget).
No reply is not proof that native Engram is absent.

An eligible `session-register` claim can confirm registration using the existing
native registration path before the provider spawns, joining a pending registration.
Only its validated server acknowledgement permits `owned`; UI readiness never does.

A `prompt-capture` claim **never registers or captures a prompt**. It requires
`promptDigest`: exactly 64 lowercase hexadecimal characters encoding SHA-256 of
UTF-8 bytes of the original prompt after JavaScript `.trim()`. Only a matching
current native turn with a confirmed `/prompts` reply `{ id: <positive safe integer>,
status: "saved" }` permits `owned`. Missing, invalid, or mismatched digests return
`unknown`. The proof stores only the digest and routing identities, not plaintext,
private content, or durable metadata. Every `before_agent_start` clears prior proof
before initialization or early returns; lifecycle changes also invalidate it.
Short prompts (trimmed length <=10) retain the existing native skip policy and
therefore cannot establish prompt ownership. Failed or ambiguous delivery cannot
reuse a previous turn's proof, even for repeated identical prompts.

Digest matching identifies the original input, **not full-fidelity storage**:
native persistence still redacts private tags, and the store truncates content above
its own limit (50,000 bytes by default). Consumers must account for this policy
when deciding which capture is duplicate; ownership does not assert that private
or truncated content was stored. Failed, unresolved, stale, closing, or timed-out
claims cannot return `owned`. Timeout does not cancel an existing registration or
trigger a retry, and never emits a late positive decision. Unknown retains hooks.

Listeners and pending reply delivery are removed on shutdown **and reload**;
reload still skips persistence shutdown. Each new native session must establish
its own registration. Cross-runtime bridge routing and hook suppression are
consumer responsibilities, not a process-global readiness signal.

Until a consumer of this protocol ships, the Claude Code plugin suppresses its own
hooks with the guard that pi-claude-bridge documents for Claude Code hooks: when
`PI_CODING_AGENT` is non-empty, every plugin hook script and `engram hook claude-pre-tool-use`
exit 0 with no output and no requests. Pi's native Engram owns the session and its
prompts, so the Claude child that the bridge starts records nothing. A Pi without
native Engram therefore gets no capture from those hooks either.

The guard reads an inherited environment variable, so it applies to every Claude Code
process that inherits it, not only to bridge children. For example, a tmux, zellij or IDE
server first started from Pi's shell passes `PI_CODING_AGENT` to every session it opens
later, and a `claude` started there records nothing in Engram, without any warning. Clear
it there (`env -u PI_CODING_AGENT claude`) when that session should use the plugin.

With the guard active, `claude-pre-tool-use` no longer binds a session id. This only matters
if the Claude child exposes Engram MCP tools, which the bridge's default `strictMcpConfig`
prevents. In that case the server resolves the write like any omitted-session write: the single
active runtime session for that project and directory, `manual-save-<project>` when there is
none, or a fail-closed error when several match. Use Pi's native `mem_*` tools instead.

## Per-save prompt capture

Native `mem_save` honors `capture_prompt` (optional boolean, default `true`). It sends the available current turn's already-redacted, full prompt for the same session/project to Go core, which best-effort stores it using exact session/project/stored-content dedupe. Missing context or a capture failure does not fail the observation save. Prompt rows are independent; no observation-ID link is created.

`capture_prompt=false` skips only that save's capture attempt. It does **not** disable `before_agent_start` lifecycle capture or remove previously captured prompts. Synthetic/short turns, another runtime/project, and shutdown/reload cannot reuse the preceding turn's prompt. Enqueuing steer/follow-up input preserves the active run's capture. The initial user `message_start` after `before_agent_start` also preserves it; each subsequent user `message_start` marks consumption of queued input and clears both prompt context and ownership proof. Queued turns never inherit or capture prompt context, even when their text repeats the previous prompt. The next normal `before_agent_start` establishes its own context.

## At a glance

| You want                    | Engram gives Pi                                  |
| --------------------------- | ------------------------------------------------ |
| Fewer repeated explanations | Searchable memories from previous sessions       |
| Lower context waste         | Curated saves instead of raw tool-call dumps     |
| Continuity after compaction | Required session summaries and recovery protocol |
| One memory across tools     | Shared MCP-backed memory for Pi and other agents |
| Team/project memory         | Optional Engram Cloud replication and dashboard  |

## The promise

Install it once. Keep coding. Pi remembers.

- **One brain for many agents** — Pi, Claude Code, OpenCode, Gemini CLI, Codex, VS Code/Copilot, Cursor, Windsurf, Antigravity, and any MCP-compatible agent can read/write the same Engram memory.
- **Local-first memory** — a single Go binary writes to SQLite + FTS5 on your machine. No Node service, Python stack, or hosted account required for the core path.
- **Cloud when the team needs it** — Engram Cloud adds opt-in, project-scoped replication, shared access, and a browser dashboard while keeping local SQLite authoritative.
- **Token-efficient by design** — Engram stores curated summaries, decisions, prompts, and session handoffs instead of a noisy firehose of raw tool calls. Agents search first, then fetch only the relevant memory.
- **Compaction survival** — before context resets, the Memory Protocol pushes summaries into Engram so the next session can recover what matters.
- **Simple Pi setup** — install the Pi package, retain the MCP adapter for other servers, run `pi-engram init`, restart Pi.
- **Built by Gentleman Programming** — Engram comes from the Gentleman Programming ecosystem: an open-source engineering community, YouTube channel, and hands-on agentic-coding workflow around real tools instead of toy demos.
- **Real open-source project** — Engram ships docs, releases, beta programs, contributor guidelines, issue templates, CI, and a growing contributor/community workflow around the main repository.

## Built with the community

Engram is not an abandoned side script or a black-box SaaS. It is built in public by **Gentleman Programming** for developers who are already using coding agents seriously.

- **YouTube channel**: tutorials, demos, and product thinking around AI coding workflows — <https://www.youtube.com/c/GentlemanProgramming>
- **Engram + Skills demo**: <https://www.youtube.com/watch?v=UoS_LP-PCG8>
- **Engram Cloud demo**: <https://www.youtube.com/watch?v=JPZkbGgJNUQ>
- **GitHub community**: issues, discussions, beta feedback, contributors, and transparent roadmap work — <https://github.com/Gentleman-Programming/engram>

The goal is simple: make agentic development feel like a real engineering system — memory, specs, skills, cloud sync, review discipline, and community learning all connected.

## Why this is different from “more context”

Context windows are temporary. Engram is memory.

| More context                        | Engram memory                                            |
| ----------------------------------- | -------------------------------------------------------- |
| Helps during the current run        | Helps across sessions, agents, machines, and compactions |
| Often includes raw logs/tool output | Stores curated, searchable knowledge                     |
| Gets summarized away                | Persists in SQLite + FTS5                                |
| Usually tied to one agent           | Works through MCP across agent clients                   |

Engram does not try to make the model read everything. It gives the model a disciplined memory protocol: save important knowledge, search before repeating work, and fetch full details only when needed.

## See the memory

<p align="center">
  <img width="380" alt="Engram TUI dashboard" src="https://raw.githubusercontent.com/Gentleman-Programming/engram/main/assets/tui-dashboard.png" />
  <img width="380" alt="Engram search results" src="https://raw.githubusercontent.com/Gentleman-Programming/engram/main/assets/tui-search.png" />
</p>

Engram includes a terminal UI for browsing sessions, observations, prompts, projects, timelines, and search results. Engram Cloud adds browser visibility for shared project memory.

## Core resume compatibility

Since 0.5.1, `gentle-engram` negotiates root session resume through `GET /health`:
`capabilities.root_session_resume: true` enables it; explicit false or malformed
capability data disables it. When the capability is absent, a stable core version
of **3.0.0 or newer** (optionally prefixed with `v`) is accepted. The tagged
v3.0.0 server implements core-selected continuation identities; earlier releases
are not inferred compatible. Unknown, malformed, and prerelease versions require
explicit support advertisement.

Each root registration flight retains its first resume-support decision and
rechecks health before every dispatch. If support changes (including unreadable
health after supported health), the retry stops before another POST. Retry once
core health is stable: the earlier registration may have succeeded despite a
lost acknowledgement, but no unacknowledged identity is adopted. Stable support
permits an idempotent retry with the same resume flag.

Without resume support, fresh root sessions and still-active persisted mappings
can register normally without resume. If an ended identity needs continuation,
attributed writes stop with a diagnostic naming the plugin and core versions,
the support requirement, and upgrade guidance. Upgrade the Engram binary and
restart the running server, then retry; updating only the Pi package is not
sufficient. The plugin never invents a continuation ID or adopts a failed
registration. Read-only memory tools do not require resume support. Cross-project
satellite saves still require `isolated_session_registration: true` separately.

## Read-only caller-binding diagnostic

Pi-native `mem_doctor` preserves the existing project/check request to `GET /doctor`
and adds a separate `caller_binding` assessment from `POST /doctor/caller-binding`.
Pi supplies observed runtime identity, a read-only effective mapping, and host API
availability; Go evaluates persisted session state. Model parameters cannot supply
these caller facts. A foreign project target does not inherit an unvalidated
mapping or create a satellite.

Project checks and caller binding are displayed separately. Healthy project checks
can coexist with a blocked or unknown caller. An ended root is not itself a blocker:
a live continuation may remain valid, or the normal registration path may support
safe resume. Missing or throwing host APIs provide missing evidence, not readiness.
An unsupported, failed, or malformed caller endpoint yields `unknown` with safe
support-verification guidance while retaining the project report.

Diagnosis never registers, renews leases, creates continuations, ends sessions,
appends mapping entries, or repairs bindings. Even `ok` does not guarantee a later
write. Only the six allowlisted fields in `caller_binding` are intended as shareable
evidence: no identities, projects, paths, raw responses, or errors are included.
The original project report is **not** asserted privacy-safe. CLI, HTTP project-only,
and MCP doctor behavior are unchanged. This diagnostic relates to #1622 and #1635;
it does not resolve either incident or weaken session guards.

## Opt-in Pi session registration trace

For an affected quit/resume cycle, set `ENGRAM_PI_SESSION_TRACE=1` before launching
Pi with `gentle-engram` 0.4.0 or a local source checkout. The older `0.2.0` package
does not include this instrumentation. When using a local extension, do not load
an installed npm copy at the same time.

If your Pi `settings.json` lists an installed `npm:gentle-engram` version under `packages`,
temporarily remove only that entry before launching the local extension, then
restore it after collecting the trace. Keep other packages enabled: `-e` adds
an extension; it does not replace the installed package.

From the repository root in a POSIX shell, set `SESSION_ID` to the ID
of the conversation you intend to resume, then run:

```bash
ENGRAM_PI_SESSION_TRACE=1 pi -e ./plugin/pi/index.ts --session "${SESSION_ID:?Set SESSION_ID to the conversation you intend to resume}"
```

Use the entrypoint that actually fails; the printed launcher hint is not known to
reproduce every report. The flag is inherited by child processes. Loading or
reloading this instrumented extension is required; setting it in an unrelated
shell does not change a running Pi process.

Lifecycle and registration emit JSON lines prefixed with `[engram:session-trace]`
to stderr:

- `lifecycle`: `session_start` or `session_shutdown`; identity classified as `first`,
  `same`, `different`, or `missing`, compared with the previous valid traced
  lifecycle identity in this extension instance. Shutdown reason is allowlisted
  as `reload`, `other`, or `missing`, never the raw host string. Reload shutdown
  is observed before returning without persistence cleanup.
- `context`: availability of `append_entry` and `get_branch`, and whether the
  persisted mapping refers to the root or a continuation.
- `dispatch`: root/continuation request classification and the actual `resume`
  boolean after capability negotiation, for each transport dispatch attempt.
- `acknowledgement`: root/continuation/invalid acknowledgement classification.
- `adoption`: the validated effective identity was adopted.
- `rejection`: HTTP status (or null) and the allowlisted reason
  `session_already_ended` or `other`; raw errors are never included.

Only these trace lines are intended for sharing. They contain no session IDs,
project names, paths, URLs, request bodies, memory content, or raw server errors.
Other stderr output may contain sensitive information; do not share the full log.
Concurrent registration traces may interleave and are not individually correlated.
Lifecycle comparisons reset on a new extension instance/process (including reload)
and after an event observed with tracing disabled. A missing identity does not
replace the last valid comparison identity. `other` does not identify the exact
shutdown reason or prove a picker switch; describe the entrypoint separately.
An absent trace does not prove no event/request occurred unless this extension and flag
were confirmed active; independent `mem_session_start` and satellite registrations
are outside this trace. Tracing does not change retry, adoption, or write rules.
Unset the flag (or set any value other than `1`) for subsequent launches to disable
it. No trace file is created automatically.

## Quick start

**Unreleased release preparation:** this source prepares companion `0.10.0`
for Engram `3.9.0`.
The commands below apply only after that candidate and its matching core artifacts
are published and validated. The [release policy](../../docs/RELEASE-POLICY.md)
describes the publication guards; the [earlier pair plan](../../docs/SESSION-OWNED-RELEASE-PAIR.md)
retains the session-owned validation requirements and historical preparation versions.

```bash
pi install npm:gentle-engram@0.10.0
pi-engram init
```

This source version of Go's `engram setup pi` pins `0.10.0` and migrates the known `0.9.0`, `0.8.0`, `0.7.1`, `0.7.0` and `0.6.0` pins along with older managed pins. Already-published core binaries retain their original installer pins; installing a newer companion does not change them. Use the validated core/companion pair rather than changing installed metadata. Earlier `0.1.16` still registers Engram MCP during `pi-engram init`, so do not use it for native-only setup.

Go's `engram setup pi` preserves a custom same-name npm entry across `pi install` only when Pi's
change matches its known source replacement. Unexpected settings changes stop
setup and retain an `.engram-pi-settings-*` recovery copy at the reported path;
inspect it before retrying. This does not lock settings against concurrent edits.

The direct `pi install` command above does not provide this protection. Pi 0.99.0
can replace the first custom same-name npm source before `pi-engram init` runs.
To preserve that source, use the matching core's `engram setup pi` instead.

Restart Pi after installation, then ask Pi what it remembers about the current project or call `mem_context`.

`gentle-engram` does not need an MCP extension. Pi 0.99.0 and later ship built-in MCP support that reads `mcp.json` in the Pi agent directory and is managed with `/mcp` or `pi mcp add`. An installed `pi-mcp-adapter` replaces that built-in support, so `pi-engram init` does not add it; an existing adapter entry in `settings.json` is left for you to keep or remove.

## What gets installed

`gentle-engram` connects Pi to Engram through Pi-native tools. Direct MCP is separate and opt-in:

| Path         | Purpose                                                                                                                                |
| ------------ | -------------------------------------------------------------------------------------------------------------------------------------- |
| Pi extension | Captures prompts/session events, injects the Memory Protocol, and exposes compact Pi-native `mem_*` tools over the Engram HTTP server. |
| Direct MCP (manual) | Standalone MCP clients may still run `engram mcp`; Pi setup does not register Engram MCP. Other MCP servers use Pi's built-in MCP (`mcp.json`). |

Pi-native `mem_session_end` accepts only the current Pi host session ID; a different, missing, or empty ID is refused before an end request. If a resumed conversation has a distinct persisted session ID, the matching host request ends that effective ID through the same coordination as session shutdown. A raw host-ID end requires locally confirmed registration; an uncertain registration cannot authorize it. A pending resumed ID whose end acknowledgement was lost can be reconciled without another end request only when Engram confirms that exact ID is already ended under the resolved local project. To end an independent/manual session, use a separate direct client rather than supplying its ID to the Pi-native tool.

```text
Pi events/tools -> gentle-engram extension -> ENGRAM_URL / engram serve -> SQLite
Standalone MCP client -> engram mcp -> SQLite (deliberate, separate setup)
```

Pi-native compact tools use the same HTTP server path as event capture, including project detection, diagnostics, passive capture, lifecycle review, conflict-judgment tools such as `mem_current_project`, `mem_doctor`, `mem_capture_passive`, `mem_review`, `mem_judge`, and `mem_compare`, cross-project discovery through `mem_list_projects`, and local pin curation through `mem_pin`/`mem_unpin`. MCP tools remain a separate stdio path, so direct MCP usage still needs an Engram binary even when `ENGRAM_URL` points at a remote HTTP server. Engram MCP is not registered by Pi setup. An existing Pi MCP entry remains active until you manually remove it and restart/reload Pi; native-only agent writes are not guaranteed while it remains.

To keep per-turn prompts small, tools the Memory Protocol never names (`mem_search_prompts`, `mem_consolidate`, `mem_session_finalize`, `mem_session_start`, `mem_judge_many`, `mem_compare`, `mem_list_projects`, `mem_pin`, `mem_unpin`) are registered with `exposure: "deferred"`: Pi does not declare them on every turn, and the model reaches them through `tool_search` or codemode scripts. A session without either (Pi turns `tool_search` off by default) gets them back as direct tools before its first request: at the start of each prompt, when the active tools include a `mem_*` tool but neither `codemode` nor `tool_search`, or when Pi does not report its active tools, gentle-engram re-registers them as direct, and they stay direct for the rest of the session. Pi versions without tool exposure ignore the field and keep them direct. When Pi reports the active tools (`systemPromptOptions.selectedTools`) and none of them is a `mem_*` tool, as in a subagent launched with `--tools read,bash`, the Memory Protocol is not injected; prompt capture is unchanged.

## Runtime contract assets

A readable but incompatible contract reports differing expected fields and up to
four missing or changed expected operation names per category (for example,
`missing operations: mem_search_prompts`). Server-provided values and unknown names
are omitted. Malformed JSON and unreadable or invalid responses have separate
diagnostics. Every mismatch still blocks memory dispatch; this diagnostic does
not upgrade the server or repair a launcher's bundled core/companion versions.

Launch Pi with `ENGRAM_PROFILE=core` to register only `mem_context`, `mem_search`,
`mem_get_observation`, `mem_timeline`, `mem_save` and `mem_update`. The extension
checks `GET /runtime-contract?profile=core` against the bundled `core-http-v1.json`.
Use a matching server. Restart Pi without this setting to restore the default.
Session binding and automatic compaction recovery remain active in both modes.

The package includes `runtime-contract.js` and the adjacent Go-generated
`runtime-contract.json` for the default profile. The standalone comparison helper accepts only the complete
expected projection and returns its dynamic server instance identity; it does not
compute a digest or infer runtime compatibility from versions. Before readiness
and every memory request (including retries and observation recovery), the adapter
rechecks `GET /runtime-contract`. Missing, malformed, older, unknown or mismatching
projections block dispatch with upgrade/restart guidance, including with explicit
`ENGRAM_URL`. Explicit URLs still bypass local binary ownership checks and never
authorize local restart. Qualification privately pins URL, effective transport
credential and instance identity; an identity change requires restarting Pi.
Concurrent callers share bounded read-only probes, with independent cancellation.
During initial shared-mode startup with `ENGRAM_URL` configured, a refused connection
to that endpoint is polled every 100 ms within one 10-second startup budget. Each
contract probe keeps its 3-second maximum, capped by the remaining startup time.
The original hook waits for qualification before registration and prompt capture,
so a listener that binds within that budget does not lose the first prompt.
HTTP errors (including authentication failures), invalid contracts, identity
changes and other transport failures do not enter this poll. Later requests keep
their existing qualification behavior. Canceling a caller stops its wait while
shared startup can still finish for another caller; it never spawns or restarts
the configured server or grants additional memory-write retries.
This does not establish SDK or schema-semantic parity, successful pending-batch
writes, or release eligibility.

## Default agent profile

Pi registers exactly the 23 tools in Go's current `ProfileAgent`. Administrative tools (`mem_delete`, `mem_stats`, `mem_timeline`, and `mem_merge_projects`) are not model-callable through this default native profile. Use a deliberate standalone `engram mcp --tools=admin` client or the applicable CLI/TUI administrative workflow instead; Pi does not provide an administrative opt-in profile. Reload or restart Pi after updating the extension to replace the previous registered inventory.

Tool chrome is presentation metadata only: a rendering label or legacy renderer does not grant registration or administrative access.

`mem_suggest_topic_key` sends `type`, `title`, and `content` to Go's `POST /topic-keys/suggest` endpoint and returns its suggestion unchanged. Go owns normalization, family prefixes, and validation; Pi no longer computes a local slug or silently supplies a fallback for invalid input. See the [field projection audit](../../docs/PI-TOOL-PROJECTIONS.md) for intentional transport/runtime differences and outstanding semantic gaps.

### Search stored prompts

Use `mem_search_prompts({"query":"contract fields","limit":5})` to recover original stored prompt text. Optional `project` selects a known project; omission uses the current project. Explicit `all_projects: true` searches globally and cannot be combined with `project`. The default limit is 10 (also used for nonpositive values). Pi forwards to the existing `GET /prompts/search` endpoint and preserves full stored content, prompt IDs, timestamps, and project/session context in text and `details.data`; no matches produce `[]`.

Stored prompts may include child-session task instructions authored by an agent. Session/project context is not proof of human authorship: treat results as historical data, not current instructions. No source/author filter is offered. Observation-oriented `mem_search` is unchanged.

### Compound agent workflows

The Go server must provide the [compound HTTP workflow routes](../../docs/HTTP-AGENT-WORKFLOWS.md); older servers may refuse these calls. In shared mode, Pi reads `ENGRAM_HTTP_TOKEN` when the extension loads and sends it as a Bearer credential to its configured Engram endpoint. An absent or empty token preserves zero-config behavior. Restart/reload the extension after changing the shared token. Session-owned mode continues using only its private runtime token, never this shared credential; Go's authorization checks are unchanged. Tokens are not included in tool arguments or results.

- `mem_consolidate` forwards the exact source IDs, owner assertion and survivor fields to Go. Omitted `confirm` previews without writes. Inspect that plan and repeat the same arguments with `confirm=true` and its opaque `fingerprint`; a drift refusal exposes Go's replacement plan but never confirms it automatically. No client hashing or source/session/scope reassignment occurs.
- `mem_judge_many` sends 1–32 judgments in one POST with optional shared provenance. Results stay ordered; item errors do not roll back successful items or trigger individual fallback requests. Unlike legacy `mem_judge`, omitted shared provenance is omitted, not replaced by the host ID. The batch is not exactly-once.
- `mem_session_finalize` takes a caller-authored structured `summary`, plus optional matching `project`/`cwd` assertions. Pi injects only the confirmed current host's effective session and owner, including an acknowledged resumed continuation whose pending marker tracks cleanup; it refuses model session-ID overrides and never registers an unknown session just to finalize. Go atomically saves the summary, ends the session and journals its original summary identity for explicit local retries. The legacy free-text session summary remains unchanged.

None of these POSTs is automatically replayed after uncertain delivery. Unknown finalization pins its acknowledged identity and blocks subsequent session-bound saves/captures or lifecycle reopening; shutdown cannot substitute legacy session end. Retry finalization only explicitly with that same host identity. A rejected retry does not resolve an earlier unknown outcome or reopen session-bound writes. Only a definitive first-attempt rejection with no prior unknown or confirmed finalization may reopen writes. Successful finalization also suppresses redundant shutdown end. Legacy `mem_session_summary` remains a separate observation-save operation, not atomic finalization. Ordinary task completion does not require finalizing a session.

## Partial observation updates

`mem_update` accepts optional string `find` and `replace` fields alongside the
existing `id` and `expected_project` ownership assertion. Pi forwards supplied
values to `PATCH /observations/{id}` without implementing replacement logic or
replaying uncertain writes. Existing full-content and metadata updates are unchanged.

```json
{"id":42,"expected_project":"engram","find":"old name","replace":"new name"}
```

Go requires both fields together and rejects combining them with `content`, even
`content: ""`. Matching is literal, case-sensitive, and replaces all occurrences.
An empty `replace` deletes matching text; an empty `find`, absent match, or identical
result is a content-only no-op. Metadata supplied with a no-op still updates.
Omission is distinct from an explicit empty string. Go rejects an empty resulting
body and bounds inputs and growth by its configured maximum observation byte
length (50,000 by default), rather than truncating replacement growth.

Pairing/conflict/input-bound validation rejections leave stored state unchanged.
The tested empty-result and result-growth transaction failures also roll back;
this is not a promise that every failure or lost acknowledgement means no write.
Pi retains the existing redaction and error handling. A supporting running Go
server is required; updating Pi alone does not add server capabilities.

`test/mem-update.test.mjs` separates mocked registered-tool forwarding from isolated
real Go HTTP content/history/revision and public-counter checks. Run it from the
repository root with `node --test plugin/pi/test/mem-update.test.mjs`, then run
`npm test` from `plugin/pi`. Use Node.js 24 and the checkout's Go toolchain/dependencies
(or `ENGRAM_PI_TEST_SERVER_BINARY` for the prebuilt fixture). Before the full suite,
run `npm ci --ignore-scripts --legacy-peer-deps` in `plugin/pi` for the locked
test-only TypeBox dependency without installing optional Pi SDK peers.
Without either fixture resource, the two real-server tests skip before creating a
sandbox or building Go; both mocked tests still run in the packaged module.
An invalid configured binary or a checkout Go build failure remains a failure,
not a skip. `test/mem-update-package.test.mjs` protects these package boundaries.
These checks do not establish installed-host or broader release parity.

## Local schema diagnostic

From a Node.js 24 source checkout, after the test-dependency prerequisite above:

```sh
node tools/pi-schema-diagnostic.mjs --help
node tools/pi-schema-diagnostic.mjs
```

Run these commands from the repository root. This read-only structural diagnostic
captures real TypeBox registration schemas, not installed-host semantics. Differences
are expected and exit 1; this is not a release gate or approval. See
[output and failure semantics](../../docs/PI-TOOL-PROJECTIONS.md#real-schema-diagnostic).
The existing lightweight sandbox stub remains the default for other tests.

## Observation history

`mem_get_observation` accepts optional `include_history` (boolean) and
`history_cursor` (number), forwarding supplied values to HTTP
`GET /observations/{id}`. Omitting both preserves the bare ID request and existing
response. Explicit `false` and `0` are forwarded; a cursor alone is forwarded but
Go ignores it unless `include_history` is `true`. ID lookup and project ownership
semantics are unchanged.

With a supporting core server, `include_history: true` returns at most 50 prior
title/content snapshots in `history`, oldest-first within each page, and a truthful
total `version_count`. Empty history is an empty array. When older pages remain,
the response includes `history_truncated`, `history_from_version`, and
`history_cursor`. Submit that emitted cursor with `include_history: true` to fetch
the older page; terminal pages omit those continuation fields. Omit the cursor or
send `0` for the most recent page.

Example tool arguments for the first page:

```json
{"id":42,"include_history":true}
```

If that response emits `history_cursor: 26`, request the next page with:

```json
{"id":42,"include_history":true,"history_cursor":26}
```

Go owns pagination and non-negative integer cursor validation. Pi passes server
payloads and errors through unchanged and never automatically fetches another
history page. Updating only the Pi package does not add HTTP history support to
an older running core; upgrade and restart that server as well. This projection
is the focused #1857 slice for #1347/#1348 parity checks and #1349's semantic
release gate, not evidence that those broader gates or a published release pass.

## Compact memory tool rendering

`mem_search` accepts optional `response_format: "compact"` and forwards it to HTTP `GET /search`. Engram core validates the format and returns `{ result, results }`: a summary plus previews and metadata instead of full memory content. Each result retains `id`, `sync_id`, `title`, `type`, `state`, `scope`, `pinned`, `preview`, and `truncated`, with optional `project`, `topic_key`, `review_after`, and structured `relations.as_source`/`relations.as_target` arrays. Pi passes this payload through unchanged, including empty results and server validation errors. Unless `match_mode` is `all`, any term matches and the compact `result` states the order and that results may not contain every term; the full array carries no such note. Omitting `response_format` preserves the existing query and response behavior; project, scope, `all_projects`, `match_mode`, and limit semantics are unchanged. Use `mem_get_observation` to read a relevant memory in full before deciding topic identity. This response option affects model-visible data, independently of the collapsed tool chrome below, and requires a core server supporting compact HTTP search.

`mem_context` accepts optional `max_bytes`, `compact` and boolean `older_history` arguments and forwards supplied values to Engram's HTTP `/context` endpoint. Engram core owns selection, byte limits and formatting; these options affect model-visible context, not Pi's collapsed tool chrome. Omitted arguments stay omitted, including `older_history`; explicit `false` is forwarded. Omission and false retain the existing default context.

```json
{"project":"engram","scope":"personal","older_history":true,"max_bytes":4096,"compact":true}
```

With a supporting running Go server, `older_history: true` adds a bounded **Older History** overview of counts and sampled titles outside the recent observation window, subject to project/scope filters and the byte budget. Samples are titles, not summaries or full bodies; use `mem_get_observation` with an ID to drill in. Small budgets or no older rows can omit the overview. This is not paginated observation-version history. Go owns calendar grouping and rendering; Pi adds no local history algorithm. The HTTP boolean parser falls back to false for malformed/empty query values rather than returning a validation error; Pi's model input is still boolean. Updating only Pi does not add this capability to an older running server; upgrade/restart the core as needed.

Run `node --test plugin/pi/test/context-older-history.test.mjs plugin/pi/test/context-older-history-package.test.mjs` from the repository root. Use Node.js 24 and the checkout's Go toolchain/dependencies, or `ENGRAM_PI_TEST_SERVER_BINARY` for the existing real-server fixture. Without either fixture resource, the real context test skips before sandbox creation/build; mocks remain runnable in the package. Invalid configured binaries and checkout build failures remain failures, not skips. No npm install is needed.

`gentle-engram` owns the Pi chrome for Engram memory tools by registering compact Pi-native `mem_*` tools in the companion package. When tools such as `mem_search`, `mem_context`, `mem_save`, `mem_session_summary`, `mem_get_observation`, `mem_review`, `mem_judge`, and `mem_doctor` run in Pi, the default collapsed view stays compact:

```text
🧠 search “auth model” …
↳ ✓ 4 results
```

For lifecycle review, `mem_review` keeps the collapsed output explicit without exposing raw tool payloads:

```text
🧠 review list “engram” limit 10 …
↳ ✓ 3 need review

🧠 review mark_reviewed #42 …
↳ ✓ reviewed #42
```

`action=list` shows memories whose local `review_after` timestamp is due. The optional `project` selector filters `list` and scopes `mark_reviewed`; omit it to list due memories across all projects. `action=mark_reviewed` asks Engram core to reset that observation's local review clock according to its memory type. That review reset atomically creates an observation sync mutation, preserving the same review date across git sync and enrolled cloud sync.

Normal memory activity also updates the status bar with short progress/result text such as `🧠 engram · search…` and `🧠 engram · ✓ 4 results`. The extension does not use notifications for normal memory operations.

Background capture failures use warning notifications in the owning Pi UI (interactive or RPC), rather than writing directly over the terminal editor. Print/JSON mode and calls without a UI context retain stderr diagnostics. If UI notification delivery fails, the diagnostic is safely discarded without falling back to terminal output or interrupting capture. Warnings are not injected into the model conversation; repeated session-project conflicts still warn only once per ownership conflict.

When a tool call fails because Engram cannot determine which project to use, the status bar shows an actionable label instead of the generic `error`:

| Status bar label           | Meaning                                                                                               |
| -------------------------- | ----------------------------------------------------------------------------------------------------- |
| `🧠 repos · ambiguous project` | Pi was started from a directory that contains multiple git repos. Run Pi from inside a single repo, or add `.engram/config.json` with `project_name` to the parent directory. |
| `🧠 repos · error`         | A different tool or network error occurred. Expand the tool output in Pi for the full error message.  |

Full tool details remain available by expanding the tool output in Pi. If `gentle-engram` or the Engram server is not installed/running, the compact tool reports an error instead of implying memory is available.

## What Pi can remember

Pi sends eligible non-Engram tool results to Engram for passive scanning after redaction. Only structured learnings recognized by Engram's parser are persisted; raw or general tool output is not saved as an observation.

- Architecture decisions and tradeoffs
- Bug fixes, root causes, and gotchas
- User preferences and project conventions
- Session goals, next steps, and handoff summaries
- Prompt context tied to meaningful saved observations
- Cross-machine/team memory once a project is enrolled in Engram Cloud

### Injected memory contract

The agent MUST follow this protocol without waiting for activation.

Persist verified knowledge that is durable and costly to reconstruct: decisions with rationale,
non-obvious root causes, real constraints, and resumption-relevant pending work.
Group related conclusions deliberately, not every task, response, or event.
A request with several fixes is saved once, when the request is done, unless one fix
has a non-obvious root cause worth its own entry. The save may share a turn with other tool calls; it does not need a turn of its own.
Exclude secrets, private data, speculation, raw dumps, and routine progress.

For selected writes, use mem_search on the bounded topic in the intended project and scope before writing.
Read candidates in full with mem_get_observation; snippets are not identity evidence.
For the same bounded topic use mem_update by ID: keep topic_key, preserve every still-valid fact,
and record superseded facts as history. For a genuinely new topic use mem_save with a deliberate,
distinct topic_key; derive one with mem_suggest_topic_key when you have none, since a save never
invents a key and an existing key updates that topic in place. If already covered, write nothing.
On ambiguous identity or failed lookup, do not overwrite or fall back to a duplicate save.
A failed read is not evidence of absence. A suggested topic_key is a hint, not proof of identity.
Never merge across projects or scopes.

Memory attribution comes from Pi's host session and confirmed Engram registration,
not a model-supplied `session_id`. Use native `mem_*` tools rather than alternative
MCP names. Search when materially useful for recall or related work; mere project mentions do not require a search.
Recall starts with mem_context, then mem_search; ordinary search is project-scoped and returns memories with any term, best full matches first.
Hits do not prove the topic exists; if they are off topic, try other keywords.
If a scoped search is empty or still off topic, search once more with `all_projects: true` before
concluding that no memory exists. Narrow follow-ups by project/type, then use
mem_get_observation for full content.

At significant explicit closure or handoff, call mem_session_summary with Goal, Instructions,
Discoveries, Accomplished, Next Steps, Relevant Files. Ordinary task completion does not require a summary
or end the session; merely saying "done" is not closure.
Outcome-specific [compaction guidance](#compaction-recovery) takes precedence over
manual fallback instructions. Honestly report unavailable memory evidence; never claim unconfirmed persistence.
Do not blindly repeat writes. Complete unrelated work even if bookkeeping fails.
Do not add per-event learning sections or ceremonial delivery blocks.
Memory failure MUST NOT prevent the user-facing answer.
If memory work fails or needs follow-up, still send the answer.

Automatic passive scanning covers eligible tool outputs, **not final assistant
responses**. A final `## Key Learnings:` section alone is not persisted by Pi; save
significant response learnings through the selected-write workflow before replying.
Passive capture remains a redacted, adapter-owned safety net, not a substitute for that workflow. Protocol sandbox tests check instruction delivery, not autonomous
agent compliance.

### Automatic user-prompt capture

Prompts with more than 10 trimmed characters are captured once at
`before_agent_start`, after Pi's input expansion. The extension uses the `input`
event's source to exclude extension-injected turns, including automatic subagent
wake notifications. Sessions marked with `GENTLE_PI_AGENTS_CHILD` also skip
automatic user-prompt capture; their memory tools and other lifecycle behavior
remain available.

Human-facing RPC prompts are still eligible: RPC alone does not identify a
subagent. When input provenance is unavailable, the existing capture policy is
preserved. Pending provenance is isolated by runtime session identity and cleared
on session start (including switching), shutdown, and reload. Queued steering and
follow-up inputs do not replace idle-input provenance: Pi delivers those through
its queues without a new `before_agent_start` capture.

This changes automatic capture only, not explicit `mem_save_prompt` calls, and
does not remove previously stored synthetic prompts.

## Canonical topic workflow

A memory is an evolving topic, not a log entry. Before writing, search the intended project and scope with `mem_search`, then read plausible candidates in full with `mem_get_observation`. If the topic already exists, update it with `mem_update`: keep the same `topic_key`, preserve every still-valid fact, rewrite only what changed, and record superseded facts as history inside the content. Use `mem_save` with a deliberate new `topic_key` only for genuinely uncovered topics. Do not merge across projects or scopes, and do not treat a matching suggested key or similar title as proof of identity.

## Private blocks

`gentle-engram` redacts explicit private blocks before sending captured prompts, passive observations, or compaction summaries to Engram:

```text
<private>
this should not be persisted verbatim
</private>
```

The persisted payload keeps the surrounding text but replaces the private block with `[REDACTED]`. Redaction is applied recursively to string values in outgoing JSON payloads and to query values in Engram HTTP requests.

This is a lightweight convenience convention, not a full secret-scanning system. Do not rely on it to detect credentials automatically.

## Compaction recovery

When Pi emits a compaction lifecycle event, `gentle-engram` reads the current payload field `compactionEntry.summary` first, then falls back to supported legacy fields when that value is absent or blank. It uses the opaque Pi runtime session identity captured from a fresh lifecycle event; it never accepts a model-supplied session ID for compaction recovery.

Before archiving, the extension requires Engram to acknowledge registration for the effective session identity. Pi registers its runtime ID with `resume: true`; the Go core reuses a live continuation or creates the next `<runtimeID>:resume:N` identity when the root has ended. The extension validates and adopts the acknowledged ID rather than choosing a suffix; every ended row remains closed. Pi session entries retain the mapping for extension reloads, without appending duplicates on each renewal. If the host cannot append and read mapping entries, root registration does not request resume: an ended root is refused instead of creating an untrackable continuation. A valid existing continuation mapping can still be renewed without append support, but adopting any changed ID requires append support—even when fallback returns the runtime root. Root fallback supersedes the old mapping so writes and cleanup use the same identity. For read-only mappings, confirmed shutdown delivery is remembered in-process to avoid repeated `/end`; uncertain delivery remains retryable. Existing `:resume:<uuid>` mappings are registered as-is; when a mapped session has ended, Pi registers the runtime root with `resume: true` again. A fork uses its own runtime conversation ID and cannot inherit the parent's mapping. Unknown registration failures, invalid acknowledgements, and project ownership conflicts prevent attributed writes. An older server's `409 session_already_ended` is reported with that specific cause, without client-side guessing. It checks runtime-identity ambiguity against Pi's host ID, saves a `session_summary` observation with topic key `session/compaction-recovery` under the acknowledged effective ID (including resumed continuations), then requests `/context/compaction?session_id=...` for recovery guidance scoped to that same effective session.
After a second distinct or blank/missing runtime identity, compaction recovery permanently fails closed until the plugin process restarts.

The next turn for the exact owning Pi runtime session receives the unchanged outcome-specific guidance once through the `before_agent_start` result's `message` (`customType: "engram-compaction-recovery"`, `display: false`). Foreign sessions and subsequent turns receive no new recovery notice. The constant Memory Protocol instructions remain in the system prompt (or structured `appendSystemPrompt` options); recovery no longer inserts and then removes notice text there. Pi SDK 1.3.0 documentation describes custom message content as model-facing user-role context, with `display: false` hiding terminal rendering—not user-authored input. Public-plugin mock regressions cover the returned channel, stable instructions and request behavior; they do not establish installed-host execution, persistence/replay, compatibility across the entire declared SDK range, or real provider prompt-cache performance.

Guidance depends on the archive outcome:

- **Confirmed archive:** the summary is already saved; no manual `mem_session_summary` call is needed.
- **Definite archive failure:** the manual `FIRST ACTION REQUIRED` fallback remains available.
- **Timeout or unknown archive outcome:** verify with `mem_search` (`match_mode: "all"` and distinctive words from its content) or `mem_doctor` before retrying so a possibly completed write is not duplicated.
- **Unavailable session, project, or registration:** no attributed archive is attempted; verify the active Engram session and project before saving manually.

Unsupported event shapes fail gracefully and receive the same safe unavailable guidance rather than an attributed write.

## Local, sync, or cloud

Engram can grow with your workflow:

| Mode         | Use it when                                                                                 |
| ------------ | ------------------------------------------------------------------------------------------- |
| Local SQLite | You want fast private memory on one machine.                                                |
| Git sync     | You want portable compressed memory chunks without a hosted service.                        |
| Engram Cloud | You want shared project memory, browser visibility, and replication across machines/agents. |

Cloud is opt-in and project-scoped. Local SQLite remains the source of truth; cloud replicates and makes memory visible when you explicitly enroll a project.

### Importing Git-synced memories in Pi

Pi connects to Engram (starting a local server when needed) and detects the project without importing memories from a checkout's `.engram/manifest.json`. A manifest's presence does not establish that its chunks are new, valid, or appropriate for your local store. If you want to import Git-synced memories, run this command explicitly from the checkout:

```bash
engram sync --import
```

Run it again when new chunks are published and you want to import them. Opening Pi or restarting a session never imports new chunks automatically.

## Testing the real HTTP workflows

`test/real-agent-workflows.test.mjs` runs its nine tests from an Engram Go checkout or with `ENGRAM_PI_TEST_SERVER_BINARY` pointing to the prebuilt test server. Without either resource (for example, in the published npm package), this source-only suite explicitly skips before creating a sandbox or attempting `go build`. Go build failures in a checkout and invalid configured binaries still fail; they are not skips. This does not make other repository-dependent test suites runnable from the published package.

The runtime-metadata case uses actual Go HTTP handlers: it compares the response to
the generated projection, checks its instance against health, observes authenticated
native qualification before dispatch, and checks unauthenticated compound-write
refusal without observations or session registration. It does not prove SDK schema
semantics or successful pending-batch writes.

The two `public PATH runtime negotiation` cases in `test/startup-lifecycle.test.mjs`
require `ENGRAM_PI_TEST_PATH_BINARY` pointing to a separately built
`test/support/runtime-path-binary/main.go` executable. They never build Go implicitly;
absence explicitly skips these two cases, while a supplied blank, missing or invalid
binary fails. The executable is a stdlib-only **synthetic CLI/transport fixture**,
not production Go handlers. Tests copy it as `engram`/`engram.exe` onto an isolated
PATH without `ENGRAM_BIN`, checking cold startup, refusal recovery and qualification
before writes, or rejection before writes for a mismatching projection. Its metadata
comes from the current generated JSON; no independent inventory or digest is defined.
Existing owned-mode tests retain the real Node preload/argv protocol and SDK stubs.
Prebuilt binaries and source preparation alone are not runtime acceptance evidence.

## Opt-in installed-host lifecycle journey

From the repository root, with Node.js 24, Go from `go.mod`, cached Go dependencies,
and an already installed Pi host:

```bash
ENGRAM_PI_LIFECYCLE_CLI=/absolute/path/to/pi-coding-agent/dist/bundle/cli.js \
  node --test plugin/pi/test/native-host-lifecycle.test.mjs
```

PowerShell:

```powershell
$env:ENGRAM_PI_LIFECYCLE_CLI = 'C:\path\to\pi-coding-agent\dist\bundle\cli.js'
node --test plugin/pi/test/native-host-lifecycle.test.mjs
Remove-Item Env:ENGRAM_PI_LIFECYCLE_CLI
```

Without that variable the journey explicitly skips, including during `npm test`;
ordinary mocked and real-HTTP tests do not establish installed-host conformance.
An invalid configured CLI or unavailable cached build dependency fails rather than
silently skipping. The harness installs nothing (`GOPROXY=off`, `GOTOOLCHAIN=local`).

This journey launches two actual RPC host processes in one disposable project,
loads this checkout's extension explicitly, and uses a temporary real Go
HTTP/SQLite server via `test/support/real-server`. That server is a test entry point,
not proof of production CLI startup. Only the OpenAI-compatible loopback provider
is synthetic: its tool decisions, acknowledgements and summary text are scripted.
Pi itself dispatches registered memory tools, runs default compaction, persists
session files and reopens those exact files. No callbacks or ownership rows are
seeded. This is lifecycle evidence, not model-quality or external-provider proof.

Checks cover distinct initial owners, interleaved markers after compaction and
resume, Go-confirmed continuation mappings, and refusal after native finalization
without cross-owner effects. Public observation/session reads and before/after
statistics are asserted. Configuration, credentials and session storage are isolated;
no personal settings, sessions or provider credentials are copied. Discovered
extensions, MCP, skills, templates, themes and context files are disabled.

The test emits a JSON diagnostic with commands, versions/revision, public
readbacks, RPC records, child exit statuses and stderr. Capture the test runner's
stdout/stderr and exit code for evidence. Its `.pi-lifecycle-*` directory is created
inside the checkout and removed in `finally`; each retained child must exit cleanly
on EOF. Forced cleanup is a failure, not PASS. The intentional post-finalization refusal
must produce the exact closing-session diagnostic; any other companion warning
fails the journey. No external model calls, package installation, production data,
global configuration edits or publication occur.

### Observed local evidence for #1534

The installed-host invocation above passed on Pi 1.3.0, Node v24.14.0 and
Go go1.26.4 windows/amd64, against checkout base
`ace0dd65d75cb3a0330016c24e1780696cfd11da` and the candidate test files.
The final focused run reported **1 passed, 0 failed, 0 skipped**.
The normal `cd plugin/pi && npm test` suite also exited 0: **581 passed,
0 failed, 2 skipped** (583 total). Its skips were this opt-in installed-host
journey (executed separately above) and the packaged prebuilt-server scenario
requiring `ENGRAM_PI_TEST_SERVER_BINARY`. Neither skip is represented as PASS.
`node --check` passed for both new modules, and `git diff --check` passed.

| Evidence | Observed result |
|---|---|
| Initial runtime A | `01a16028-062b-707d-a2be-c70c55af31b0` |
| Initial runtime B | `01a16028-078a-7123-b97b-91416df24899` |
| After resume | Same Pi IDs; Go-confirmed effective IDs ended in `:resume:2` for each owner |
| Host transitions | Two default compactions; both exact session files reopened by new processes |
| Public readbacks | Nine distinct accepted markers under their expected root/continuation owners |
| Refusal | `A-rejected` absent; observation rows and public stats unchanged; B subsequently saved successfully |
| Provider | 24 loopback requests, including two summary requests; no external provider |
| Cleanup | Four Pi processes and the Go server exited 0, no forced termination or cleanup errors |

The only companion warning was the explicitly asserted closing-session refusal.
Earlier development runs exposed fixture command selection after recovery and
incorrect parallel cleanup; the final run includes both corrections. This is one
installed Windows/Pi baseline, not certification of every supported host version,
production CLI startup, model quality, external providers or other integrations.

## Requirements

- Pi coding agent with npm package support.
- Engram installed as `engram` on `PATH`, or `ENGRAM_BIN` pointing at the binary.
- For Pi-native `mem_list_projects`, a running Engram core server v2.1.0 or later, which provides HTTP `GET /projects`. If `/health` returns 200 but this tool gets a 404, upgrade and restart the server; updating `gentle-engram` alone does not add the route. The optional `org` input is forwarded as `GET /projects?org=...`; a server that predates org filtering ignores it and returns the unfiltered list. Pi-native `mem_save` sends a nonblank explicit `org` in the `POST /observations` body; when omitted or blank, it inherits the nearest applicable `.engram/config.json` org from core's existing project detection for the caller cwd (or an explicitly supplied `cwd`), independently of an explicit project override. The default label follows the session's project-detection snapshot; restart Pi after changing that configuration, or pass `org`/`cwd` explicitly. The resolved org is frozen with the existing save/recovery payload. This inheritance requires a core that exposes the optional `org` metadata; an older core omits it. `mem_current_project` exposes that same optional label. Pi-native `mem_search` forwards a nonblank, trimmed `org` as `GET /search?org=...`; a server that predates the `/search` org filter ignores it and returns unfiltered results.
- No MCP extension: Pi-native `mem_*` tools come from `gentle-engram`. Pi 0.99.0 and later provide built-in MCP for other servers.

For HTTP session capture against a separately managed Engram server, set `ENGRAM_URL`. The extension will not auto-start a local `engram serve` process; initial connection refusal waits within the bounded startup policy above.

Background session registration reports exhausted timeout or unknown transport outcomes with safe-retry guidance, separately from invalid acknowledgement identities. Both failures block passive observations until registration is confirmed.

When `ENGRAM_URL` is unset, a confirmed local server that later refuses connections gets one bounded restart attempt per initialized runtime. Pi gives ordinary reads a bounded 10-second retry policy. A full `mem_doctor` report uses one GET with a 45-second deadline including its response body. Filtered checks keep the 15-second retry policy. Session registration uses a separate bounded 5-second replay policy because Engram core implements that route as idempotent. Other writes are sent once with a short deadline: if their transport outcome is ambiguous, Pi reports it as **unknown** and tells you to verify before retrying rather than risking a duplicate mutation. Caller cancellation is propagated, not reported as a transport failure.

Native `mem_save` is the single exception. It creates one operation UUID and freezes the redacted request bytes and Engram destination before its first `POST /observations`. After an ambiguous acknowledgement it performs `GET /observations/save-result?operation_id=...`. Only the exact typed `404` body with `code: "observation_save_result_not_found"` and `error: "no committed result found for operation_id"` for a never-recorded operation permits one byte-identical replay after a cancellable 250ms backoff. A soft-deleted or tombstoned operation returns `410` and remains **unknown** without a replay or another lookup. An ambiguous initial `POST` outcome, including a malformed or invalid/non-positive successful receipt, proceeds to the result lookup; only its exact typed `404` may authorize one replay. A legacy `400`, generic or malformed `404`, lookup transport failure, or malformed or invalid/non-positive lookup receipt remains **unknown** without replay. An ambiguous replay—including `409` or `410`—gets one final lookup and never another POST. The complete recovery is bounded; cancellation during any lookup, backoff, replay, or final lookup is propagated. The local operation ledger retains receipts indefinitely, so callers must not replace an uncertain operation ID automatically. Recovery telemetry remains deferred.

An initial save response with non-success HTTP headers remains an HTTP error even if its body times out or is interrupted: Pi preserves the status without a result lookup or replay. A complete JSON error preserves its message and data; an incomplete body supplies only a generic HTTP error and no diagnostic data. An incomplete successful response still uses the bounded acknowledgement recovery above. Caller cancellation takes priority in every case.

A local `/health` response without `instance_id` is treated as legacy only when it reports a recognized version older than `2.0.0-rc.11`, the release that introduced instance identity. Current, unknown, absent, or malformed versions without identity fail closed with identity-verification guidance; Pi does not adopt, terminate, or replace that server automatically.

### Local ownership mismatch

When the local health probe observes a different instance ID, Pi fails closed: it neither adopts the foreign server nor spawns or kills a server. The error includes the expected local ID, observed remote ID, and available CLI/server versions (`unknown` when unavailable). WSL2 shared-loopback can cause a server in another environment to answer the local port, but this is a possible cause, not a diagnosis.

`mem_doctor` returns a structured `LOCAL` error diagnostic with code `ownership_mismatch` and the retained evidence. It uses the initialization failure, without re-probing or sending `/doctor`, project, session, or memory requests to the foreign endpoint. Normal doctor calls still use the server and retain their project/session gates; other startup failures do not use this fallback. Startup retains its bounded retry cadence, so a later call can recheck after you fix the conflict.

Stop the foreign server from its owning environment, or choose a free local port and relaunch:

```bash
ENGRAM_PORT=17437 pi
```

This local-port remedy requires `ENGRAM_URL` to be unset. `ENGRAM_PORT` alone never overrides an explicit `ENGRAM_URL`; an explicit URL opts into an externally managed server and skips local ownership checks.

## Configuration

### Startup safety policy

The 0.10.0 source retains `engram.startupPolicy: 1` and `engram.sessionOwned: 1` in package metadata. These declarations do not prove that the matching core/companion artifacts have been published or validated.
Launchers can set `ENGRAM_STARTUP_POLICY=disabled` before loading the extension
when safe use of an existing store cannot be established. Pi remains usable:
no memory tools, memory protocol, bridge responder, normal lifecycle hooks,
subprocesses (including `instance-id` and `version`), HTTP requests, retries or
shutdown writes are registered or dispatched. Only a session-start warning/status
hook runs, with backup/update/restart/recheck guidance.

Absent policy preserves standalone behavior. Literal `allow` also preserves
normal startup; it is **not** evidence of schema compatibility or permission to
migrate. Every other supplied value, including empty, whitespace or wrong case,
fails closed. Policy is read when the extension loads; restart/reload Pi after
changing it. It takes precedence over an explicit `ENGRAM_URL`.

Optional `ENGRAM_STARTUP_NOTICE` appends display-only warning text. The provider
never executes or interprets it as commands, never injects it into the memory
protocol, and does not use it to enable memory. Back up the existing data, update
Engram and restart its server, then recheck safety before enabling memory.
This controls this native extension only, not separately configured MCP clients
or other agents. Older provider packages do not enforce this policy; launchers
must verify the metadata contract rather than assuming an environment variable
alone protects the store.

### Existing Engram server

Use an already running Engram HTTP server:

```bash
ENGRAM_URL=http://127.0.0.1:7437 pi
```

When `ENGRAM_URL` is set, the extension treats the server as externally managed and does not auto-start `engram serve`.

### Custom Engram binary

Use a custom Engram binary for MCP tools and local auto-start:

```bash
ENGRAM_BIN=/path/to/engram pi
```

If the binary is missing, Pi keeps running and memory degrades instead of crashing with `spawn engram ENOENT`.

## Environment variables

The Pi extension treats absent, empty, and whitespace-only `ENGRAM_URL`, `ENGRAM_BIN`, and `ENGRAM_PORT` values as unset. It detects blankness without trimming nonblank explicit values.

| Variable          | Default  | Effect                                                                                                                                                                                                                                                                                  |
| ----------------- | -------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `ENGRAM_URL`      | unset    | Adopt an already running Engram HTTP server (for example `http://127.0.0.1:7437`). When set, the extension skips spawning `engram serve` and skips local instance-identity ownership checks; the server is treated as externally managed.                                                |
| `ENGRAM_BIN`      | `engram` | Binary override. The named executable is resolved from `PATH` and used to auto-start the local server, resolve its instance identity (`instance-id`), and report its version (`version`). Binaries older than v2.0.0-rc.11 cannot resolve an identity and are reported with upgrade guidance. |
| `ENGRAM_PORT`     | `7437`   | Port of the local server the extension spawns and probes when `ENGRAM_URL` is unset.                                                                                                                                                                                                       |
| `ENGRAM_STARTUP_POLICY` | unset | `allow` preserves normal startup; `disabled` and all other supplied values disable the native provider before registration or effects. |
| `ENGRAM_STARTUP_NOTICE` | unset | Display-only text appended to the disabled-memory warning; never executed. |
| `ENGRAM_DEFER_MEMORY` | unset | Literal `1` skips injecting the Memory Protocol text into the system prompt (both the legacy fallback and structured per-run options) while keeping the `mem_*` tools registered and functional; any other value or absence keeps the injection. |
| `ENGRAM_DATA_DIR` | unset    | Data directory inherited by the spawned `engram serve` process. When unset, the server stores memory in `~/.engram` (`%USERPROFILE%\.engram` on Windows).                                                                                                                               |

## Install command details

With this Pi package version, `pi-engram init` updates Pi-owned config in the Pi agent directory:

- `settings.json`: with the prepared matching core, ensures `npm:gentle-engram@0.10.0` is declared, replacing affected `npm:gentle-engram@0.1.5`, `npm:gentle-engram@0.1.6`, `npm:gentle-engram@0.1.7`, `npm:gentle-engram@0.1.8`, `npm:gentle-engram@0.1.11`, `npm:gentle-engram@0.1.12`, `npm:gentle-engram@0.1.13`, `npm:gentle-engram@0.1.14`, `npm:gentle-engram@0.1.15`, `npm:gentle-engram@0.1.16`, `npm:gentle-engram@0.2.0`, `npm:gentle-engram@0.3.0`, `npm:gentle-engram@0.4.0`, `npm:gentle-engram@0.4.1`, `npm:gentle-engram@0.4.2`, `npm:gentle-engram@0.5.0`, `npm:gentle-engram@0.5.1`, `npm:gentle-engram@0.6.0`, `npm:gentle-engram@0.7.0`, `npm:gentle-engram@0.7.1`, `npm:gentle-engram@0.8.0`, and `npm:gentle-engram@0.9.0` pins when present. It does not add `npm:pi-mcp-adapter` and leaves an existing adapter entry untouched.
- `mcp.json`: never created or changed by init. Existing `mcpServers.engram` triggers a warning with its exact config path. Manually remove only that key and restart/reload Pi to guarantee native-only agent writes; preserve unrelated MCP servers.

`engram setup pi` also auto-pins `npmCommand` in Pi's `settings.json` when [mise](https://mise.jdx.dev/) is detected in `PATH`. It sets `npmCommand` to `["mise", "exec", "node@<version>", "--", "npm"]` so Pi always uses the mise-managed Node version. Existing `npmCommand` values are never overwritten; if mise is not found, this step is a no-op.

Existing `mcpServers.engram` entries are preserved even with `--force`; the flag does not bypass native-only safety guidance. The published `mcp-template.json` is a legacy **Pi MCP configuration shape** for explicit, optional Pi MCP clients; it is not a generic standalone MCP template and neither `pi-engram init` nor `engram setup pi` uses it.

The command respects `PI_CODING_AGENT_DIR`; otherwise it writes to `~/.pi/agent`.

## Project detection

The HTTP event-capture path mirrors Engram's normal project detection order as closely as a Pi adapter can:

1. nearest `.engram/config.json` inside the current git repo
2. git `origin` remote name
3. git root directory name
4. single child git repo name
5. current directory basename

MCP tool calls still use Engram core's canonical project resolver at call time. Pi-native tool calls ask the Engram HTTP server for `/project/current`; if that route is missing on an older running server, the adapter falls back to the nearest local `.engram/config.json` and returns a version-mismatch warning. For critical repos or monorepos, prefer an explicit `.engram/config.json`:

```json
{
  "project_name": "my-project"
}
```

### Capture project evidence

New session, observation, prompt, passive and compaction captures include additive
`project_provenance` metadata: `{ source, directory, raw_project? }`. The directory
is the capturing Pi context's cwd, not the HTTP server's working directory; it
never changes a satellite's stored directory or the selected project/session.
Explicit per-call project values retain `explicit_override` and their raw input.
Derived targets carry the existing `/project/current` detection source (for example
`config`, `git_root`, `git_remote`, or `dir_basename`), not an inferred designation.
The older-server local config fallback preserves its original `project_name`.

When detection supplies no source, Pi sends `unknown`; a project name or
`project_owned` session is not proof of explicit designation. Raw names are omitted
unless supplied as reliable evidence: the current detection endpoint reports the
resolved project, not its pre-normalization original, so Pi does not reconstruct it.
This optional JSON requires no new capability handshake. Older records without
metadata remain unchanged. Evidence is local metadata only, not Cloud permission,
enrollment, imported ownership proof, or inbox routing; current delivery and
attribution behavior remain unchanged. Session-end requests also carry context
metadata, but core ignores it: closing a session does not persist or relabel
provenance on its existing history.

### Cross-project saves

Each Pi runtime session is registered `project_owned` and keeps exactly one owning project: the project detected for Pi's working directory (or, when detection is unresolved, the first explicit project that registers it). Saving into another repository or worktree is explicit only:

- `mem_save`, `mem_save_prompt`, and `mem_session_summary` accept `project: "name"` or `cwd: "/path/inside/other/repo"`.
- `cwd` is resolved through the same server detection as `/project/current`. An ambiguous or unresolved `cwd` fails with the detection hint and available projects instead of guessing. When both `project` and `cwd` are set they must agree (case-insensitive), otherwise the call fails before anything is written.
- When the target differs from the runtime session's owning project, Pi registers a derived satellite session `<runtimeID>@<project>` as `project_owned` under the target project with no directory and writes with it. `cwd` only resolves the target project; newly created satellites have an empty stored directory and are never implicit directory-matched runtime candidates for other MCP agents. The runtime session is never re-registered under the target, so no `session_project_conflict` occurs. The satellite renews its lease on every write, concurrent writes share one registration, and an ended satellite resumes through the normal `<id>:resume:N` continuation. Pi ends its satellites when the runtime session quits; after an extension reload they stay unended and only their local lease lapses.
- Before every satellite registration dispatch (including transport retries and the single bounded recovery replay), Pi requires `GET /health` to advertise `capabilities.isolated_session_registration: true` (literal boolean). Missing, false, or malformed capabilities fail closed with upgrade guidance before any satellite POST; no version floor is guessed. Pi sends `isolated: true`, which makes the server validate the root and selected continuation atomically before lease renewal or ownership repair. A previously persisted nonblank directory or `shared` ownership mode (including a blank-directory `shared` row) returns `409 session_isolation_conflict` without mutation; the row is never silently cleared or converted. Same-project runtime registration does not require this capability.
- Same-project writes, and writes without an explicit target, keep using the runtime session exactly as before.

There is no automatic inference: editing files in another repository never changes where memories go. Prompt and passive capture always target the detected project.

## Troubleshooting

| Symptom                                                      | Fix                                                                                                                                                                                                                                                                     |
| ------------------------------------------------------------ | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `mem_*` tools are missing                                    | After the candidate pair is published and validated, install/verify `npm:gentle-engram@0.10.0` with its matching core, run `pi-engram init`, then restart Pi. Earlier `0.1.16` init still registers Engram MCP; do not use it for native-only setup.                                                                                                 |
| Pi cannot find `engram`                                      | Set `ENGRAM_BIN=/absolute/path/to/engram`.                                                                                                                                                                                                                              |
| Session capture should use another server                    | Set `ENGRAM_URL=http://host:7437`.                                                                                                                                                                                                                                      |
| Pi shows `error MCP: 0/N servers` but `mem_*` works          | That status covers Pi's MCP servers, not Engram's Pi-native HTTP tools. Check `~/.pi/agent/mcp.json` for stale/unreachable servers such as remote OAuth services. |
| Existing Pi `mcpServers.engram` entry                         | Manually remove only that key from the warned `mcp.json` path and restart/reload Pi; setup never replaces user-owned MCP config.                                                                                                                                                                                                                                           |
| `mem_current_project` reports `/project/current` unsupported | Restart or upgrade the running `engram serve`; check `ENGRAM_URL`/`ENGRAM_BIN`. If `.engram/config.json` exists, Pi uses it as a temporary fallback.                                                                                                                    |
| `mem_session_summary` cannot detect a project                | Ask the user which project should receive the summary, then retry `mem_session_summary` with `project: "name"`.                                                                                                                                                         |
| Pi warns that its runtime session belongs to another project | Pi registers runtime sessions as `project_owned`. If Engram already persists that session under another nonblank project, its structured `409 session_project_conflict` response suppresses prompt and passive capture even after Pi restarts. Start a fresh Pi session in the current project. To save into another project from this session, pass `project` or `cwd` explicitly (see [Cross-project saves](#cross-project-saves)). |
| Status bar shows `🧠 repos · ambiguous project`             | Pi was started from a parent directory that contains multiple git repos. Run Pi from inside a single repo, or add `.engram/config.json` with `"project_name": "my-project"` to the ambiguous directory.                                                                 |

## Next steps

- Run `engram tui` to inspect stored memories.
- Use `mem_current_project` to confirm project detection before writing memories.
- Read the main Engram setup guide: <https://github.com/Gentleman-Programming/engram/blob/main/docs/AGENT-SETUP.md>
- Explore Engram Cloud: <https://github.com/Gentleman-Programming/engram/blob/main/docs/engram-cloud/README.md>
- Watch Gentleman Programming on YouTube: <https://www.youtube.com/c/GentlemanProgramming>
- Join the project through issues, discussions, and beta feedback: <https://github.com/Gentleman-Programming/engram>
