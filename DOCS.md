[← Back to README](README.md)

# Engram — Technical Reference

**Persistent memory for AI coding agents**

This is the complete technical reference for Engram. For getting started, see the [README](README.md). For per-agent setup, see [Agent Setup](docs/AGENT-SETUP.md).

---

## Quick Navigation

| Section                                                   | What you'll find                                             |
| --------------------------------------------------------- | ------------------------------------------------------------ |
| [Database Schema](#database-schema)                       | Tables, FTS5, SQLite config                                  |
| [Documentation Authority](#documentation-authority)       | Which doc owns each contract and what must change together   |
| [Documentation surface catalog](#documentation-surface-catalog) | Audience, authority, status, and review routing for tracked Markdown |
| [CLI Reference](#cli-reference)                           | General command inventory and detailed CLI links             |
| [HTTP API](#http-api-endpoints)                           | All REST endpoints with request/response details             |
| [MCP Tools](#mcp-tools-27-tools)                          | Detailed reference for all 27 memory tools                   |
| [MCP Project Resolution](#mcp-project-resolution)         | Auto-detection algorithm, response envelope, tool categories |
| [Memory Protocol](#memory-protocol)                       | When/how agents should use the tools                         |
| [Project Name Normalization](#project-name-normalization) | Auto-detection, normalization, similar-project warnings      |
| [Features](#features)                                     | FTS5 search, timeline, privacy, git sync, compression        |
| [TUI](#terminal-ui-tui)                                   | Screens, navigation, architecture                            |
| [Running as a Service](#running-as-a-service)             | systemd setup                                                |
| [Design Decisions](#design-decisions)                     | Why Go, why SQLite, why no raw auto-capture                  |

For other docs:

| Doc                                         | Description                                                                                   |
| ------------------------------------------- | --------------------------------------------------------------------------------------------- |
| [Installation](docs/INSTALLATION.md)        | All install methods + platform support                                                        |
| [Engram Cloud](docs/engram-cloud/README.md) | Cloud landing page, quickstart path, branding, and reference links                            |
| [Agent Setup](docs/AGENT-SETUP.md)          | Per-agent configuration + compaction survival                                                 |
| [Codebase Guide](docs/CODEBASE-GUIDE.md)    | Definitive guide to repository structure, package ownership, flows, and maintainer guardrails |
| [Capture Project Provenance](docs/CAPTURE-PROJECT-PROVENANCE.md) | Optional local capture evidence, compatibility and limits |
| [Local Project Aliases](docs/PROJECT-ALIASES.md) | Local key/cwd alias administration and read-only future-derivation preview |
| [Cloud Inbox State](docs/CLOUD-INBOX-STATE.md) | Read-only foreign state, reserved inbox retention and transport exclusion |
| [Agent Contract](docs/AGENT-CONTRACT.md)    | Go-owned MCP agent-contract foundation, generation, digest, and explicit Pi parity gaps |
| [Pi HTTP Runtime Contract](docs/RUNTIME-CONTRACT.md) | Separate Go HTTP handler registry, identity, digest, and expected projection |
| [Architecture](docs/ARCHITECTURE.md)        | How it works, session lifecycle, CLI reference, project structure                             |
| [Plugins](docs/PLUGINS.md)                  | OpenCode & Claude Code plugin details                                                         |
| [Team Usage](docs/TEAM-USAGE.md)            | Scope conventions, language strategy, and sync behavior for collaborative teams               |
| [Comparison](docs/COMPARISON.md)            | Why Engram vs claude-mem                                                                      |

---

## Documentation Authority

When documentation and code disagree, this table says which doc surface is canonical for each contract, where the code-level authority lives, and which sibling docs must change together with it.

Reader and status guide:

- [README.md](README.md) is the concise product overview; this living `DOCS.md` is the full technical reference. Maintainer and contributor guides explain how to work with the system rather than replacing the contract-specific authorities below; the [Codebase Guide](docs/CODEBASE-GUIDE.md) covers ownership and guardrails.
- These living docs are maintained and checked against shipped code and tests, not presumed to be generated copies. A historical record does not supersede shipped behavior or its tests. Generation is claimed only where a source-to-copy path is verified below.
- [CODEOWNERS](CODEOWNERS) assigns the default reviewer/owner `@Gentleman-Programming` to paths without a more specific match, including these docs; review ownership does not make every document canonical.

| Contract                               | Canonical doc surface               | Code authority                                                               | Must change together                                                                                                                       |
| -------------------------------------- | ----------------------------------- | ---------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------ |
| MCP tool inventory                     | DOCS.md "MCP Tools"                 | `internal/mcp/mcp.go` registrations + `ProfileAgent`/`ProfileAdmin`          | `docs/ARCHITECTURE.md` tool table; `docs/AGENT-SETUP.md` setup claims; `docs/PLUGINS.md` comparison table; README.md intent table (subset) |
| Tool input schemas                     | DOCS.md per-tool sections           | `internal/mcp/mcp.go` (live schemas); `internal/mcp/testdata/tool-contract-v1.json` (test-enforced v1 compatibility baseline; change only when intentionally changed) | (none)                                                                                                                                     |
| Agent contract foundation              | docs/AGENT-CONTRACT.md              | `internal/mcp/agent_contract.go` plus the existing Go MCP registrations/profile | `docs/contracts/agent-contract-v1.json` (generated; Pi/runtime parity is not yet implemented) |
| Core and Pi HTTP contracts             | docs/RUNTIME-CONTRACT.md            | `internal/server/runtime_contract.go` actual route bindings and stable projection | `internal/server/runtime_contract_test.go`; `internal/server/runtime_contract_current_test.go`; `tools/runtime-contract/`; `plugin/pi/runtime-contract.json`; `plugin/pi/core-http-v1.json`; `internal/server/core_contract_test.go` |
| SQLite schema                          | DOCS.md "Database Schema"           | `internal/store/store.go` `Store.migrate`                                    | (none)                                                                                                                                     |
| Memory Protocol                        | `DOCS.md#memory-protocol-full-text` | (none; prose contract)                                                       | `skills/memory-protocol/SKILL.md`; `memoryProtocolMarkdown` embedded in `internal/setup`; `plugin/*/skills/memory/SKILL.md`                |
| Setup instructions and per-agent paths | docs/AGENT-SETUP.md                 | `internal/setup/agents.go` + `setup.go`                                      | README.md setup table                                                                                                                      |
| Plugin contracts                       | docs/PLUGINS.md                     | `plugin/*` assets, `internal/setup/plugins/`                                 | `docs/AGENT-SETUP.md` per-agent sections                                                                                                   |
| HTTP API and CLI                       | DOCS.md HTTP API / CLI sections     | `internal/server/server.go` (local routes); `internal/cloud/cloudserver/cloudserver.go` (cloud routes); `cmd/engram` | `docs/PLUGINS.md` conflicts table (subset)                                                                                                 |
| Package ownership boundaries           | docs/CODEBASE-GUIDE.md              | (none; prose contract)                                                       | (none)                                                                                                                                     |

Code and tests beat docs: `internal/mcp` owns agent-facing tool schemas, `internal/store` owns the durable schema, `internal/setup` owns install surfaces, and `plugin/*` translates host events without duplicating durable policy.

### Reading and updating the memory protocol

For readers, [Memory Protocol](#memory-protocol-full-text) is the canonical living agent-facing prose contract. The table above names related surfaces to check when that behavior changes; "MUST change together" means review for behavioral alignment, not copy identical text into every host.

For maintainers, distinguish these ownership paths:

- `internal/setup/setup.go` maintains `memoryProtocolMarkdown` independently. Setup uses that embedded text for installed agent instructions; it is not generated from DOCS.md. Compare behavior when editing either prose surface.
- `skills/memory-protocol/SKILL.md` is a manually maintained contributor skill. `plugin/claude-code/skills/memory/SKILL.md` and `plugin/codex/skills/memory/SKILL.md` are host-adapted, manually maintained skills. Consider their relevant instructions alongside the canonical prose rather than assuming byte identity or automatic sync.
- `plugin/opencode/engram.ts` contains OpenCode's agent instructions. Its verified generated copy is `internal/setup/plugins/opencode/engram.ts`: `go generate ./internal/setup/` copies source to embedded destination, and `TestEmbeddedOpenCodePluginMatchesSourceByteForByte` checks equality. This generation direction applies to the OpenCode plugin copy, not the other prose and skill surfaces above.

### Documentation surface catalog

This catalog covers the tracked Markdown documentation surfaces. **Owner `GP`** means CODEOWNERS review routing to `@Gentleman-Programming`, not an individual author or content owner. **Canonical** identifies a contract named in the matrix above; **guide** explains or operates alongside contracts; **instruction** directs agents; **policy/template** governs contribution or reuse. **Living** means maintained against current behavior, not a guarantee that every described optional feature is enabled. Beta material describes experimental paths, not universally shipped behavior.

| Surface | Audience | Authority | Status | Owner |
| --- | --- | --- | --- | --- |
| [README.md](README.md) | New users | Guide: overview | Living | GP |
| [DOCS.md](DOCS.md) | Users, maintainers | Canonical: technical contracts above | Living | GP |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Contributors | Policy: contribution workflow | Living | GP |
| [SECURITY.md](SECURITY.md) | Security reporters | Policy: disclosure | Living | GP |
| [TRADEMARKS.md](TRADEMARKS.md) | Reusers | Policy: marks | Living | GP |
| [AGENTS.md](AGENTS.md) | Repository agents | Instruction: skill index | Living | GP |
| [CHANGELOG.md](CHANGELOG.md) | Upgraders | Guide: release record | Historical | GP |
| [.github/PULL_REQUEST_TEMPLATE.md](.github/PULL_REQUEST_TEMPLATE.md) | Contributors | Template: PR review | Living | GP |
| [docs/AGENT-CONTRACT.md](docs/AGENT-CONTRACT.md) | Maintainers | Canonical: MCP agent-contract foundation | Living | GP |
| [docs/AGENT-SETUP.md](docs/AGENT-SETUP.md) | Agent users | Canonical: setup paths | Living | GP |
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | Maintainers | Guide: architecture | Living | GP |
| [docs/BETA_TESTING.md](docs/BETA_TESTING.md) | Beta testers | Guide: testing | Historical | GP |
| [docs/CODEBASE-GUIDE.md](docs/CODEBASE-GUIDE.md) | Contributors | Canonical: package boundaries | Living | GP |
| [docs/COMPARISON.md](docs/COMPARISON.md) | Evaluators | Guide: comparison | Living | GP |
| [docs/DOCTOR.md](docs/DOCTOR.md) | Operators | Guide: diagnostics | Living | GP |
| [docs/ENGRAM-CLOUD-BRANDING.md](docs/ENGRAM-CLOUD-BRANDING.md) | Cloud readers | Guide: moved-page pointer | Compatibility redirect | GP |
| [docs/ENGRAM-CLOUD.md](docs/ENGRAM-CLOUD.md) | Cloud readers | Guide: moved-page pointer | Compatibility redirect | GP |
| [docs/INSTALLATION.md](docs/INSTALLATION.md) | Installers | Guide: installation | Living | GP |
| [docs/PLUGINS.md](docs/PLUGINS.md) | Plugin users | Canonical: plugin contracts | Living | GP |
| [docs/PROJECT-ALIASES.md](docs/PROJECT-ALIASES.md) | Local operators | Canonical: local alias CLI and preview | Living | GP |
| [docs/CLOUD-INBOX-STATE.md](docs/CLOUD-INBOX-STATE.md) | Local operators | Canonical: inbox state and retention boundaries | Living | GP |
| [docs/RELEASE-POLICY.md](docs/RELEASE-POLICY.md) | Maintainers | Policy: releases | Living | GP |
| [docs/SELF-TESTING.md](docs/SELF-TESTING.md) | Maintainers | Guide: self-tests | Living | GP |
| [docs/TEAM-USAGE.md](docs/TEAM-USAGE.md) | Teams | Guide: collaboration | Living | GP |
| [docs/beta/obsidian-brain.md](docs/beta/obsidian-brain.md) | Beta users | Guide: Obsidian export | Beta | GP |
| [docs/codebase/*.md](docs/codebase/) | Maintainers | Guide: codebase maps and operations | Living | GP |
| [docs/engram-cloud/README.md](docs/engram-cloud/README.md) | Cloud readers | Guide: cloud entry point | Living | GP |
| [docs/engram-cloud/branding.md](docs/engram-cloud/branding.md) | Cloud maintainers | Guide: branding | Living | GP |
| [docs/engram-cloud/production-checklist.md](docs/engram-cloud/production-checklist.md) | Cloud operators | Guide: production checks | Living | GP |
| [docs/engram-cloud/quickstart.md](docs/engram-cloud/quickstart.md) | Cloud users | Guide: quickstart | Living | GP |
| [docs/engram-cloud/troubleshooting.md](docs/engram-cloud/troubleshooting.md) | Cloud operators | Guide: troubleshooting | Living | GP |
| [docs/intended-usage.md](docs/intended-usage.md) | Users | Guide: intended use | Living | GP |
| [plugin/claude-code/skills/memory/SKILL.md](plugin/claude-code/skills/memory/SKILL.md) | Claude agents | Instruction: host-adapted memory skill | Living | GP |
| [plugin/codex/skills/memory/SKILL.md](plugin/codex/skills/memory/SKILL.md) | Codex agents | Instruction: host-adapted memory skill | Living | GP |
| [plugin/pi/README.md](plugin/pi/README.md) | Pi users | Guide: integration | Living | GP |
| [skills/catalog.md](skills/catalog.md) | Contributor agents | Instruction: skill index | Living | GP |
| [skills/*/SKILL.md](skills/) | Contributor agents | Instruction: domain skills | Living | GP |

The memory protocol's canonical prose is [Memory Protocol](#memory-protocol-full-text); `internal/setup/setup.go` independently maintains `memoryProtocolMarkdown` for installed generated instructions. Claude and Codex plugin skill files above are manually maintained. OpenCode's source `plugin/opencode/engram.ts` has a verified generated embedded copy at `internal/setup/plugins/opencode/engram.ts`; neither is a separate Markdown catalog entry. Historical OpenSpec/SDD changes are transient, non-shipped records, not evidence of current behavior.

---

## Database Schema

### Tables

The live schema is created and incrementally migrated by `Store.migrate` in [`internal/store/store.go`](internal/store/store.go); treat that migration as the source of authority when this summary and the database differ.

- **sessions** — `id` (TEXT PK), `project`, `ownership_mode`, `directory`, `started_at`, `ended_at`, `summary`, `runtime_lease_expires_at` (local-only runtime liveness; never synced or exported)
- **session_finalizations** — local-only retry journal: `session_id` (PK/FK, cascades on session deletion), `summary_id`, `summary_sync_id`. Written atomically by `Store.FinalizeSession`; never synced or exported. It distinguishes successful local retries from sessions ended separately, without inferring finalization from arbitrary observations.
- **observations** — `id` (INTEGER PK AUTOINCREMENT), `sync_id`, `session_id` (FK), `type`, `title`, `content`, `tool_name`, `project`, `scope`, `topic_key`, `normalized_hash`, `revision_count`, `duplicate_count`, `last_seen_at`, `pinned`, `review_after`, `expires_at`, `embedding`, `embedding_model`, `embedding_created_at`, `created_at`, `updated_at`, `deleted_at`
- **observations_fts** — FTS5 virtual table synced via triggers (`title`, `content`, `tool_name`, `type`, `project`, `topic_key`)
- **user_prompts** — `id` (INTEGER PK AUTOINCREMENT), `sync_id`, `session_id` (FK), `content`, `project`, `created_at`; **prompt_tombstones** records deleted prompt `sync_id`, `session_id`, `project`, and `deleted_at`
- **prompts_fts** — FTS5 virtual table synced via triggers (`content`, `project`)
- **sync_chunks** — `target_key` (TEXT), `chunk_id` (TEXT), `imported_at`; composite PK (`target_key`, `chunk_id`) for target-scoped chunk tracking
- **sync_state** — one row per `target_key`, with lifecycle, sequence, retry/backoff, lease, error, success, and update metadata; **sync_mutations** — ordered mutation queue with target, project, entity, operation, payload, source, acknowledgement, and disposition metadata
- **sync_delete_tombstones** — one row per deleted entity (PK `entity`, `entity_key`) with `session_id`, `project`, `deleted_at`, `hard_delete`, `active`, `last_mutation_seq`, and `last_remote_mutation_seq` metadata. `last_mutation_seq` retains the highest historical local delete-mutation sequence; backfill emits missing delete intent for active tombstones without a recorded default-target remote delete floor or a matching journaled local delete mutation greater than `last_mutation_seq` (including acknowledged deletes), without advancing that field. `last_remote_mutation_seq` records the default cloud target's remote delete floor. Pulled session and observation upserts first pass a tombstone guard: local sync compares a known payload generation with the hard-delete time, while cloud sync checks the applicable remote delete sequence floor. Without its own floor, an active tombstone blocks the default target; for non-default targets, it blocks only when no non-default target has a remote floor. Only permitted upserts can deactivate the tombstone.
- **Local soft-delete restoration** — local chunk upserts restore an existing soft-deleted observation only when `updated_at` (or legacy `created_at` when `updated_at` is blank) is parseable and strictly newer than its `deleted_at`. Older, equal, missing, or malformed generations preserve the deleted row while allowing chunk accounting to advance. An unparseable deletion time also preserves the row. Local observation updates and soft deletes retain fractional seconds so later edits within the same second remain distinguishable. Cloud replication continues to use remote sequence ordering.
- **sync_delete_tombstone_remote_floors** — per-non-default-cloud-target delete floors, keyed by (`target_key`, `entity`, `entity_key`), with `last_mutation_seq` storing the highest recorded remote delete sequence for that target and entity.
- **project_aliases** — local-only future-derivation mappings: `kind` (`key` or `cwd`), `alias_key`, `project`; composite primary key (`kind`, `alias_key`). Aliases are not exported, do not enroll projects, and do not transfer historical ownership.
- **sync_enrolled_projects** — enrolled project and enrollment timestamp; **cloud_upgrade_state** — per-project upgrade stage, repair class, snapshot, findings, actions, error, and update metadata
- **memory_relations** — stores conflict-surfacing verdicts from `mem_judge`; columns include `id` (INTEGER PK AUTOINCREMENT), `sync_id` (TEXT UNIQUE), `source_id`, `target_id`, `relation`, `judgment_status` (`pending` | `judged` | `orphaned` | `ignored`), provenance, supersession, and timestamp metadata. The SQLite table does not store a `project` column; project is carried in relation sync payloads and derived from joined observations for project-scoped listing. Syncs across machines via local chunks and via cloud autosync when the project is enrolled.
- **sync_apply_deferred** — holds pulled mutations that could not be applied locally due to a missing FK dependency (e.g. relation references an observation not yet present), including target, remote sequence, entity, operation, project, scope, retry, status, and error metadata. Rows with `apply_status='dead'` are excluded from ordinary replay. They include terminal discarded-mutation evidence and relations that exceeded the retry cap (5 attempts); cloud imports may rearm eligible retry-cap relations when their dependencies become available. `engram conflicts prune --apply` bounds the evidence eligible for pruning by age and per-scope count, preserving potentially recoverable retry-cap relations.

### SQLite Configuration

- WAL mode for concurrent reads
- Busy timeout 5000ms
- Synchronous NORMAL
- Foreign keys ON

### Data-directory filesystem safety

Persistent SQLite WAL is unsafe on network filesystems. Engram rejects known NFS and SMB/CIFS data directories before it opens, migrates, or changes the database files. An unknown filesystem remains compatible, but is not a proof that the directory is local.

If startup reports a network filesystem, stop **all** Engram processes, then copy the complete `engram.db`, `engram.db-wal`, and `engram.db-shm` triplet together to local storage. Set `ENGRAM_DATA_DIR` to the absolute path of that local directory (relative paths are rejected), start Engram, and run `engram doctor`. Then run the integrity check for your shell:

```bash
# POSIX shell or Git Bash
sqlite3 "$ENGRAM_DATA_DIR/engram.db" "PRAGMA integrity_check;"
```

```powershell
# PowerShell
sqlite3 (Join-Path $env:ENGRAM_DATA_DIR 'engram.db') 'PRAGMA integrity_check;'
```

Engram does not auto-repair, quarantine, checkpoint, or fall back to rollback journaling for this condition.

---

## CLI Reference

The CLI groups local memory operations, project maintenance, conflict audit, and optional cloud replication. Use `engram help` for live usage; the inventory below points to the detailed [conflict](#conflict-audit-cli-admin) and [cloud](#cloud-cli-opt-in) references.

```text
engram setup [agent]          Install an available agent integration (see Agent Setup)
engram serve [port]           Start local HTTP API (default: 7437)
engram mcp                    Start stdio MCP server
engram tui                    Launch terminal UI
engram test [suite]            Run isolated self-tests [--quick] [--json]
engram init [name]             Initialize .engram/config.json [--force]
engram search <query>         Search memories [--project P|--all] [--match all|any]
engram save <title> <msg>     Save a memory [--project P]
engram delete <obs_id>        Delete an observation [--hard]
engram delete session <id>    Delete an empty session
engram delete prompt <id>     Delete a prompt permanently
engram delete project <name> [--hard]
                              Remove prompts; soft-delete observations by default; --hard deletes observations and only unreferenced sessions
engram timeline <obs_id>      Chronological context [--project P|--all]
engram context [project]      Recent context [--project P|--all] [--older-history]
engram stats                  Memory statistics [--project P|--all]
engram export [file]          Export memories to JSON [--project P|--all]
engram import <file>          Import memories from JSON
engram sync                   Export new memories to .engram/, excluding prompts [--all: every project]
engram sync --include-prompts  Intentionally include prompts in local Git export
engram sync --cloud --project <name>
                              Sync one project against the configured cloud endpoint
engram conflicts <sub>        Conflict audit: list, show, stats, scan, deferred, prune
engram doctor                 Read-only diagnostics [--json] [--project P] [--check CODE]
engram cloud <sub>            Optional cloud configuration, enrollment, upgrade, and server
engram projects list          List projects with observation/session/prompt counts
engram projects alias --help  Local future-only aliases; set/list/remove/resolve
engram projects alias set --key old-name --project team-app
engram projects alias list
engram projects alias resolve --designation old-name
engram projects alias remove --key old-name
engram projects merge --from acmeapi --to acme-api --dry-run
engram projects merge --from acmeapi --to acme-api --apply
engram projects consolidate [--all] [--dry-run]
                              Merge similar names interactively; --all --dry-run previews without prompts
engram projects prune         Prune projects with zero observations [--dry-run] [--paths-only]
engram projects rescue-ownership --project <name> [--session <id>] [--observation <id>] [--prompt <id>]
                              Repair legacy local ownership without a server token
engram obsidian-export        Export memories to Obsidian (beta; --all for every project)
engram version                Show version (aliases: --version, -v)
engram version --verbose      Also show the executable path and how to update it
```

`version`, `--version`, and `-v` all accept `--verbose` as their only argument. Repeating it or combining it with other arguments prints usage to stderr and exits with status 2.

If you have multiple copies, compare the path from `engram version --verbose` with the one your app or service uses. Choose the instructions for the method that installed that copy: Desktop, Homebrew, manual download, or Go. The command doesn't detect the installer or perform an update. A running server may still use an older version; see [After upgrading](docs/INSTALLATION.md#after-upgrading).

For `setup [agent]`, see [Agent Setup](docs/AGENT-SETUP.md) for supported integrations rather than treating a fixed agent list as exhaustive. `--all` deliberately selects every project for applicable reads and local sync export (cloud sync still requires a single project); do not combine it with an explicit project. `engram context [project]` accepts the positional project as an alternative to `--project`. `projects prune --paths-only` limits candidates to names containing `/` or `\`.

Cloud commands include `cloud status`, `cloud config --server <url>`, `cloud enroll <project>`, `cloud unenroll <project>`, and `cloud serve`. For upgrades, use `cloud upgrade <doctor|repair|bootstrap|remirror|status|rollback> --project <name>`; `remirror` rebuilds cloud state from authoritative local data. Server-side repair uses `cloud repair materialize-mutations --project <project> (--dry-run|--apply)`. Managed-admin setup uses `cloud bootstrap admin --username <name> [--email <email>] [--grant-project <project>]... [--issue-token [name]]`; stranded-admin token recovery uses `cloud bootstrap recover-token [--name <name>] [--revoke-existing]`. See [Cloud CLI](#cloud-cli-opt-in) and [managed-user bootstrap](#managed-users-tokens-and-cli-bootstrap) for constraints and detailed syntax.

---

## HTTP API Endpoints

### Local caller trust and ownership policy

The local store supports one user with trusted local clients and processes. It does not promise isolation between mutually untrusted clients or projects. Loopback TCP alone does not authenticate callers; the optional Unix socket is a transport choice, not a project permission model.

Keep these boundaries separate:

| Boundary | Supported authority |
| --- | --- |
| Standalone local HTTP | `ENGRAM_HTTP_TOKEN` provides selective instance-level authentication on wrapped routes, not project authorization. In particular, observation DELETE requires a matching Bearer credential when configured; observation PATCH is not gated by that selective wrapper, even when the token is configured. Other handler validation still applies. |
| Session-owned local HTTP | The private child-lifetime token configured by `SetSessionOwnedToken` authenticates the entire handler, including PATCH and health. This is separate from standalone selective-token protection. |
| Native MCP | Tool profiles select registered capabilities: `mem_update` is in `agent`, `mem_delete` is in `admin`, and legacy `all` retains both. Profiles are not per-project grants, and hiding tools is not a security boundary. |
| Cloud | Authenticated principals and server-enforced project grants or legacy allowlists belong to the separate cloud server boundary. They do not establish local tenant isolation. |

For HTTP observation PATCH/DELETE and native MCP `mem_update`/`mem_delete`, caller-supplied `expected_project` is an ownership-consistency assertion, not authentication or a permission grant. It is normalized and checked atomically against the stored owner. Do not manufacture a missing assertion by reading the target record. Neither cwd, the MCP process project, nor a model-authored owner assertion establishes an authenticated project identity.

Deliberate cross-project maintenance by observation ID remains supported with a matching normalized owner, including administrative MCP deletion. Changing cwd must not silently redefine ownership or introduce a new permission rule. Personal/global scope does not bypass owner checks.

Representative observation-mutation outcomes:

- Missing, blank, or invalid owner assertions are rejected (HTTP `400`).
- A normalized owner mismatch is rejected (HTTP `409` or MCP tool error) without an owner-mismatched mutation.
- A matching owner can permit MCP update/delete even with an unrelated or ambiguous process project; it does not bypass other operation validation.
- Standalone DELETE with a configured token rejects missing/wrong credentials with `401` before mutation; correct credentials still require the owner assertion.
- Session-owned HTTP rejects missing/wrong private credentials at the outer boundary, including for PATCH and health.

These examples do not imply identical HTTP/MCP responses or universal rollback after every possible failure. Each operation retains its existing validation, lookup, ownership, and post-mutation failure precedence.

Broader standalone HTTP authentication requires a separately scoped hardening change with an affected-route/client inventory, compatibility and migration plan, and explicit error-precedence rules. Regression coverage must preserve owner-rejection side effects, deliberate cross-project maintenance, standalone versus session-owned authentication boundaries, and profile compatibility unless a change is explicitly approved. This policy does not introduce RBAC or project identities.

Policy decision: [#1580](https://github.com/Gentleman-Programming/engram/issues/1580#issuecomment-6325244866).

### Explicit project selection inside HOME repositories

When HOME itself is a Git repository, capture from an untracked descendant requires an explicit project designation. This includes new dotfiles folders: folder names alone are not project intent. HOME itself, subfolders containing Git-index-tracked files, nested independent repositories, and ordinary non-HOME monorepos retain normal detection.

Selection retains request project → process override (`engram mcp --project`, then `ENGRAM_PROJECT`) → applicable `.engram/config.json` → cwd detection precedence. Existing config inheritance and session-bound authority are unchanged; operations that require known explicit projects still require them.

- CLI: use `engram save <title> <content> --project <name>`, `ENGRAM_PROJECT`, or `.engram/config.json` containing `{"project_name":"<name>"}`. Rejection happens before SQLite is opened or a Git binding is created.
- MCP: implicit capture, session start/end, and project-context negotiation require designation. Capture errors use `error_code:"explicit_project_required"` with English guidance, not ambiguity-recovery tokens. `mem_current_project` remains informational, returning an empty project and an actionable `error_hint`; do not promote an unsafe HOME label into an explicit request. Use process/config designation or a supported explicit project argument. Existing session-authoritative captures remain supported.
- HTTP: both `GET /project/current` and human-input `POST /prompts/capture-decision` return `409` with `code:"explicit_project_required"` and `error:"project resolution failed: explicit project required: use --project, ENGRAM_PROJECT, or .engram/config.json project_name"`. Configure the server process or an applicable project config before retrying; skipped non-human input still returns `decision:"skip"`. Explicit/session-bound capture endpoints retain their existing authority contracts.

Rejected captures preserve stored records, counters and journal entries, and do not initialize a mistaken HOME binding. Ordinary reads/listing and stored-record-ID reads are unchanged. This policy does not migrate memories, rename private bindings, or rebind sessions.

### Project-scoped read migration

Project-aware reads resolve an omitted project to the canonical current project: explicit `project`, then `ENGRAM_PROJECT`, then cwd detection. To read across every project, pass `all_projects=true`; do not combine it with `project`. CLI counterparts use `--all`. This intentionally replaces formerly implicit-global behavior for recent lists, review, prompts, export, stats, and conflict inspection. `GET /sync/status` resolves and validates one current or explicit project but rejects `all_projects=true` because its provider cannot aggregate project status.

Engram exposes two different runtimes. Keep routes split by runtime:

- **Local runtime (`engram serve`, JSON on `127.0.0.1:7437` by default, or a POSIX Unix socket when selected)**
  - `GET /health` (local service health)
  - includes memory CRUD/search/context endpoints documented below
  - includes `GET /sync/status` (local node sync status)
- **Cloud runtime (`engram cloud serve`)**
  - `GET /health` (cloud service health)
  - `GET /sync/pull`, `GET /sync/pull/{chunkID}`, `POST /sync/push`, `POST /sync/mutations/push`, `GET /sync/mutations/pull` (cloud sync transport)
  - `POST /sync/session-authorities` registers a session explicitly with JSON `session_id` and owner `project`.
    Managed principals need a project grant; legacy authenticated tokens use the configured allowlist.
    Grant normalization does not change the stored owner: a grant for `alpha-foo` can authorize `alpha/foo`, whose owner remains `alpha/foo`.
    In insecure no-auth mode registration returns 401 without writing; oversized JSON returns 413.
    Chunks and imported sessions never bootstrap registration: an imported/offline session needs deliberate reauthorization.
    Matching owner replay returns 200; conflicting owner returns 409. Registration alone does not authorize prompt claims or deletes.
  - `POST /sync/prompt-pair-claims` requires a bearer token and JSON `session_id`, `source_inbox_id`, `sync_id`, `owner_project`, and `project` (prompt storage project).
    `owner_project` is an authorization selector, **not** authority: the server checks grants/legacy allowlist for both projects before looking up the independently registered session, then requires its stored owner to match the selector. Grant aliases do not rewrite stored project identity.
    Missing registration, owner mismatch, and authority disappearance during claim all return the same generic 404 JSON body with `error_code: session_authority_unavailable`; an absent old-server route returns a 404 without that code. Matching claim replay returns 200, competing pair binding 409. Invalid JSON/unknown fields return 400, oversized bodies 413, and insecure no-auth mode 401.
    `MutationTransport.RegisterSessionAuthority` and `ClaimPromptPair` can POST these JSON requests over the configured transport; non-200 responses are errors, with an absent old-server route classified as `server_unsupported`. Autosync does not invoke these methods yet. Clients must explicitly register the session under its owner and claim the pair under dual authorization before relying on remote pair provenance. Delete enforcement and the client handshake/pending retry path are not implemented yet; this route alone does not make unverified deletes safe.
  - `GET /dashboard/*` HTML routes (browser dashboard)

Dashboard route tree (`engram cloud serve`):

- Public
  - `GET /dashboard/health` — dashboard subsystem health
  - `GET /dashboard/login` — login surface (authenticated mode), redirects to `/dashboard/` when already authenticated
  - `POST /dashboard/login` — login submit (authenticated mode), redirect-only no-op in insecure mode
  - `POST /dashboard/logout` — clear session cookie and redirect to login
  - `GET /dashboard/static/*` — embedded CSS/JS assets
- Protected (requires dashboard session in authenticated mode; open in insecure mode)
  - `GET /dashboard` and `GET /dashboard/` — dashboard overview
  - `GET /dashboard/stats`
  - `GET /dashboard/activity`
  - `GET /dashboard/browser`
  - `GET /dashboard/browser/observations` (`HX-Request: true` returns fragment; plain GET returns full page)
  - `GET /dashboard/browser/sessions` (`HX-Request: true` returns fragment; plain GET returns full page)
  - `GET /dashboard/browser/sessions/{sessionID}`
  - `GET /dashboard/browser/prompts` (`HX-Request: true` returns fragment; plain GET returns full page)
  - `GET /dashboard/projects`
  - `GET /dashboard/projects/list` — HTMX partial; paginated project list with "Paused" badges
  - `GET /dashboard/projects/{project}`
  - `GET /dashboard/projects/{name}/observations` — HTMX partial for project detail
  - `GET /dashboard/projects/{name}/sessions` — HTMX partial for project detail
  - `GET /dashboard/projects/{name}/prompts` — HTMX partial for project detail
  - `GET /dashboard/contributors`
  - `GET /dashboard/contributors/list` — HTMX partial; paginated contributor list
  - `GET /dashboard/contributors/{contributor}`
  - `GET /dashboard/admin` (also requires admin token/session)
  - `GET /dashboard/admin/projects`
  - `GET /dashboard/admin/users` (admin-gated)
  - `GET /dashboard/admin/users/list` (admin-gated; HTMX partial)
  - `GET /dashboard/admin/users/{principalID}` (admin-gated; managed-user detail)
  - `POST /dashboard/admin/users` — create managed user
  - `POST /dashboard/admin/users/{principalID}/enable` — enable managed user
  - `POST /dashboard/admin/users/{principalID}/disable` — disable managed user
  - `POST /dashboard/admin/users/{principalID}/tokens` — create managed token
  - `POST /dashboard/admin/tokens/{tokenID}/revoke` — revoke managed token
  - `POST /dashboard/admin/users/{principalID}/grants` — create project grant
  - `POST /dashboard/admin/users/{principalID}/grants/{project}/revoke` — revoke project grant
  - Managed-user detail and form routes use the dashboard session, unlike the JSON `/admin/*` API. Viewing detail allows dashboard admin sessions; mutations require managed-admin permission. Successful form mutations redirect (303, or `HX-Redirect` for HTMX), except token creation, which renders the show-once token directly without redirecting.
  - `GET /dashboard/admin/health` (admin-gated)
  - `POST /dashboard/admin/projects/{name}/sync` (admin-gated; toggle sync enabled/disabled)
  - `GET /dashboard/admin/projects/{name}/sync/form` (admin-gated; HTMX partial)
  - `GET /dashboard/admin/audit-log` (admin-gated)
  - `GET /dashboard/admin/audit-log/list` (admin-gated; HTMX partial)
  - `GET /dashboard/sessions/{project}/{sessionID}` — session detail with observations + prompts sub-lists
  - `GET /dashboard/observations/{project}/{sessionID}/{syncID}` — observation detail
  - `GET /dashboard/prompts/{project}/{sessionID}/{syncID}` — prompt detail

Dashboard bootstrap/recovery (separate from Public and Protected routes):

- `GET /dashboard/bootstrap` — show the first managed-admin creation form.
- `POST /dashboard/bootstrap` — create the first managed admin; rejects creation when an active admin already exists.

Both routes require legacy dashboard recovery access. In authenticated mode, this means a valid dashboard session for the configured legacy `ENGRAM_CLOUD_ADMIN` principal; managed admins and members cannot use these routes. In insecure mode, bypassing the dashboard session check does not supply a `LegacyEnvAdmin` principal, so the bootstrap handlers are not generally open.

Engram is local-first: local SQLite is authoritative; cloud features are optional replication/shared access and enrollment controls.

### Mutation materialization attribution

For an accepted `POST /sync/mutations/push`, each future materialized cloud chunk records the authenticated server principal's display name. If it is blank, the server uses the principal ID, then `unknown`. The mutation-envelope `created_by` value cannot control accepted chunk attribution. This is distinct from explicit `POST /sync/push`, which preserves its chunk `created_by` metadata. Existing cloud rows are not repaired or rewritten by this behavior.

### Health

- Local runtime (`engram serve`): A foreground server on a fixed loopback TCP port answers `503` with `{"status":"starting","service":"engram"}` on its application routes during initialization. That response indicates a listener without a confirmed store identity or usable memory API. Current Pi local auto-start waits within its existing startup budget and checks the ready instance identity before sending memory requests. Once initialized, `GET /health` checks readability of the core sessions, observations and prompts tables with one bounded read on a dedicated read-only connection that uses the same store generation fence. It does not calculate statistics or perform a full integrity or writeability audit. On success it returns `200` with `{"status":"ok","service":"engram","version":"<release version>","instance_id":"<store instance ID>","capabilities":{"isolated_session_registration":true,"root_session_resume":true,"runtime_session_resolution":true,"runtime_session_conditional_end":true}}`; a failed store returns `500` with `{"error":"health check failed"}` instead of reporting healthy.

The Claude native PreToolUse gate omits a rewrite when the caller already supplies the exact confirmed effective session ID; confirmation remains mandatory. Startup/resume and compaction context provide that confirmed effective ID when available, in slim and full modes, including live continuations of ended host roots. The hint grants no permission and may become stale; the guard still corrects or denies changed bindings. `mem_review` list needs no session confirmation, while mutating review calls keep confirmation without injecting an unused session field. Required binding changes can still be denied by interactive auto mode. `engram setup claude-code --allow-memory-writes` explicitly authorizes a fixed memory tool set for both MCP prefixes without an interactive prompt, while preserving session confirmation. This bypasses prompts and auto-mode classification for those tools; delete and project-merge permissions are not added. Without the flag, defaults remain unchanged. See [the permission scope and integration limitation](docs/PLUGINS.md#how-it-works).

The Claude native PreToolUse gate verifies the local `/health` instance ID against its configured data directory before sending session or cwd data. Directory resolution uses the same home fallback as `engram serve`. An unrelated, unidentified, redirected, or unhealthy local listener denies the write with an identity error. If a healthy Engram listener reports a release that differs from the CLI, the identity denial shows both releases and asks the operator to verify the listener and restart the intended server manually. Explicit `ENGRAM_URL` selects an intentional remote endpoint and retains its existing connection contract. Local instance comparison prevents accidental cross-store routing; it does not authenticate a malicious server. Windows connection-refused recovery remains bounded by the hook confirmation deadline.
- When a local HTTP request observes permanent database generation invalidation, its existing error response is preserved. After the handler returns, `engram serve` logs one restart diagnostic, stops autosync, drains HTTP requests for up to five seconds (then force-closes remaining connections), releases its listener, and exits nonzero after cleanup. Ordinary transient health failures remain generic `500` responses and do not stop the server. Detection is request-triggered, not a background watchdog; the database is not reopened automatically.
- Cloud runtime (`engram cloud serve`): `GET /health` returns `503 Service Unavailable` while startup work is underway. When ready it returns `200` with `{"status": "ok", "service": "engram-cloud"}`.

### Sessions

- `POST /sessions` — Create or renew a runtime session. Body: `{id, project, directory?, ownership_mode?, resume?, isolated?}`
  - `directory` is optional. Ordinary registration normalizes directories to the runtime worktree root, including omitted or blank input resolving to server cwd. Renewal keeps the first nonblank stored directory.
  - `isolated: true` requires `ownership_mode: "project_owned"` and an omitted or blank directory (otherwise `400`). It stores an empty directory and atomically rejects, on either the requested root or the selected continuation, a persisted nonblank directory or a persisted `shared` ownership mode (including a `shared` row with a blank directory, such as one imported from Cloud) with `409 code: "session_isolation_conflict"` before lease renewal, ownership repair, or sync mutations. Existing runtime-bound or shared rows are never silently cleared or converted. Ordinary non-isolated registration of `shared` sessions is unchanged. This contract is advertised by `GET /health` as `capabilities.isolated_session_registration: true`; clients must require that exact capability before sending isolated registrations, because older servers may ignore the flag.
  - `ownership_mode` accepts `shared` or `project_owned`; when omitted it defaults to `shared`.
  - A successful create or renewal writes a local 30-minute `runtime_lease_expires_at` without changing the persisted session identity. Leases are local liveness evidence only: they are neither synced nor exported.
  - A `project_owned` registration cannot reuse a session with a nonblank persisted project different from its requested project. It returns `409` with `{error, code:"session_project_conflict", session_id, owner_project, requested_project}` and does not mutate the session or local sync journal. Same-project registration remains idempotent; omitted or `shared` registration retains compatibility for shared sessions.
  - `registration_project_source` is optional diagnostic evidence from a local hook's canonical project lookup. Accepted values are `config`, `git_remote`, `git_root`, `git_child`, `dir_basename`, and `process_override`. The server records it only on initial root creation when no `project_provenance` was supplied. Missing, unrecognized, or malformed hints are ignored. The hint cannot select a project, authorize enrollment, or supply the origin of a continuation.
  - `resume` is an optional boolean, default `false`. Without it, an ended session returns `409` with `code: "session_already_ended"`; ended rows are never reopened. `POST /sessions/{id}/end` remains the endpoint that sets `ended_at`.
  - With `resume: true`, a new or live root keeps its ID. For an ended root, the store atomically renews the lowest numeric live `<id>:resume:N` continuation, or creates the next ordinal after the maximum existing numeric suffix (starting at 2, no cap). Non-numeric suffixes and other roots are ignored. The selected continuation follows normal ownership and lease rules; conflicts return `409 session_project_conflict` without advancing further. Concurrent callers converge on one live continuation.
  - A newly created continuation of a non-isolated ended root with a complete persisted binding inherits that root's project, directory, and ownership mode, after validating the caller's requested project/mode. `shared` roots retain cross-project registration permissions; `project_owned` roots still reject foreign-project requests. Existing continuations are not rewritten or skipped, and incomplete legacy or directory-less isolated registrations retain their existing behavior. Runtime resolve/end still require the root and continuation to match the supplied scope.
  - Success remains `201` with `{id, status:"created"}`. A continuation response also includes `resumed_from: <root id>` and returns the effective ID in `id`. Use that acknowledged ID for subsequent session-bound operations. MCP session registration does not opt into resume mode.
  - An invalid non-empty `ownership_mode` returns `400` and does not create a session.
  - Session IDs are opaque non-blank strings. The Pi adapter derives cross-project satellite IDs as `<runtimeID>@<project>` (registered `project_owned` with `resume: true`, `isolated: true`, and no directory). Capability preflight protects against old servers without a guessed version floor. Newly created satellites are never implicit directory-matched runtime candidates; Pi's explicit `cwd` only resolves the target project. This ensures an explicitly targeted write to another project never re-registers the runtime session under a second owner. These sessions replicate for enrolled projects, including later enrollment and missing-journal repair; lease renewal alone does not enqueue a new mutation. Incomplete shared sessions still wait for a directory. See [plugin/pi/README.md](plugin/pi/README.md#cross-project-saves).
- `POST /sessions/{id}/end` — End session. Body: `{summary}`
- `POST /runtime-sessions/resolve` — Read the existing live identity for a runtime root. Body: `{id, project, directory, ownership_mode?}`; default ownership is `shared`.
- `POST /runtime-sessions/end` — Atomically resolve and end that live identity without registration. Same body, plus optional `summary` and `expected_effective_id`.
  - When health advertises `runtime_session_conditional_end`, clients can send the previously confirmed effective session ID as `expected_effective_id`. The supplied field must occur once and contain a nonblank string. If the current effective ID differs, the server returns `409` before writing. Omitting the field uses the default runtime-end behavior.
  - Claude's SessionEnd hook uses this check when closing a continuation on a server that advertises it. The hook submits one close for the continuation it resolved. If another continuation has replaced it, the server rejects the close. If the hook cannot verify the identity, it stops before submitting the close.
  - Both return `200` with `{id, status}` (`resolved` or `ended`) and `resumed_from` when the effective ID differs from the root.
  - Both validate root and selected identity using existing project-sharing policy, exact ownership mode and canonical worktree. Shared sessions permit cross-project use without changing ownership; foreign project-owned contexts reject. Blank stored directories or incompatible scopes return `409`; no live identity returns `404`. Malformed/unknown/trailing input returns `400`.
  - Neither operation creates, repairs, advances or reopens sessions. Generic exact-ID ending remains unchanged.
- Session-owned Core exposes private owner routes under `/internal/managed-runtime/` for a supervisor with its own Store.
  On Linux, a supervisor can supply an IPv4 TCP listener, including Multipath TCP, bound to `127.0.0.1` via descriptor 3 and set `ENGRAM_OWNED_LISTENER_FD=3`. The absolute Store path must lead to an existing private directory through trusted directories owned by root or the current user. Parent directories allow shared writes only with the sticky bit. The Core takes a lease before opening the Store, then reports the inherited endpoint and `exclusive_store: true` in its readiness record. An inherited-mode replacement waits for a predecessor that holds this lease to exit before reopening the same Store. Older Core versions and ordinary Store clients access the Store outside this lease protocol.
  `GET /internal/managed-runtime/scopes` takes no arguments. It returns a `scopes` array ordered by root, with only the most recent generation of each root included if its managed binding remains open. A session ended externally can still have an open binding for retirement. An empty inventory returns `{"scopes":[]}`. The request uses the owner bearer and reads the existing catalog without creating it.
  Each scope has `root`, `effective_id`, `project`, `directory` and `ownership_mode`. Pass that scope to the managed POST routes.
  On Linux, `POST /internal/managed-runtime/attach` requires `host` and `resume`. When `effective_id` is omitted, Core selects the effective session and records host admission in the same transaction. A managed admission to a new continuation waits until every host bound to an earlier effective ID of the same root has retired. While any remains, admission returns `409` with `managed_runtime_hosts_remain`.
  On Linux, `POST /internal/managed-runtime/admit` also accepts `host` with `pid` and `start`. The Core verifies the live identity in its own PID namespace and returns a generation. Recovery uses `POST /internal/managed-runtime/hosts` to read the durable cohort and current generation.
  The supervisor submits the recorded host object and generation to `POST /internal/managed-runtime/retire`. Core verifies exit in the same boot and PID namespace before retiring the record. A live or unverified host continues to fence closure. A verified exited host can retire after its exact session ends outside the managed lifecycle. For an ended binding superseded by a different effective ID, the owner can send `for_retirement: true` to `/internal/managed-runtime/hosts` to select that binding's latest open generation. Ordinary host lookup still selects the current generation. The same host identity and exit checks apply to retirement. Save, recovery and managed close still require the current generation.
  Write intent takes the current generation and a fresh `operation_id` before dispatch. `POST /internal/managed-runtime/save` takes that generation and `operation_id` at the top level. Omit `operation_id`, `session_id`, and `project` from its `observation` object. Write intent accepts the same optional observation. With an observation, Core validates it and stages the redacted payload for recovery with the ordinary content limit applied. Changing the prepared payload under the same operation ID returns a conflict. Both observation requests use the ordinary content limit. Other control requests remain limited to 8 KiB of encoded JSON. The save, its intent confirmation, and removal of the staged payload commit together.
  `POST /internal/managed-runtime/recover-writes` takes the scope and current generation. It applies an ordered batch of staged observations, returning the number newly recovered and whether another batch is available. Recovery uses the bytes prepared at admission, including across a content-limit change. Confirm a recovered operation with the save-result lookup. Recovery on a verified already-ended scope returns `409` with `managed_runtime_scope_ended` and preserves staged writes. A managed close of that scope reports the same conflict after all hosts are retired. An older intent without a payload requires an explicit save with the same ID and keeps later writes for that session pending.
  A rejected save leaves its intent pending. An intent recorded without an observation can accept an explicitly corrected payload under the same ID. After an ambiguous result, retry the original observation with the same ID and content limit. A staged intent rejects retries that prepare different bytes and remains pending. Close takes the current generation after retirement of all recorded hosts.
  `POST /internal/managed-runtime/update` accepts `scope`, the recorded `host`, an `operation_id`, and `update` with `id`, `expected_project` and `changes`. Its JSON limit is 1 MiB plus 64 KiB for the envelope. The owner can edit an observation in the current attachment's project after earlier saves in the binding resolve. The edit and its receipt commit together. Retrying the same operation and edit from the current attachment returns the recorded truncation metadata and `replayed: true`, including after a content-limit change. An operation ID used by an edit or a save is reserved for that operation.
  An outstanding host returns `409` with `managed_runtime_hosts_remain`. An unresolved write returns `409` with `managed_runtime_write_unresolved`. A successful close returns the existing result on a retry with the same scoped generation.
  The supervisor owns the bearer and controls participation and write dispatch. Ordinary hooks continue to use their existing endpoints. Scoped `/runtime-sessions/end` returns `409` for a session with an open managed generation. The explicit exact-ID end retains its existing operator semantics.
- `GET /sessions/recent` — Recent sessions. Query: `?project=X&all_projects=true&limit=N`
  - No-result responses return `200` with `[]` (never `null`)
- `GET /sessions/{id}` — Get single session by ID
- `DELETE /sessions/{id}` — Delete session
  - `200` when deleted
  - `404` when session does not exist
  - `409` when session still has observations (delete/migrate observations first)
  - For cloud-enrolled projects: returns `200` and additionally enqueues a `session/delete` mutation that propagates the deletion to cloud replicas

### Observations

- `POST /observations` — Add observation. Body: `{session_id, type, title, content, tool_name?, project?, scope?, topic_key?, operation_id?, capture_prompt?, current_prompt?}`
  - `capture_prompt` is an optional boolean (default `true`); after a successful observation save, `current_prompt` (optional string) is best-effort saved for the same session/project using exact stored-content dedupe. `false` skips this attempt. Missing prompt context or a capture error does not fail the observation save. No current prompt is inferred from persisted history and no observation-ID link is created.
  - `400` when `title` or `content` is missing, empty, or whitespace-only. The observation-create paths (`engram save`, `mem_save`, `POST /observations`) enforce the same title rule because cloud sync rejects observation upserts without a title, and one rejected mutation blocks every later mutation for the project
  - Omit `operation_id` to retain legacy save behavior. With one, an exact replay returns the original `201` result without another observation or sync mutation; a changed payload returns `409`, and a deleted result returns `410`.
  - Use a stable client-generated `operation_id` for one logical save and preserve the original request while recovering an uncertain acknowledgement.
  - Replay identity is the Store's normalized request fingerprint, including the requested project before session ownership resolution; a later ownership change does not change an exact replay result.
  - The local operation ledger retains receipts indefinitely. Sync, logical export, and logical import do not carry those receipts to another database history.
  - Unknown fingerprint versions fail closed with `410`; clients MUST NOT replace an expired or uncertain operation ID with a new save automatically.
  - An absent lookup result is intentionally not evidence that an operation never committed or cannot commit later; the ledger has no pending state.
  - A soft-deleted observation retains its ledger binding but has no lookup result. Its exact replay returns `410`; a changed payload returns `409`.
  - A hard delete retains a ledger tombstone with the same exact-replay and changed-payload responses as a soft deletion.
  - Exact keyed replays do not repeat prompt capture or write notification side effects. The first keyed save and every unkeyed save retain those behaviors.
- `GET /observations/save-result?operation_id=ID` — Read the committed `{id, status:"committed"}` result for a replay-safe save.
  - Missing `operation_id` returns `400`; a never-recorded operation returns `404` with `{error:"no committed result found for operation_id", code:"observation_save_result_not_found"}`. A soft-deleted or hard-deleted operation returns `410`.
  - Only this typed `404` for a never-recorded operation authorizes the documented exact replay. A `410`, generic legacy `400`, or untyped `404` is not proof that a keyed save can be replayed safely.
- `GET /observations` — Recent observations compatibility endpoint. Query: `?project=X&all_projects=true&scope=project|personal|global&limit=N&sort=created_at:desc`
- `GET /observations/recent` — Recent observations. Query: `?project=X&all_projects=true&scope=project|personal|global&limit=N`
  - No-result responses from both observation collection endpoints return `200` with `[]` (never `null`)
- `GET /observations/{id}` — Get single observation by ID, without project filtering.
  - Omitted or false `include_history` preserves the existing observation response and ignores `history_cursor`, even if the cursor is invalid.
  - `?include_history=true` returns the same current observation fields plus `history` (always an array of `{version,title,content,created_at}`) and truthful total `version_count`. History is bounded to 50 prior snapshots per page, latest page first and oldest-first within each page. Empty history returns `history:[]` and `version_count:0`.
  - When older snapshots remain, `history_truncated:true`, `history_from_version` (oldest shown version), and `history_cursor` are emitted. Submit the emitted cursor with `include_history=true` to retrieve strictly older versions; all three continuation keys are absent on terminal pages.
  - Example: `GET /observations/42?include_history=true` with 123 prior snapshots shows versions 74–123 and cursor 74. `GET /observations/42?include_history=true&history_cursor=74` shows versions 24–73 and cursor 24; cursor 24 then returns versions 1–23 without continuation keys.
  - Cursors follow MCP JSON-number semantics: non-negative integers represented as float64 strictly below 2^63; integral decimal/scientific encodings such as `74.0` and `7.4e1` are accepted. An explicitly empty, nonnumeric, fractional, negative, or out-of-range cursor returns `400` with `error:"history_cursor must be a non-negative integer"`. ID validation (`400`) and missing-observation lookup (`404`) precede cursor validation; rejected reads do not mutate observations or history.
- `PATCH /observations/{id}?expected_project=X` — Update fields. Body: `{title?, content?, find?, replace?, type?, project?, scope?, topic_key?}`
  - `find` and `replace` must be supplied together and cannot be combined with `content`. They perform a literal, case-sensitive, global replacement inside the existing observation; empty `find`, no match, or normalized-identical output leaves content unchanged.
  - Each replacement input and the transformed result are bounded by the configured observation content limit. `400` is returned for invalid pairs, content conflicts, bounds failures, or title/content validation failures; missing observations return `404`.
- `PUT /observations/{id}/pin` — Pin an observation on this device. Returns `{id, pinned: true}`.
- `DELETE /observations/{id}/pin` — Unpin an observation on this device. Returns `{id, pinned: false}`.
  - Both pin routes are idempotent, return `400` for an invalid ID, and return `404` when the observation does not exist
  - Pin state is local-only for sync: these routes do not change `updated_at` or enqueue sync work. Direct backups preserve pin state, but shared sync payloads continue to omit it.
- `DELETE /observations/{id}?expected_project=X` — Delete observation (`&hard=true` for hard delete, soft delete by default)
  - `200` when deleted
  - `404` when observation does not exist
  - Both PATCH and DELETE require an explicit `expected_project` owner assertion: missing, blank, or invalid names return `400`; normalized owner mismatch or immutable project reassignment through PATCH returns `409` without changing the observation, revision, or sync queue. Personal/global scopes do not bypass ownership. The assertion and mutation run in one store transaction; project metadata remains immutable.
- `POST /topic-keys/suggest` — Suggest a stable topic key using the same heuristic as `mem_suggest_topic_key`. Body: `{type?, title?, content?}`. Returns `{topic_key}`.
  - At least one of `title` or `content` must be non-empty; invalid JSON or missing suggestion input returns `400`

### Review

- `GET /review` — List observations due for local review. Query: `?project=X&all_projects=true&limit=N`
- `POST /review/mark_reviewed` — Reset one observation's local review cycle. Body: `{observation_id}`; legacy `{id}` is accepted.
  - `200` with the refreshed observation payload when marked reviewed
  - `400` when `observation_id`/`id` is missing or the JSON body is invalid
  - `404` when the observation does not exist
  - Updating `review_after` atomically enqueues an observation sync mutation; the date propagates through git sync and enrolled cloud sync.

### Search

Observation and prompt searches accept at most **65,536 raw UTF-8 bytes** before
query sanitization. When a query contains a term shorter than three
characters, at most **768 terms** are accepted. Exceeding an
applicable limit returns HTTP `400` with a JSON `error` telling the caller to
shorten the query and retry; unrelated store failures still return `500`.
This applies to both full and compact HTTP searches and the corresponding MCP
search tools (which return a tool error). Relation-candidate queries and batched
conflict-scan source titles share the byte bound; their FTS-only path does not
use the LIKE term cap. Valid inputs are not silently truncated by this policy.

- `GET /search` — FTS5 search. Query: `?q=QUERY&type=TYPE&project=PROJECT&scope=SCOPE&org=ORG&limit=N&match_mode=any|all&response_format=compact`
  - `org` is trimmed; a nonblank value returns only observations with that org, and an omitted or blank value applies no org filter.
  - With `response_format` omitted or empty: `200` with the existing JSON array of full search results.
  - No-result example: `GET /search?q=definitely-no-hit` returns `200` with `[]` (never `null`).
  - Opt in with `response_format=compact`: `200` with `{"result":"Found N memories, best full matches first, then by relevance (they may not contain every term; if they are off topic, try other keywords).","results":[...]}`, or `"Found N memories."` with `match_mode=all`. Each entry has `id`, `sync_id`, `title`, `type`, `state`, `scope`, `pinned`, `preview`, and `truncated`; `project`, nonempty `topic_key`, and `review_after` are conditional. Optional `relations` contains `as_source` and `as_target` annotations, matching MCP compact search semantics.
  - Compact previews are bounded to 300 Unicode characters and do not include full `content`. Fetch `GET /observations/{id}` to read the full observation. HTTP adds neither an outer project envelope nor a session nudge.
  - Empty compact searches return `{"result":"No memories found for: \"QUERY\"","results":[]}`. Other nonempty `response_format` values return `400` before project resolution or database work.
  - Existing project/scope, `all_projects=true`, type and limit selection rules are unchanged; `project` and `all_projects=true` cannot be combined.
  - When `match_mode` is omitted or empty, any term matches, the first half of the limit (rounded up) is reserved for the best memories that contain every term, and the remaining places follow the relevance ranking without repeats. The reserved places use the query exactly as written, like `all`. The relevance ranking of this default uses at most the 12 longest distinct terms; explicit `any` and `all` use every term. `match_mode=any` uses the relevance ranking alone, and its compact `result` says `ordered by relevance` instead. `match_mode=all` requires every term and may return nothing. Hits do not prove that the topic exists unless `match_mode=all`; the full array carries no note about this.

### Timeline

- `GET /timeline` — Chronological context. Query: `?observation_id=N&before=5&after=5`

### Prompts

- `POST /prompts` — Save user prompt. Body: `{session_id, content, project?}`
- `POST /prompts/capture-decision` — Read-only Claude capture decision. Body: `{source:"claude-code", cwd:<nonblank string>, content:<string>}`. Returns `200 {decision:"skip"}` for trimmed blank content or content starting with `<task-notification>`, `<agent-message`, `<system-reminder>`, or `<ci-monitor-event>`; otherwise returns `200 {decision:"capture", ...}` with the current-project metadata schema, resolved by inspection only (unlike `GET /project/current`, this route never establishes Git bindings). An unbound Git repository returns `project_source:"unbound_git"`, which capture adapters MUST NOT treat as established canonical identity; normal SessionStart/project resolution may first need to establish that binding. Conflicting or ambiguous history fails closed through existing project error responses. Do not add a second, writing project GET to the capture decision path. Malformed, missing, wrong-type, unsupported-source, unknown-field, or trailing JSON requests return `400`; project resolution errors use existing project error responses. No prompts, counters, or database state are changed. Claude capture-enabled hooks use this instead of their capture project GET, then persist original human content once through `POST /prompts`. Updating the server is required for automatic Claude capture: unsupported endpoints or invalid/error responses skip persistence without a local prefix fallback. Reminder reads and other hooks are unchanged; the builtin-only Windows Git Bash path makes no API calls.
- `GET /prompts/recent` — Recent prompts. Query: `?project=X&all_projects=true&limit=N`
- `GET /prompts/search` — Search prompts. Query: `?q=QUERY&project=X&all_projects=true&limit=N`
  - `q` is required for search. Omitted project scope uses the current project; an explicit known project and `all_projects=true` are mutually exclusive. Default search limit is 10; nonpositive limits use 10.
  - Search returns full stored prompt content with identifying context. Normal terms use FTS rank; short terms use LIKE newest-first ordering. This is also the Pi transport for `mem_search_prompts`.
  - No-result responses from both prompt collection endpoints return `200` with `[]` (never `null`)
- `DELETE /prompts/{id}` — Delete prompt
  - `200` when deleted
  - `400` for invalid prompt id
  - `404` when prompt does not exist

### Context

- `GET /context` — Manual formatted context scoped by project and optional scope. Query: `?project=X&scope=project|personal|global&observations=N&prompts=N&sessions=N&pinned=N&compact=BOOL&max_bytes=N&older_history=BOOL`
  - `observations`/`prompts`/`sessions`/`pinned`: `0` (or omitted/invalid) uses that section's legacy default, `>0` caps it (silently clamped to a `500` ceiling), `<0` omits the section and its `### ...` header entirely
  - `compact=true` drops the inline content preview from `Pinned`/`Recent Observations` bullets, keeping just `- [type] **title**`
  - `max_bytes`: `0`, omitted, invalid, or negative preserves the unbounded legacy output; a positive value caps the complete rendered context at that many bytes (silently clamped to `65536`). Truncation is UTF-8-safe and appends a `[truncated]` marker when it fits within the requested budget.
  - Invalid or unparseable values silently fall back to their default — never a `400`
- `GET /context/compaction` — Runtime compaction context scoped strictly to one persisted session. Query: `?session_id=X&max_bytes=N`. The server derives the session project; this endpoint does not accept project or scope selection. A positive `max_bytes` works as in `GET /context` and puts the memories before the prompts, so the cut drops the prompts first.

### Passive Capture

- `POST /observations/passive` — Scan submitted text and persist only structured learnings recognized by the parser. Body: `{content, session_id, project?, source?}`. General or raw text is not saved as an observation.

### Export / Import

- `GET /export` — Export current-project data as a versioned JSON backup
  - Optional `?project=<name>` selects a known project; `?all_projects=true` exports every project
  - Current format `0.2.0` preserves observations (including local pin state), prompts, and complete memory-relation judgment and supersession metadata.
  - `400` for blank, malformed, or conflicting selectors
- `POST /import` — Import one JSON backup atomically. Current `0.2.0` backups and legacy `0.1.0` backups that omit pins and relations are accepted; unsupported versions are rejected before mutation. Relations normally require both endpoint observations in the resulting store. Audit rows whose normalized `judgment_status` is exactly `orphaned` may retain missing source and/or target observations; their IDs and metadata are preserved. All other dangling relations and missing superseding relations reject and roll back the full import.

### Stats / Diagnostics

- `GET /stats` — Current-project memory statistics. Use `?project=<name>` or `?all_projects=true` to select scope. Store query failures return `500` with a generic JSON error (`{"error":"stats unavailable"}`), not a successful zero-count response. Store-backed project resolution failures return `500` with `{"error":"project resolution failed","code":"project_resolution_failed"}`; invalid, unknown, and ambiguous projects retain their input-error responses.
- `GET /doctor` — Read-only operational diagnostics. Query: `?project=X&check=CHECK_CODE`
  - Returns the same diagnostic report envelope as `engram doctor --json` and MCP `mem_doctor`
  - `project` and `check` are optional; omitted `project` uses current project detection
  - Unknown explicit projects return `404` with `{error, code:"unknown_project", available_projects:[...]}`

### Project Detection / Migration

- `GET /project/current` — Detect the current project. Query: `?cwd=/path/to/repo`
  - Successful detection returns `{project, project_source, project_path, cwd, available_projects}` plus optional `org` from the nearest applicable `.engram/config.json` and optional `warning`/`error_hint`; unsafe untracked HOME descendants instead return the `409 explicit_project_required` contract above. A process project override preserves the caller cwd's org label independently of the selected project.
  - Ambiguous cwd is a successful discovery response: `project` is empty, `project_source` is `ambiguous`, `available_projects` lists the candidates, and `error_hint` explains why no project was selected.
  - Other current-project-scoped HTTP routes return `404` for an unknown explicit project, `409` with `{error, code:"ambiguous_project", available_projects, project_source, project_path}` for an ambiguous cwd, and `400` for an invalid selector or configuration.
  - For automatic Git detection, Engram creates a private versioned binding in the repository's shared Git metadata. It retains the first normalized remote/root label through remote renames, linked worktrees, and repository moves; the binding is not tracked and clones or forks create their own opaque ID. A corrupt or unwritable binding fails closed: configure `.engram/config.json` with the intended project name rather than relying on a renamed remote. Global local/cloud `project_id` propagation and alias migration remain deferred.
- `POST /projects/rescue-ownership` — Bulk-assign ownership to explicitly selected historical records that carry none. `POST /projects/migrate` is a deprecated compatibility alias routed to the same handler. The JSON body is limited to 8 KiB: `{target_project, confirmed:true, observation_ids?:[], session_ids?:[], prompt_ids?:[]}`.
  - A configured `ENGRAM_HTTP_TOKEN`, matching `Authorization: Bearer <token>`, `target_project`, `confirmed:true`, and at least one positive observation/prompt ID or non-blank session ID are required. Missing server token returns `503`; missing or wrong credentials return `401`; malformed or invalid requests return `400`.
  - This route is a convenience, not the only repair. `engram projects rescue-ownership --project <name> [--session <id>] [--observation <id>] [--prompt <id>]` performs the same operation against the local store and needs no server token, so ownership stays repairable in a zero-config install.
  - `200` returns `{status, complete, blocked, target_project, rescued_observations, rescued_sessions, rescued_prompts, conflicting_records, skipped_records, journaled_local, reconciliation_status}`. Owned records are never reassigned.
  - `status` is `rescued` when `complete` is `true` and everything selected now belongs to `target_project`, or `partially_rescued` when something was left behind. `blocked` then names each item exactly — `{kind, id, reason, owned_by}` with `kind` one of `session`/`observation`/`prompt` and `reason` one of `owned_by_other_project`, `session_owned_by_other_project`, `dependent_record_owned_by_other_project`, `missing` — so a partial outcome is never inferred from counters.
  - The whole plan is resolved before anything is written: which sessions and which records will move is decided first, then applied. An unowned session that already parents a record owned by a different project is therefore left in place rather than moved out from under it, in either direction. A blank project is treated exactly like `NULL` — neither identifies an owner — and no sync mutation is ever journaled for a blank-owned record.
  - `journaled_local` means a canonical pending local mutation exists after the call, whether inserted by the call or already pending. A local journal is not a cloud acknowledgement; autosync reports subsequent reconciliation state.

### Conflict Audit (admin — local runtime only)

These endpoints are served by `engram serve` on the local runtime only. They are not exposed on the cloud runtime. All routes are additive — no existing routes changed.

#### GET /conflicts

List `memory_relations` rows with optional filters.

Query params: `project` (string), `all_projects=true` (explicit global scope), `status` (string — raw `judgment_status`, currently `pending` | `judged` | `orphaned` | `ignored`), `since` (RFC3339), `limit` (int, default 50, max 500 — silently clamped), `offset` (int, default 0).

Response:

```json
{
  "total": 80,
  "limit": 50,
  "offset": 0,
  "relations": [
    {
      "id": 42,
      "sync_id": "rel-abc123",
      "relation": "conflicts_with",
      "judgment_status": "pending",
      "source_id": "obs-source123",
      "source_title": "Original architecture decision",
      "target_id": "obs-target456",
      "target_title": "Updated architecture decision",
      "created_at": "2026-01-15 12:00:00",
      "updated_at": "2026-01-15 12:30:00"
    }
  ]
}
```

#### POST /conflicts/judge

Record a verdict on an existing pending relation surfaced by memory conflict detection.

Body:

```json
{
  "judgment_id": "rel-abc123",
  "relation": "related|compatible|scoped|conflicts_with|supersedes|not_conflict",
  "reason": "optional explanation",
  "evidence": "optional JSON or text evidence",
  "confidence": 0.9,
  "session_id": "optional-session-id"
}
```

Response:

```json
{ "relation": { "sync_id": "rel-abc123", "judgment_status": "judged" } }
```

Status codes:

- `200` when judged
- `400` for invalid JSON, missing required fields, unknown relation, or invalid relation state

#### POST /conflicts/compare

Persist an agent-supplied semantic verdict for two observation IDs.

Body:

```json
{
  "memory_id_a": 5,
  "memory_id_b": 6,
  "relation": "related|compatible|scoped|conflicts_with|supersedes|not_conflict",
  "confidence": 0.99,
  "reasoning": "brief explanation",
  "model": "optional-model-id"
}
```

Response:

```json
{ "sync_id": "rel-abc123" }
```

`not_conflict` persists a judged relation and returns its `sync_id`, preventing future scans from re-evaluating the pair.

Status codes:

- `200` when accepted
- `400` for invalid JSON, missing required fields, invalid relation, invalid confidence, or cross-project pairs
- `404` when either observation ID does not exist

#### GET /conflicts/{relation_id}

Get full detail for one relation row, including source and target observation snippets.

- `200` with full relation + `source_snippet` + `target_snippet`
- `404` with a JSON `error` containing the not-found message when `relation_id` does not exist
- `400` with JSON error body when `relation_id` is not a valid integer

#### GET /conflicts/stats

Aggregate counts for the current project, an explicit project, or every project when `all_projects=true`.

Response:

```json
{
  "project": "my-project",
  "by_relation": {
    "conflicts_with": 3,
    "supersedes": 1
  },
  "by_judgment_status": {
    "pending": 3,
    "judged": 1
  },
  "deferred": 4,
  "dead": 1
}
```

#### POST /conflicts/scan

Run conflict candidate scan for a project. Synchronous.

Request body:

```json
{
  "project": "my-project",
  "limit": 100,
  "apply": false,
  "max_insert": 100,
  "semantic": false,
  "concurrency": 5,
  "timeout_per_call_seconds": 60,
  "max_semantic": 100
}
```

- `limit` — observations per page (default and maximum 100); rows are ordered by observation ID
- `cursor` — optional `next_cursor` from a completed previous page; omit to start the first page
- `apply: false` (default) — dry-run for the non-semantic lexical scan; reports candidates without inserting pending rows
- `apply: true` — non-semantic lexical scan inserts new pending relation rows up to `max_insert` cap (default 100)
- `semantic: true` — after FTS5 lexical scan, run LLM-judge semantic detection on the candidate pairs returned by `FindCandidates`. It does not discover totally lexically unrelated pairs on its own. Requires `ENGRAM_AGENT_CLI` to be set on the server to `claude` or `opencode`.
- Semantic dry-runs evaluate verdicts without persisting them; `not_conflict` results are reported as skipped. Applied semantic scans persist every valid verdict, including `not_conflict`.
- `concurrency` — worker pool size for parallel LLM calls when `semantic: true` (default 5, range 1–20)
- `timeout_per_call_seconds` — per-LLM-call timeout in seconds when `semantic: true` (default 60, range 1–600)
- `max_semantic` — hard cap on LLM calls per scan (default 100); scan stops collecting new pairs once reached
- Omitted `project` resolves the current project; `all_projects:true` explicitly scans every project
- With `semantic: true`, `concurrency` outside [1, 20] or `timeout_per_call_seconds` outside [1, 600] returns `400`

Response:

```json
{
  "project": "my-project",
  "inspected": 100,
  "ranked_queries": 100,
  "candidates_found": 5,
  "next_cursor": 520,
  "already_related": 2,
  "inserted": 0,
  "capped": false,
  "dry_run": true,
  "semantic_judged": 0,
  "semantic_skipped": 0,
  "semantic_errors": 0
}
```

`semantic_judged`, `semantic_skipped`, and `semantic_errors` are always present (zero when `semantic: false`). `next_cursor` is present only after every candidate for the completed page has been handled. Scans never auto-loop through pages.

When any scan cap is reached, including `max_insert` for lexical apply scans or `max_semantic` for semantic scans, no `next_cursor` is returned. Re-run from the same incoming cursor with a higher cap; the response includes this warning:

```json
{
  "project": "my-project",
  "inspected": 100,
  "candidates_found": 150,
  "already_related": 0,
  "inserted": 50,
  "capped": true,
  "dry_run": false,
  "semantic_judged": 0,
  "semantic_skipped": 0,
  "semantic_errors": 0,
  "warning": "cap reached: this page has no continuation; rerun from the same cursor with a higher applicable cap"
}
```

#### GET /conflicts/deferred

List rows from `sync_apply_deferred`. Query params: `status` (string — `deferred` | `dead` | `applied`), `limit` (int, default 50, max 500), `offset` (int, default 0; accepted for pagination but not echoed in the response envelope).

Response:

```json
{
  "total": 3,
  "limit": 50,
  "rows": [
    {
      "sync_id": "rel-abc123",
      "entity": "relation",
      "payload": {
        "sync_id": "rel-abc123",
        "source_id": "obs-source123",
        "target_id": "obs-target456",
        "relation": "conflicts_with",
        "judgment_status": "pending",
        "project": "my-project",
        "created_at": "2026-01-15 12:00:00",
        "updated_at": "2026-01-15 12:00:00"
      },
      "payload_raw": "{\"sync_id\":\"rel-abc123\",\"source_id\":\"obs-source123\",\"target_id\":\"obs-target456\",\"relation\":\"conflicts_with\",\"judgment_status\":\"pending\",\"project\":\"my-project\",\"created_at\":\"2026-01-15 12:00:00\",\"updated_at\":\"2026-01-15 12:00:00\"}",
      "payload_valid": true,
      "apply_status": "deferred",
      "retry_count": 2,
      "last_error": "source FK not found",
      "last_attempted_at": "2026-01-15 12:05:00",
      "first_seen_at": "2026-01-15 12:00:00"
    }
  ]
}
```

#### POST /conflicts/deferred/replay

Call `ReplayDeferred()` synchronously. Returns counts of rows processed.

Response:

```json
{
  "retried": 4,
  "succeeded": 3,
  "failed": 0,
  "dead": 1
}
```

### Sync Status (local runtime only)

- `GET /sync/status` — Runtime sync-state status for the local node (`engram serve` only).
- In `engram serve`, sync status is wired to persisted SQLite sync state (project-scoped for detected/current project).
- `?project=<name>` selects one known project; `?all_projects=true` returns HTTP 400 with `code: "unsupported_project_scope"`.
- Response fields when provider is injected:
  - `enabled`
  - `phase`
  - `last_error`
  - `consecutive_failures`
  - `backoff_until`
  - `last_sync_at`
  - `reason_code`
  - `reason_message`
  - `deferred_count` — number of pulled mutations awaiting retry (FK dependency not yet local)
  - `dead_count` — number of pulled mutations that exhausted retries (5 failures) and will not be retried
  - `upgrade` (nested object)
    - `stage`
    - `reason_code`
    - `reason_message`
- `enabled` semantics:
  - `true` when cloud runtime is configured for the resolved + enrolled project, or when meaningful persisted sync state exists for that resolved project while runtime is not configured.
  - `false` when no explicit project scope resolves, cloud runtime is malformed/missing, or enrollment/status checks fail.
- Generic/embedded local server usage may return the fallback `enabled=false` response if no provider is injected.

### Environment Variables

Release update checks are skipped for `version`, `--version`, `-v`, `help`, `--help`, and `-h`. `engram tui` performs its single update check from inside the TUI. A completed check, including a failed GitHub request, is remembered for 24 hours under the platform user cache directory, so local commands pay for it at most once per window and a remembered failure is not retried. Set `ENGRAM_NO_UPDATE_CHECK=1` to disable every update check, including the TUI check.

Only plain release versions (`X.Y.Z`, optionally prefixed with `v`) are compared.
Development labels such as `main`, Go pseudo-versions, prereleases, and build
metadata are not comparable: the check reports that the current version does not
map to a plain release version, without contacting GitHub or recommending an
update. Invalid release tags returned by GitHub also produce a check failure,
not an update notice. The existing `dev` and unknown-version diagnostics remain
unchanged.

| Variable                        | Description                                                                                                                                                                                                                                               | Default              |
| ------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------- |
| `ENGRAM_MEM_SAVE_TIMING`        | Set to exactly `1` in the MCP server environment to log one privacy-safe stage timing record per `mem_save` invocation to stderr. See [mem_save timing diagnostics](#mem_save-timing-diagnostics). | (unset — disabled) |
| `ENGRAM_HTTP_WRITE_TIMING`      | Set to exactly `1` in the local HTTP server environment to log one privacy-safe timing record for each session registration, observation save, or passive capture. See [HTTP write timing diagnostics](#http-write-timing-diagnostics). | (unset — disabled) |
| `ENGRAM_DATA_DIR`               | Engram CLI data directory. Empty or whitespace-only values use the platform default; nonblank values must be an absolute path.                                                                                                                               | `~/.engram`          |
| `ENGRAM_PORT`                   | Override HTTP server port. Use an unsigned decimal value from `1` through `65535`; invalid values fall back to `7437` in `engram serve` and Claude Bash hooks. `engram run` honors it when no `-p` port is given, and `engram restart` honors it when neither `-p` nor the stopped daemon's recorded port exists.                                                                                         | `7437`               |
| `ENGRAM_SOCKET`                 | POSIX-only Unix-domain socket path for `engram serve` and Claude Bash hooks. Socket mode listens exclusively on this path; it cannot be combined with an explicit `ENGRAM_PORT` or positional port. The default TCP listener remains unchanged when unset. PowerShell stays TCP-only. Bash hooks warn on stderr if socket transport cannot preserve memory capture. | (unset) |
| `ENGRAM_PROJECT`                | Process-level default project override for `current` project-scoped operations. Precedence: **explicit request project** (`engram save --project`, an MCP tool `project` argument) → **process override** (`engram mcp --project`, then `ENGRAM_PROJECT`) → **cwd detection**. The value must be a project name, not a path. Explicit/process values are checked against known context when an operation MUST NOT establish a bucket; documented creation and recovery writes retain that behavior. Deliberately global operations such as `mem_review` list with no project and `mem_search(all_projects=true)` remain global. | cwd-detected project |
| `ENGRAM_HTTP_TOKEN`             | Optional Bearer auth for the local HTTP server. When set, `DELETE /sessions/{id}`, `DELETE /observations/{id}`, `DELETE /prompts/{id}`, `GET /export`, and `POST /import` require `Authorization: Bearer <token>`. `POST /projects/rescue-ownership` (and deprecated alias `POST /projects/migrate`) always requires a configured token and matching Bearer credential. Comparison is constant-time. Token is read at request time (no restart needed). Other routes remain open when unset (zero-config default). Ownership repair never depends on this token: `engram projects rescue-ownership` performs the same repair against the local store. | (unset — HTTP rescue route not served; CLI repair still available) |
| `ENGRAM_TIMEZONE`               | Timezone for timestamp display in the TUI and cloud dashboard. Accepts any IANA zone name (e.g. `America/New_York`, `Europe/Berlin`). Falls back to system local time when unset or invalid.                                                               | system local         |
| `ENGRAM_AGENT_CLI`              | LLM runner name used by `engram conflicts scan --semantic` and the HTTP `/conflicts/scan` endpoint. Accepted values: `claude`, `opencode`.                                                                                                                | (unset)              |
| `ENGRAM_NO_UPDATE_CHECK`        | Set to `1` to disable GitHub release update checks for every caller, including the TUI. `true`, `yes`, and `on` are also accepted.                                                                                                                       | (unset — eligible commands check for updates) |
| `ENGRAM_CLOUD_AUTOSYNC`         | Set to `1` to enable background autosync. Requires `ENGRAM_CLOUD_TOKEN` and `ENGRAM_CLOUD_SERVER` to also be set.                                                                                                                                         | (unset — disabled)   |
| `ENGRAM_CLOUD_SERVER`           | Cloud server URL used by the autosync manager and `engram sync --cloud`.                                                                                                                                                                                  | (unset)              |
| `ENGRAM_DATABASE_URL`           | Postgres DSN for `engram cloud serve`.                                                                                                                                                                                                                    | (unset)              |
| `ENGRAM_CLOUD_HOST`             | Bind host for `engram cloud serve`.                                                                                                                                                                                                                       | `127.0.0.1`          |
| `ENGRAM_CLOUD_MAX_PUSH_BYTES`   | Max cloud push payload bytes.                                                                                                                                                                                                                             | `8388608`            |
| `ENGRAM_CLOUD_TOKEN`            | Bearer token required in authenticated `engram cloud serve` mode.                                                                                                                                                                                         | (unset)              |
| `ENGRAM_CLOUD_INSECURE_NO_AUTH` | Set to `1` for local insecure cloud serve (no auth). Cannot be combined with `ENGRAM_CLOUD_TOKEN`.                                                                                                                                                        | (unset)              |
| `ENGRAM_CLOUD_ALLOWED_PROJECTS` | Comma-separated project allowlist enforced by `engram cloud serve`. Required in both token-auth and insecure modes. Use `*` to allow all projects (dev/internal deploys) — bypasses per-project name enforcement while still requiring a non-empty project on each request. | (unset) |
| `ENGRAM_JWT_SECRET`             | Required in authenticated cloud serve mode. Must be explicitly set to a non-default value.                                                                                                                                                                | (unset)              |
| `ENGRAM_CLOUD_ADMIN`            | Optional legacy dashboard-admin token in authenticated cloud serve mode. It can access dashboard admin read surfaces, project sync controls, and audit logs, but not managed-user, token, or grant mutations. Ignored/rejected in insecure mode. | (unset) |
| `ENGRAM_CLOUD_TOKEN_PEPPER`     | Dedicated secret used to hash managed cloud tokens. Required both to issue tokens via `engram cloud bootstrap admin --issue-token` (and the admin API/dashboard) and to enable managed-token authentication on `engram cloud serve`. Distinct from `ENGRAM_JWT_SECRET` on purpose — see [Managed users, tokens, and CLI bootstrap](#managed-users-tokens-and-cli-bootstrap). | (unset)              |

### mem_save timing diagnostics

Set `ENGRAM_MEM_SAVE_TIMING=1` in the environment of the **Engram MCP server process**, then restart that process. Other values (including `true`) leave diagnostics disabled. Remove the variable and restart to disable them again.

For a manually launched server in PowerShell:

```powershell
$env:ENGRAM_MEM_SAVE_TIMING = '1'
engram mcp
```

For an agent-managed server, add `"ENGRAM_MEM_SAVE_TIMING": "1"` to that server's MCP environment configuration and restart it; retrieve stderr from the host's MCP logs. No diagnostic text is written to MCP stdout or added to tool responses.

With timing enabled, each completed inner `handleSave` invocation writes one line with this prefix and JSON fields (values below are illustrative milliseconds):

```text
engram: mem_save_timing {"status":"saved","total_ms":563.2,"save_ms":12.1,"candidate_lookup_ms":511.3,"relation_insert_ms":3.4}
```

- `total_ms`: handler elapsed time through response construction, before emitting the diagnostic. Excludes transport delivery, client scheduling, and the diagnostic write itself.
- `save_ms`: `AddObservation` elapsed time, including its internal database work. Excludes project/session resolution and prompt capture.
- `candidate_lookup_ms`: `FindCandidates` elapsed time excluding pending-relation insertion; includes source lookup, FTS execution, row consumption, and row closure.
- `relation_insert_ms`: elapsed time for the pending-relation insertion loop. Zero if that stage was not reached.
- `status`: `saved` when `AddObservation` succeeded (also for an update/deduplicated save), otherwise `not_saved`. It is not a candidate-detection success indicator. Unreached stages report zero.

Stage times include database waits; they do **not** separately measure SQLite lock waits or connection-pool waits, and are not CPU times. Stages do not sum to `total_ms`: project/session resolution, prompt capture, and response construction also take time. A still-running or killed invocation has no completed timing record. Requests rejected because the MCP write queue is full, or canceled before `handleSave` starts, also produce no timing record; queue wait is excluded from `total_ms`. Logging itself can block if the host does not drain stderr.

The new diagnostic records contain only durations and status: no titles, content, project names, paths, IDs, or error details. Existing unrelated error logs are unchanged; inspect them before sharing a trace. Compare these records with client elapsed times from a sequential reproduction before choosing an optimization. Saving, ranking, and candidate insertion behavior are unchanged.

#### Candidate-query performance benchmark (contributors)

Run the synthetic candidate-query comparison from the repository root:

```sh
go test ./internal/store -run '^$' -bench '^BenchmarkCandidateRankComparison' -benchtime=1x -count=5 -benchmem
```

The benchmark creates isolated 15,000-observation databases with repeated title terms in indexed content. It compares the original query with filtered rank materialization, in both execution orders, with candidates spread across one or multiple projects. Setup is excluded from timing. It measures candidate SQL and result consumption, **not** full `mem_save`, pending-relation inserts, MCP queueing, or transport. Compare repeated samples on the same host; timings are not unit-test assertions or a production latency guarantee. `TestFindCandidatesOriginalQueryParity` checks candidate fields, raw scores, and ordering against the original query.

Rank materialization uses temporary SQLite storage and adds allocations; `-benchmem` does not measure peak SQLite temporary-table memory. These benchmarks do not establish latency or memory bounds for other database sizes and distributions.

##### SQLite allocator-memory comparison

Run only against synthetic fixtures (1k/15k rows, 20 repeated term lists,
single/selective project). In Git Bash or a POSIX shell, scope the test-only
opt-in to this command:

```sh
ENGRAM_TEST_SQLITE_MEMORY_COUNTERS=1 go test ./internal/store -run '^$' -bench '^BenchmarkCandidateQuerySQLiteMemory$' -benchtime=1x -count=3
```

The test binary enables `SQLITE_CONFIG_MEMSTATUS` in `TestMain`, before opening
any fixture. Only the exact selectors above are accepted; an invalid opt-in
value or selecting ordinary tests/other benchmarks exits with status 2 before
SQLite configuration. The default unset variable leaves normal test startup
unchanged. This variable is not an Engram runtime setting and does not enable
counters in production or persist an environment change in the parent shell.
Without the opt-in, the allocator benchmark skips before creating fixtures and
prints the required variable; ordinary all-benchmark runs remain supported.
Startup subprocess checks also accept the successful coverage summary from `go test -cover`.

The benchmark compares the frozen baseline with actual production SQL, verifies
five identical candidates, and reports mean SQLite allocator current-before,
peak, current-after, and incremental-peak (peak minus current-before) in bytes,
separately for each query. Fixture setup and bounded parity checks are excluded;
the highwater counter is reset immediately before each fully consumed query.
Cases are serial, use fresh fixtures, and exercise both execution orders.

These are library-wide `sqlite3_memory_used`/`sqlite3_memory_highwater` counters,
not temporary-only memory, Go heap, RSS, or disk usage; configured auxiliary
PAGECACHE memory is excluded. Warm-up, allocator globals, and cache history can
still affect comparisons even across fresh fixtures. No hard memory bound is
asserted; with the opt-in enabled, unavailable or inconsistent counters fail explicitly. The standard
`ns/op` covers both queries together, not individual query latency. Measurement
results must be collected on the target host; no results are implied here.

Without the opt-in, the Windows/amd64 validation returned zero for all allocator
counters because this dependency defaults to `DEFAULT_MEMSTATUS=0`. That earlier
run failed explicitly and produced no valid memory measurements. Do not treat
zero as zero memory use or substitute Go heap/RSS for this metric; allocator
counter consistency is checked on every measured query.

Observed synthetic validation on Windows/amd64 with Go 1.26.4 (20 repetitions,
three samples per execution order) gave these median library allocator peaks:

| Observations | Project distribution | Original query | Materialized query |
| --- | --- | --- | --- |
| 1,000 | Single project | 5.23 MiB | 5.26 MiB |
| 1,000 | 10% eligible project | 5.23 MiB | 5.26 MiB |
| 15,000 | Single project | 7.34 MiB | 7.01 MiB |
| 15,000 | 10% eligible project | 7.33 MiB | 5.72 MiB |

These include the fixture's retained allocator baseline. At 1,000 rows the
materialized query added about 30 KiB; at 15,000 rows it reduced allocator peak
in these fixtures. This is neither a temporary-table-only measurement nor a
production memory guarantee, and does not reproduce the reported latency tail.

An isolated enablement probe can check the disabled control and enabled modes:

```sh
go test ./internal/store -run '^TestCandidateSQLiteCounterProbe$' -count=1 -v
```

Probe startup requires the effective `-test.run=^TestCandidateSQLiteCounterProbe$`
selector and no benchmark selector; overwritten or mixed selectors exit 2 before any tests or SQLite configuration.
Each mode starts a fresh test subprocess, configures `SQLITE_CONFIG_MEMSTATUS`
before opening its temporary fixture, and checks the configuration result and
allocator counters. This probe does not enable counters in production or in the
parent test runner. The probe and opt-in benchmark startup share the generated
C-style argument adapter, confined to test files.

### HTTP write timing diagnostics

Set `ENGRAM_HTTP_WRITE_TIMING=1` before starting `engram serve`. The local server writes one `engram: http_write_timing` JSON record to stderr after each `POST /sessions`, `POST /observations`, and `POST /observations/passive` handler returns. Records contain only the enumerated operation/outcome, transaction attempt count, and request, connection-wait, transaction, commit, and response-write durations. For passive_capture, attempts and database-stage durations are totals across every learning saved by the request. `connection_wait_ms` is the store's `Begin` stage, including connection-pool or SQLite lock waiting; `transaction_ms` excludes that stage and commit.

`response_write` describes the server's write attempt, not client acknowledgement. A completed server response write is never proof that a client received it. Records omit request URLs, identifiers, payloads, projects, paths, credentials, and errors; diagnostic-write failures are ignored and do not alter the request.

### Conflict Audit CLI (admin)

The `engram conflicts` sub-command provides admin/maintainer access to the conflict layer. It is NOT for end users — end users interact with conflicts via the normal agent conversation flow.

When `--project` is omitted, the cwd-detected project is used.

```
engram conflicts list [--project <name>] [--status <pending|judged|orphaned|ignored>] [--since <RFC3339>] [--limit <N>]
```

List `memory_relations` rows. Output: label-colon aligned columns (`id`, `sync_id`, `relation`, `judgment_status`, `source`, `target`, `created_at`).

```
engram conflicts show <relation_id>
```

Show full detail for one relation: relation_id, sync_id, relation, judgment_status, created_at, updated_at, source_id, source_title, target_id, target_title. Exits non-zero when relation_id does not exist.

```
engram conflicts stats [--project <name>]
```

Print aggregate grouped `judgment_status` counts (`pending` | `judged` | `orphaned` | `ignored`) plus deferred and dead queue sizes. When relation counts exist, also prints `By relation type` counts.

```
engram conflicts scan [--project <name>] [--dry-run] [--apply] [--max-insert <N>]
                      [--since <RFC3339>] [--limit <N>] [--cursor <ID>]
                      [--semantic] [--concurrency <N>] [--timeout-per-call <N>]
                      [--max-semantic <N>] [--yes]
```

Walk observations for the project, run FindCandidates, and report or insert new pending relation rows.

- `--dry-run` (default): for non-semantic lexical scans, reports candidates found with 0 pending rows inserted.
- `--apply`: inserts up to `--max-insert` (default 100) new rows; prints WARNING when cap is reached.
- `--dry-run` and `--apply` are mutually exclusive; combining them in either order exits with an error before opening the store.
- `--since RFC3339`: scan only observations created at or after the timestamp.
- `--limit N`: inspect 1–100 observations per page (default 100), ordered by observation ID.
- `--cursor ID`: resume after a printed `next_cursor`; no automatic follow-up page is run.
- `--semantic`: enable LLM-judge semantic detection on FTS5 candidate pairs returned by `FindCandidates`. It can improve verdict quality for candidates that share lexical terms, but it does not discover totally lexically unrelated pairs on its own. Requires `ENGRAM_AGENT_CLI=claude` or `ENGRAM_AGENT_CLI=opencode`.
- With `--semantic`, `--dry-run` evaluates verdicts without persistence and reports `not_conflict` as skipped. `--apply` persists every valid verdict, including `not_conflict`.
- `--concurrency N`: worker pool size for parallel LLM calls (default 5, max 20).
- `--timeout-per-call N`: per-LLM-call timeout in seconds (default 60).
- `--max-semantic N`: hard cap on LLM calls per scan run (default 100).
- `--yes`: skip the cost-estimate confirmation prompt before LLM calls.

```
engram conflicts deferred [--status <deferred|dead|applied>] [--limit <N>] [--inspect <sync_id>] [--replay]
```

Inspect or replay the `sync_apply_deferred` queue.

- Default: list rows with sync_id, apply_status, retry_count, first_seen_at.
- `--inspect <sync_id>`: print full decoded payload for one row; exits non-zero when not found.
- `--replay`: call `ReplayDeferred()` and print retried/succeeded/failed/dead counts.

```
engram conflicts prune [--max-age-days <N>] [--max-per-scope <N>] [--dry-run] [--apply]
```

Bound prune-eligible dead evidence in `sync_apply_deferred` (`apply_status='dead'` only; deferred retry state is never touched). An eligible row is selected when its `first_seen_at` is older than `--max-age-days` (default 30), or when it falls beyond the newest `--max-per-scope` (default 1000) eligible rows of its scope (`target_key` + `project`), so one noisy peer cannot evict another scope's evidence.

Potentially recoverable retry-cap relations are excluded from both age pruning and cap ranking: scoped relation upserts with a nonempty project, five retries, an FK-missing or project-mismatch error, and matching `sync_id`, `entity_key` and `payload_sync_id`. They are preserved even while dependencies are missing, so a later cloud import can rearm them. This conservative metadata check does not validate the payload; matching rows remain protected even if they ultimately cannot recover. These limits therefore do not bound the entire dead-row backlog.

- `--dry-run` (default): print what would be evicted and delete nothing.
- `--apply`: delete the selected rows in one transaction.
- Output reports the total, per-scope counts split into `by_age` and `by_cap`, and counts by entity, `reason_code`, and age bucket (`0-6d`, `7-29d`, `30d+`, or `unknown` when `first_seen_at` does not parse as a date), so eviction is never silent.
- `--dry-run` and `--apply` are mutually exclusive, and `--max-age-days` / `--max-per-scope` must be positive integers; invalid input exits with an error before opening the store.
- Unknown arguments are rejected, including unsupported `--project` filters and `--option=value` syntax. Use space-separated values, such as `--max-age-days 365`. Pruning examines all scopes; it does not accept a project filter.

### Cloud CLI (opt-in)

- `engram cloud status` — show current cloud config state plus auth/sync readiness without mutating local state. When cloud is configured, also probes the local `engram serve` daemon at `127.0.0.1:7437` (respects `ENGRAM_PORT`) and prints a `Local daemon:` line (`running` / `not running` / `unreachable`) so you can detect a silently dead autosync. The probe currently uses the TCP daemon endpoint, so `ENGRAM_SOCKET` socket-only mode can report the daemon as not running. A running Engram response also produces a `Versions:` line for server and installed CLI semantic releases. A known difference prints `Restart pending` with manual supervisor guidance; missing, malformed or development versions are unknown and cannot establish a pending restart. Build metadata is ignored. No restart occurs, and version equality is never an identity signal. Exit code is unaffected; these lines are informational
- `engram cloud enroll <project>` — enroll one project for cloud replication
- `engram cloud config --server <url>` — persist cloud server URL to `~/.engram/cloud.json`
- `engram cloud serve` — run cloud backend API + dashboard (`/dashboard`) using Postgres config from env
- `engram cloud upgrade doctor --project <project>` — deterministic read-only readiness diagnosis (`ready|blocked`, class/reason)
- `engram cloud upgrade repair --project <project> [--dry-run|--apply]` — deterministic local-safe repair planner/apply (no remote mutation)
- `engram cloud upgrade bootstrap --project <project> [--resume]` — resumable checkpointed enroll/push/verify flow
- `engram cloud upgrade status --project <project>` — show upgrade stage/class/reason
- `engram cloud upgrade rollback --project <project>` — restore pre-upgrade local snapshot before `bootstrap_verified`; blocked afterwards
- `engram cloud repair materialize-mutations --project <project> (--dry-run|--apply)` — explicit server-side Postgres repair that backfills existing `cloud_mutations` into compatible `cloud_chunks` without deleting remote data
- `engram cloud bootstrap admin --username <name> [--email <email>] [--grant-project <project>]... [--issue-token [name]]` — create the first managed admin (see [Managed users, tokens, and CLI bootstrap](#managed-users-tokens-and-cli-bootstrap))
- `engram cloud bootstrap recover-token [--name <name>] [--revoke-existing]` — recover the stranded managed admin token state described below

Cloud enrollment, unenrollment, and explicit cloud sync project inputs decode one
layer of URL path encoding by default (for example, `my%20project` selects
`my project`; `my%2520project` selects `my%20project`). Use `--literal-project`
to skip that decoding when percent sequences are part of the stored name.
Project normalization still applies. Literal plus signs remain plus signs in
both modes; malformed percent escapes are accepted only in literal mode.

```bash
engram cloud enroll --literal-project 'my%20project'
engram cloud status --project 'my%20project'
engram sync --cloud --literal-project --project 'my%20project'
engram sync --cloud --status --literal-project --project 'my%20project'
engram sync --cloud --import --literal-project --project 'my%20project'
engram cloud unenroll 'my%20project' --literal-project
```

`cloud status --project` already accepts literal names and needs no modifier.
For sync, the modifier requires an explicit non-empty `--project` and cloud
mode (`--cloud` or `ENGRAM_CLOUD_SYNC=true`); it cannot be combined with `--all`.
For enroll/unenroll it may appear before or after the single project argument.
Use `--` before positional names beginning with a hyphen (or named `help`),
for example `engram cloud enroll --literal-project -- -project` and
`engram cloud unenroll --literal-project -- -project`. Flags must precede `--`.
For sync, address leading-hyphen names with `--project=-project`, for example
`engram sync --cloud --status --literal-project --project=-project`.
This is input selection only: existing enrollments are not migrated or merged,
and unenrolling a literal name leaves a separately enrolled decoded name intact.
Detection retains percent-encoded project names; no identity migration occurs.
Copy the detected name with `--literal-project` to select that same stored bucket.

`engram sync --cloud --import --project <project>` runs in the foreground and prints plain-text import progress that is safe for non-interactive logs. It emits an initial snapshot, bounded event-count-throttled updates, and a final `100%` / `0 pending` snapshot before the normal import summary. Each snapshot includes local, remote, and pending chunk counts; percentage is based on the pending work captured at import start, so retries do not inflate completion.

Cloud auth token is provided at runtime via `ENGRAM_CLOUD_TOKEN` (not by a dedicated CLI subcommand).
Cloud server startup fails closed when the token is missing unless `ENGRAM_CLOUD_INSECURE_NO_AUTH=1` is explicitly set for local insecure development.
`ENGRAM_CLOUD_INSECURE_NO_AUTH=1` cannot be combined with `ENGRAM_CLOUD_TOKEN`.
Cloud server always requires `ENGRAM_CLOUD_ALLOWED_PROJECTS` (comma-separated), including insecure mode, so project scope remains server-enforced.
`ENGRAM_CLOUD_TOKEN` + `ENGRAM_CLOUD_ALLOWED_PROJECTS` are server-side requirements for authenticated mode and must be configured before `engram cloud serve` (or compose startup).

`ENGRAM_CLOUD_APPROVAL_PILOT=1` enables the dashboard approval queue for
`piloto-producto`. A managed member with access to the project uses
**Compartir aprendizaje**. The server applies the project's policy and reports
whether the memory was published or sent for review. A managed administrator
configures that policy in the administrative screen **Configurar política de
publicación**, linked from the project's approval queue.

Clients can explicitly share a learning with
`POST /api/projects/piloto-producto/learning` and JSON `{"title":"…","body":"…"}`.
The response is `202` with `status: "pending_approval"` or `201` with
`status: "published"`. Ordinary chunk and mutation uploads still return
`approval_required` while the project requires review. Pending proposals remain
separate from synchronized memories until approved, including after a mode
change. Other projects use their normal sync behavior.

In the stdio MCP, `mem_share_learning(project, title, content)` sends an
explicitly selected learning to this Cloud endpoint using the configured Cloud
server URL and individual token. It returns a submission ID and publication
status. It is separate from local `mem_save` and does not enable autosync.
When running a filtered tool set, enable it explicitly with
`engram mcp --tools=agent,mem_share_learning`.

For the pilot, an authorized project administrator can also use
`mem_list_proposals(project)` and `mem_approve_proposal(project, proposal_id)`
without opening the dashboard. Enable these tools explicitly with
`engram mcp --tools=mem_list_proposals,mem_approve_proposal` and a managed admin
token. They call `GET /api/projects/piloto-producto/proposals` and
`POST /api/projects/piloto-producto/proposals/{id}/approve`. The list contains
up to 100 pending items. The server verifies both the admin role and the
project grant on each call.

Managed identities can inherit project access through product group membership.
Dashboard and synchronization resolve direct and inherited access on each request.
The managed-user grant screens continue to show direct grants. Product groups
in this pilot are configured by the deployment operator.
Authenticated mode also requires an explicit non-default `ENGRAM_JWT_SECRET`; implicit development defaults are rejected.
Dashboard requests support browser login in authenticated mode: use `/dashboard/login` to exchange the bearer token for an HttpOnly dashboard cookie scoped to `/dashboard`. Protected `/dashboard/*` HTML routes require that cookie and do **not** treat raw `Authorization: Bearer ...` headers as an authenticated browser session. Sync API routes (`/sync/pull`, `/sync/pull/{chunkID}`, `/sync/push`, `/sync/mutations/push`, `/sync/mutations/pull`, `/sync/session-authorities`, `/sync/prompt-pair-claims`) remain header-auth only. For cloud authenticated sync and admin requests, the Authorization parser trims outer whitespace and requires exactly two whitespace-delimited fields: a case-insensitive `Bearer` scheme and one credential. Tabs or multiple spaces between fields are accepted; whitespace embedded in the credential and a scheme glued to the credential are rejected. This describes field separation, not an RFC credential-character grammar; it does not describe the local `ENGRAM_HTTP_TOKEN` parser. In insecure mode (`ENGRAM_CLOUD_INSECURE_NO_AUTH=1` + no `ENGRAM_CLOUD_TOKEN`), dashboard auth is bypassed and `/dashboard/login` redirects to `/dashboard/`.

`ENGRAM_CLOUD_ADMIN` is optional in authenticated mode. Its sessions can access the existing dashboard admin read surfaces, project sync controls, and audit logs, but managed-user, token, and project-grant mutations require a managed admin token.
`ENGRAM_CLOUD_ADMIN` is rejected in insecure mode (`ENGRAM_CLOUD_INSECURE_NO_AUTH=1`) to avoid an incoherent admin/browser auth path.

Cloud runtime bind host is controlled by `ENGRAM_CLOUD_HOST`:

- default: `127.0.0.1` (local-only, safer default)
- container/compose: set `ENGRAM_CLOUD_HOST=0.0.0.0` so published host ports can reach the cloud server

Cloud runtime envs for `engram cloud serve`:

| Variable                        | Required                 | Notes                                                                                 |
| ------------------------------- | ------------------------ | ------------------------------------------------------------------------------------- |
| `ENGRAM_DATABASE_URL`           | yes                      | Postgres DSN for cloud chunk storage/dashboard read model                             |
| `ENGRAM_PORT`                   | no                       | Runtime port (default `8080`)                                                         |
| `ENGRAM_CLOUD_HOST`             | no                       | Bind host (default `127.0.0.1`; use `0.0.0.0` for containers)                         |
| `ENGRAM_CLOUD_MAX_PUSH_BYTES`   | no                       | Max chunk/mutation push request body bytes (default `8388608`)                        |
| `ENGRAM_CLOUD_ALLOWED_PROJECTS` | yes                      | Comma-separated allowlist; always required (authenticated + insecure modes). Use `*` to allow all projects (dev/internal deploys) — bypasses per-project name enforcement while still requiring a non-empty project on each request. |
| `ENGRAM_CLOUD_TOKEN`            | yes (authenticated mode) | Enables bearer auth mode                                                              |
| `ENGRAM_JWT_SECRET`             | yes (authenticated mode) | Must be explicitly set and non-default when token mode is enabled                     |
| `ENGRAM_CLOUD_INSECURE_NO_AUTH` | no                       | Set to `1` only for local insecure mode; cannot be combined with `ENGRAM_CLOUD_TOKEN` |
| `ENGRAM_CLOUD_ADMIN`            | no                       | Optional legacy dashboard-admin token for read surfaces, project sync controls, and audit logs; managed-user mutations require a managed admin token; rejected in insecure mode |
| `ENGRAM_CLOUD_TOKEN_PEPPER`     | no (required to enable managed-token auth) | Dedicated managed-token hashing secret. Must differ from `ENGRAM_JWT_SECRET`. Required both by `engram cloud bootstrap admin --issue-token` and by `engram cloud serve` to accept managed tokens at runtime (see below). |

### Managed users, tokens, and CLI bootstrap

`engram cloud bootstrap admin` creates the first **managed admin** — a principal record stored in the cloud Postgres database (`cloud_principals` / `cloud_human_users`), independent from the legacy `ENGRAM_CLOUD_TOKEN` / `ENGRAM_CLOUD_ADMIN` env-token model:

```bash
# Create the first managed admin (safe: refuses to create a duplicate first admin)
engram cloud bootstrap admin --username alice

# Also grant project access and issue a sync token in the same command
engram cloud bootstrap admin --username alice \
  --grant-project my-project \
  --issue-token first-token
```

- `--username` is required; `--email` is optional.
- `--grant-project <project>` may be repeated to grant one or more projects (managed principals are deny-by-default: no grants means no sync access).
- `--issue-token [name]` issues a managed bearer token and prints the **raw token exactly once** in the command output. It is never logged, persisted, or re-printed — store it immediately. Issuing a token requires `ENGRAM_CLOUD_TOKEN_PEPPER` to be set to a dedicated secret (distinct from `ENGRAM_JWT_SECRET`); the command fails clearly, before creating anything, if the pepper is missing.
- Running the command again once a managed admin already exists is rejected (no silent duplicate first-admin creation); the attempt is still recorded as a denied `bootstrap.cli` audit event.
- Every bootstrap attempt (accepted or denied) writes a `bootstrap.cli` audit event to `cloud_auth_audit_log`, with the same non-secret metadata rules (no raw tokens, hashes, or bearer headers) as every other cloud auth audit event.
- Grant/role/duplicate-admin validation reuses the exact same `cloudstore` methods and last-admin guard used by the dashboard's own first-admin bootstrap flow — there is no parallel/looser bootstrap path.

If a historical failed bootstrap left exactly one enabled managed human admin, retained its grants, and created no principal token anywhere in the deployment, run the explicit recovery command:

```bash
engram cloud bootstrap recover-token --name replacement
```

It requires `ENGRAM_CLOUD_TOKEN_PEPPER`, preserves existing grants, and prints the recovered raw token exactly once only after the token and its `bootstrap.cli` recovery audit event commit together. It refuses all other states, including multiple enabled managed human admins or any existing principal token; it does not create users, grants, or partial tokens.

If the bootstrap token was persisted but its one-time output was lost, explicitly opt in to replacement:

```bash
engram cloud bootstrap recover-token --name replacement --revoke-existing
```

This path requires exactly one enabled managed human admin and exactly one active principal token. That token must be unrevoked, never used, and owned by the sole enabled admin; the command atomically revokes it and creates the replacement while preserving grants. Earlier revoked recovery tokens may remain as audit history. If the replacement output is lost again, retry `--revoke-existing` while the current token remains unused; once it has been used, this escape hatch never replaces it. The command refuses used, revoked/inactive, ambiguous, or multiple-active-token states.

**Runtime authentication:** `engram cloud serve` resolves managed tokens first, then falls back to the legacy env-token credentials (`ENGRAM_CLOUD_TOKEN` for sync and `ENGRAM_CLOUD_ADMIN` for dashboard access), on every `/sync/*`, `/admin/*`, and dashboard-login request. Authentication does not grant managed-user mutation authority: only a managed-token admin principal may create or enable/disable users, create or revoke tokens, or create or revoke project grants.

- Set `ENGRAM_CLOUD_TOKEN_PEPPER` to enable managed-token authentication. A token issued by `engram cloud bootstrap admin --issue-token` (or by the dashboard/`/admin/*` token-create routes) then authenticates directly against `/sync/*` and `/admin/*`, and can log into the dashboard as its resolved principal/role.
- If `ENGRAM_CLOUD_TOKEN_PEPPER` is not set, managed-token authentication is simply disabled: the server still starts normally, and `ENGRAM_CLOUD_TOKEN` / `ENGRAM_CLOUD_ADMIN` continue to authenticate exactly as before (legacy-only mode).
- Managed principals are deny-by-default for project sync: a managed token only reaches projects explicitly granted via `--grant-project` (or the dashboard/`/admin/*` grant routes). Legacy `ENGRAM_CLOUD_TOKEN` keeps its existing `ENGRAM_CLOUD_ALLOWED_PROJECTS` allowlist behavior, unaffected by managed grants.
- Managed dashboard inventory, details, statistics, browser views, and project sync controls use the principal's grants, not `ENGRAM_CLOUD_ALLOWED_PROJECTS`. Zero grants expose no projects; wildcard access must be explicitly granted. Legacy dashboard credentials remain env-allowlist restricted.
- Explicit `cloud_project_controls` rows register projects, including empty projects shown with zero counts. Existing projects with synced content remain visible for compatibility, subject to the same credential scope. Updating project sync controls refreshes dashboard inventory.
- After a warm dashboard load, sync writes refold only the changed projects when the complete cached history is project-local; unchanged project snapshots are reused. Reads still wait for fresh data. Cold loads, policy/registry changes, mixed-project payloads, or noncanonical historical project envelopes use a full rebuild. Global statistics and current credential filtering are recomputed over the combined inventory. This reduces unrelated history decoding; a single large project can still need a costly refold.
- Disabled managed users, revoked managed tokens, and revoked project grants stop authenticating/authorizing on the very next request — no server restart required.
- No rollback action is required to keep using legacy credentials: legacy `ENGRAM_CLOUD_TOKEN` continues to use its existing sync allowlist, and `ENGRAM_CLOUD_ADMIN` continues to provide dashboard read access, project sync controls, audit logs, and the first-admin dashboard bootstrap entry point whether or not `ENGRAM_CLOUD_TOKEN_PEPPER` is configured. The CLI recovery command remains limited to its documented stranded-admin state. Use a managed admin token for managed-user administration.

#### Managed admin API response JSON

These JSON routes require a managed-token admin principal; legacy admins and managed members cannot use them. Successful response shapes are:

| Method | Path | Success JSON |
| --- | --- | --- |
| `GET` | `/admin/users` | Array of users |
| `POST` | `/admin/users` | User object |
| `POST` | `/admin/users/{principalID}/enable` | `{"status":"ok","principal_id":...,"enabled":true}` |
| `POST` | `/admin/users/{principalID}/disable` | `{"status":"ok","principal_id":...,"enabled":false}` |
| `GET` | `/admin/users/{principalID}/tokens` | Array of token metadata; no raw token or token hash |
| `POST` | `/admin/users/{principalID}/tokens` | `{"raw_token":...,"token":...}`; raw token is returned only on creation, alongside token metadata (never the hash) |
| `POST` | `/admin/tokens/{tokenID}/revoke` | `{"status":"ok","token_id":...}` |
| `GET` | `/admin/users/{principalID}/grants` | Array of grants |
| `POST` | `/admin/users/{principalID}/grants` | Grant object |
| `POST` | `/admin/users/{principalID}/grants/{project}/revoke` | `{"status":"ok","principal_id":...,"project":...}` |

User objects contain `principal_id`, `username`, `email`, `display_name`, `role`, `enabled`, and `created_at`; grant objects contain `principal_id`, `project`, `granted_by_principal_id`, and `created_at`. Token metadata contains `id`, `principal_id`, `token_prefix`, `name`, `created_by_principal_id`, and `created_at`, with optional usage/revocation fields. The `POST` payloads are JSON: user creation accepts `username`, `email`, `display_name`, `role`; token creation accepts `name`; token revocation accepts `reason`; grant creation accepts `project`. Enable, disable, and grant revocation use path parameters without a request payload.

Cloud sync is still local-first and explicit:

```bash
# Explicit cloud sync call
engram sync --cloud --project my-project

# Optional env toggle for cloud mode in sync command
ENGRAM_CLOUD_SYNC=1 engram sync --status --project my-project
```

When `engram sync --cloud --project <project>` or autosync hits a known repairable cloud sync/upsert/canonicalization failure, Engram preserves the original error and appends guidance to run:

### Cloud Upgrade Flow

```bash
engram cloud upgrade doctor --project <project>
engram cloud upgrade repair --project <project> --dry-run
engram cloud upgrade repair --project <project> --apply
engram sync --cloud --project <project>
```

Sync/autosync never auto-applies repairs; only the explicit `repair --apply` command mutates local repairable upgrade state.

For pending observation upserts missing only a title, preview with `engram doctor repair --project <project> --check sync_mutation_required_fields --plan`, then use `--apply` instead of `--plan`. Eligible local mutations copy the matching live observation's validated current title verbatim without updating that observation. This repairs the current projection, not historical title truth. The existing blank-local-title path still derives a title from observation content and updates the source. Both paths patch only the queued payload title, preserving sequence and delivery state; neither pushes mutations. Conflicting identity, ownership, or project references are not eligible for current-title copying.

When cloud sync receives `policy_forbidden`, Engram preserves the server's denied project message and advises the server administrator to check `ENGRAM_CLOUD_ALLOWED_PROJECTS`. A managed principal's project grant may also need checking; the client does not expose allowlist contents.

For cloud servers that already accepted mutation pushes before mutation payloads were materialized into chunk history, run the server-side backfill against the Postgres DSN used by `engram cloud serve`:

```bash
ENGRAM_DATABASE_URL='postgres://...' engram cloud repair materialize-mutations --project <project> --dry-run
ENGRAM_DATABASE_URL='postgres://...' engram cloud repair materialize-mutations --project <project> --apply
```

The backfill is project-scoped, non-destructive, and idempotent: it inserts missing compatible chunks and leaves existing `cloud_mutations` and chunks in place.

`engram cloud serve` also runs this materialization repair automatically for every configured `ENGRAM_CLOUD_ALLOWED_PROJECTS` entry at startup. The command reports PostgreSQL initialization, session indexing, and per-project repair progress on stderr. Once the listener is bound, HTTP routes return `503 Service Unavailable` until startup finishes and Cloud routes become available. Use [the Cloud health endpoint](#health) to check readiness. The explicit repair command remains available for operator verification, dry-runs, and re-running a project after an upgrade.

### Local Cloud Bring-Up (Docker + Postgres)

```bash
# 1) SERVER-SIDE startup requirements (configure before startup)
# docker-compose.cloud.yml includes defaults for browser-demo smoke usage:
# ENGRAM_CLOUD_INSECURE_NO_AUTH=1
# ENGRAM_CLOUD_ALLOWED_PROJECTS=smoke-project
docker compose -f docker-compose.cloud.yml up -d

# source-run flow (without compose): set BOTH token + allowlist before startup
# ENGRAM_DATABASE_URL="postgres://engram:engram_dev@127.0.0.1:5433/engram_cloud?sslmode=disable" \
# ENGRAM_JWT_SECRET="replace-with-32+-byte-random-secret" \
# ENGRAM_CLOUD_TOKEN="your-token" \
# ENGRAM_CLOUD_ALLOWED_PROJECTS="my-project" \
# engram cloud serve

# 2) CLIENT-SIDE CLI setup
# compose runtime flow: published :18080
engram cloud config --server http://127.0.0.1:18080
# compose runtime default is insecure local-dev mode; keep token unset
# client sync preflight only requires the configured cloud server URL; no
# client-side ENGRAM_CLOUD_INSECURE_NO_AUTH flag is required for compose flow
unset ENGRAM_CLOUD_TOKEN

# 3) Enroll project + run explicit cloud sync
engram cloud enroll smoke-project
engram cloud upgrade doctor --project smoke-project
engram cloud upgrade repair --project smoke-project --dry-run
engram cloud upgrade repair --project smoke-project --apply
engram cloud upgrade bootstrap --project smoke-project --resume
engram cloud upgrade status --project smoke-project
engram sync --cloud --status --project smoke-project

# source-run client endpoint (without compose): default :8080
# engram cloud config --server http://127.0.0.1:8080

# cloud mode enforces a single explicit project scope
# engram sync --cloud --all  # blocked by design
```

Deterministic reason codes shared across store/CLI/server:

- `blocked_unenrolled`
- `auth_required`
- `cloud_config_error`
- `policy_forbidden` — check the server-side `ENGRAM_CLOUD_ALLOWED_PROJECTS` policy for the denied project; a managed principal's project grant may also need checking. The client does not expose allowlist contents.
- `paused`
- `transport_failed`

### Cloud Status Visibility Matrix

Cloud failure visibility must stay deterministic across supported surfaces:

| Scenario                                                                                               | Expected deterministic reason        | Surfaces                    |
| ------------------------------------------------------------------------------------------------------ | ------------------------------------ | --------------------------- |
| Unconfigured cloud sync preflight (missing server URL)                                                 | `cloud_config_error`                 | CLI stderr                  |
| Cloud runtime not configured in status provider (takes precedence even if project scope is unresolved) | `cloud_not_configured`               | `/sync/status`              |
| `/sync/status` project cannot be resolved (no query/default project) while cloud runtime is configured | `project_required`                   | `/sync/status`              |
| Unenrolled project cloud sync                                                                          | `blocked_unenrolled`                 | CLI stderr + `/sync/status` |
| Runtime auth/policy failure from remote API                                                            | `auth_required` / `policy_forbidden` | CLI stderr + `/sync/status` |
| Explicit paused state                                                                                  | `paused`                             | `/sync/status`              |
| Remote/network failure                                                                                 | `transport_failed`                   | CLI stderr + `/sync/status` |

`engram sync --cloud --status --project <name>` is read-only: it does **not** mutate `/sync/status` lifecycle fields.

Machine-actionable validation/policy failures from cloud sync routes include:

- `error_class` (`repairable` | `blocked` | `policy` | `invalid_request`)
- `error_code` (stable deterministic code)
- `error` (human-readable message)

This envelope is used consistently by `/sync/push` validation/control failures and by `/sync/pull` / `/sync/pull/{chunkID}` project-required or policy failures. `/sync/mutations/push` uses the envelope for empty batches, empty projects, project policy failures, and pause-control failures; relation-payload validation currently returns `error`, `reason_code`, and `invalid` instead. `/sync/mutations/pull` success responses include the project envelope, but internal listing errors currently use plain `http.Error`.

---

## MCP Project Resolution

Engram resolves the project at MCP tool call time. The default source is the **server process working directory** (cwd), not MCP startup state, but some write tools have stronger context: `mem_session_start(directory=...)` resolves from the provided directory, and `mem_save` may use a validated explicit `project` or an existing `session_id` project before falling back to cwd detection. The explicit field is treated as a **validated selection**, not a free-form creation hint. This eliminates project drift caused by agents supplying different names for the same repo.

### Detection algorithm

| Case | Condition                                                                                 | Source            | Project                            |
| ---- | ----------------------------------------------------------------------------------------- | ----------------- | ---------------------------------- |
| 1    | nearest `.engram/config.json` exists within the enclosing git root, or at cwd outside git | `config`          | `project_name` from config         |
| 2    | cwd is inside a git repo that currently has an `origin` remote                              | `git_remote`      | if the binding is absent, initialize it from the remote repo name; otherwise reuse the stored binding label |
| 3    | cwd is inside a git repo that currently has no `origin` remote                               | `git_root`        | if the binding is absent, initialize it from the git-root basename; otherwise reuse the stored binding label |
| 4    | cwd has exactly one git-repo child                                                        | `git_child`       | child's canonical name: its config first, then existing Git binding or origin remote, then repository-root basename (warning included) |
| 5    | cwd has multiple git-repo children                                                        | `ambiguous` error | — write tools fail fast            |
| 6    | no git repo near cwd                                                                      | `dir_basename`    | basename of cwd                    |

A promoted child's project name and path match detection from inside that child; its source remains `git_child` with an advisory warning. Invalid child config or Git binding fails closed instead of promoting a directory basename. An explicit config at the parent takes precedence over child scanning. Historical memories are not migrated by detection.

Child scan constraints: depth=1, max 20 entries, 200ms timeout, skips hidden dirs and noise dirs (`node_modules`, `vendor`, `.venv`, `__pycache__`, `target`, `dist`, `build`, `.idea`, `.vscode`).

The Git binding is private to each clone and shared by that clone's linked worktrees. Independent clones and forks establish fresh opaque bindings. Cross-clone identity sharing and alias propagation are not currently supported.

### Initialize an explicit project identity

Use `engram init [project_name] [--force]` to write `.engram/config.json` in the current directory. When `project_name` is omitted, Engram uses the current directory basename. `--force` replaces an existing config; without it, init stops and tells you that the config already exists.

Different Git remotes can end in the same repository name. For example, `client-a/customer-solution.git` and `client-b/customer-solution.git` can both resolve to `customer-solution`. Before capturing memories, run `engram init client-a` from the first repository's root and `engram init client-b` from the second repository's root to give them distinct project names.

When CLI or MCP capture first observes independent Git checkouts selecting the same project implicitly in one local store, the later checkout receives a warning once. The capture completes under the current name. MCP can also return the warning when a new session selects its project implicitly. Linked worktrees share the checkout identity. Explicit project names and operations on an existing session keep their current behavior.

If the repositories already share a project, the new names apply when Engram resolves the project from those repositories in the future. Existing sessions and observations stay under the shared name. Selective recovery requires evidence tying each record to its original repository.

An active session keeps its original project after `engram init`. To save under the new name, start a fresh agent session from the repository root. If you manage session IDs directly through MCP, call `mem_session_start` with a fresh `id` and set `directory` to the repository root, then use that same ID as `session_id` for later saves.

For ordinary `mem_save` calls that omit `project` and `session_id` and leave `project_choice_reason` blank, `ENGRAM_PROJECT` and `engram mcp --project` take precedence over repository detection. To use the repository's new name for those calls, remove the override or set it to the intended name in your MCP launch configuration, then restart the MCP server. A nonblank `project_choice_reason` skips these overrides. Supply that field only when recovering from an `ambiguous_project` error after the user selects a project.

If the resolving process cannot read `.engram/config.json`, the diagnostic starts
with `cannot read .engram/config.json` and includes the filesystem error. Invalid
JSON or project names retain `invalid .engram/config.json`. Both failures stop
config-based resolution; a missing file continues through the existing detection
fallbacks. A read error alone does not identify a macOS privacy restriction.

This is the explicit resolution path for a non-Git aggregator workspace that contains multiple child repositories. Run `engram init aggregator-name` at the aggregator root so its config resolves the workspace identity before child-repository scanning reports ambiguity.

### Response envelope

Most successful MCP tool responses use this envelope:

```json
{
  "project": "engram",
  "project_source": "git_remote",
  "project_path": "/home/user/engram",
  "result": "...(tool output)..."
}
```

Error responses include `available_projects` when the error is `ambiguous_project` or `unknown_project`.

When a Git repository binding cannot be read or created, MCP returns `repository_binding_unavailable` with guidance to configure the repository's `.engram/config.json` with the intended canonical project. This is not an ambiguity and does not include ambiguity recovery tokens.

Exceptions:

- `mem_current_project` returns detection fields directly (`project`, `project_source`, `project_path`, `cwd`, `available_projects`, optional `warning` / `error_hint`) and does not wrap them in `result`.
- `mem_doctor` returns the same JSON report shape as `engram doctor --json`; it uses read-project resolution before running diagnostics but does not wrap the report in the common MCP envelope.

### Write tools (explicit/session/cwd project resolution)

`mem_session_start` resolves from its explicit `directory` argument when supplied; otherwise it auto-detects from cwd. `mem_session_end` and `mem_capture_passive` auto-detect project from cwd; any `project` argument the LLM sends to them is ignored. `mem_session_summary` supports explicit project override (`project`, `project_choice_reason`, `recovery_token`) matching `mem_save`'s project resolution.

`mem_update` requires `id` and caller-supplied `expected_project`. Like REST PATCH and `mem_delete`, it checks normalized stored ownership atomically with the mutation, independently of server cwd, process overrides, or cwd ambiguity. Its success envelope identifies the matched owner with `project_source: "explicit_override"` and `project_path: ""`; it does not claim a verified repository path. The assertion is not authentication or a permission grant. Save/session project resolution remains unchanged. `mem_get_observation` retains its read-only stored-owner fallback.

`mem_save` resolves writes by precedence: validated explicit `project`, project already associated with `session_id`, repo/cwd detection (nearest `.engram/config.json` within the enclosing git root, git remote/root/child), then directory-basename fallback.

Guardrails:

- Invalid explicit `project` names fail loudly instead of silently falling back.
- Valid-looking explicit `project` names are accepted only when backed by known context: an existing local project in the store, a matching existing session project, the nearest resolvable `.engram/config.json`, the project Engram detects for the current directory (even before it has stored data), or exact ambiguous-project recovery after the user selected one available project.
- An unbacked explicit `project` fails loudly and does not create a new bucket.
- An unknown non-empty `session_id` normally fails with `unknown_session`. Only genuine cwd ambiguity offers a short-lived MCP-local `recovery_token` bound to that session ID, canonical context, and exact unique candidate paths. After explicit user selection, `mem_save`, `mem_save_prompt`, or `mem_session_summary` may register that ID as project-owned before writing, using `project`, `project_choice_reason=user_selected_after_ambiguous_project`, and the token. A bare explicit project cannot register an unknown session, even when the project already exists. Recovery never resumes an ended session or changes an unrelated owner.
- If both explicit `project` and `session_id` are supplied, they must resolve to the same normalized project or `mem_save` fails with a structured error and does not write.
- An explicit `session_id` is authoritative. When a write omits it, Engram uses the current process directory only to narrow active non-manual runtime sessions for the resolved project. A valid, unexpired local lease takes precedence over legacy unleased rows in the same directory; every live leased owner remains a candidate, so multiple live leases fail closed. Expired, malformed, and nonblank invalid leases are excluded. Only when a directory has no live lease do unleased rows use the legacy seven-day effective-activity fallback (latest observation, then `started_at`). This precedence is applied independently for every requested directory. Engram attaches to a session only when exactly one candidate remains, uses the project manual-save session when none remain, and fails closed when multiple candidates remain rather than selecting by recency. Selection is read-only and never changes `ended_at`. Directory is not session identity; callers with concurrent sessions must supply `session_id`, end other active matching sessions, or save independently with `engram save "TITLE" "CONTENT" --project PROJECT --type TYPE --topic TOPIC_KEY`. The CLI fallback writes to an independent project manual-save session and does not bind it to the current MCP session. Claude Code currently may require ending other active matching sessions because its MCP transport does not expose runtime identity to each tool call.
- `project_choice_reason=user_selected_after_ambiguous_project` is only honored when cwd resolution is actually ambiguous. On a non-ambiguous cwd, stale recovery flags do not override explicit-project precedence or session mismatch validation.
- If ambiguous-project recovery is active, `project` must exactly match one of the previously returned `available_projects`; invented or normalized guesses are rejected. Tokens expire after five minutes and are valid only in the issuing MCP process. Same-choice retries are allowed; changed-choice, wrong-session, changed-context/candidate, and duplicate case-normalized candidate-path requests fail closed. Tokens are recovery capabilities, not OpenCode authentication.
- Exact ambiguous-project choices can still fail with `project_name_collision` when multiple available names collapse to the same stored project bucket after normalization. Rename or disambiguate the colliding projects before retrying.
- Ordinary explicit `mem_save(project=...)` calls can also fail with `project_name_collision` when the raw explicit name collapses into an existing config-backed, session-backed, or store-backed project bucket, such as `foo--bar` colliding with `foo-bar`.

For monorepos, detection now honors the **nearest** `.engram/config.json` at or below the enclosing git root. That lets `repo/backend/.engram/config.json` and `repo/frontend/.engram/config.json` behave as independent projects without letting `~/.engram/config.json` leak into nested workspaces.

`mem_save_prompt` keeps the older cwd/default behavior by default and only uses `project` for the narrow ambiguous-project recovery override: after a previous `ambiguous_project` error, the agent may retry with `project=<one of available_projects>` and `project_choice_reason=user_selected_after_ambiguous_project`, with the returned `recovery_token`. A supplied session normally remains authoritative; the same narrow token-validated unknown-session bootstrap applies.

### Read tools (optional project override)

`mem_search`, `mem_context`, `mem_timeline`, `mem_stats`, `mem_doctor`, and `mem_get_observation` accept an optional `project` argument validated against known projects and the project detected for the current directory, which may still be empty. Unknown explicit project names return a structured error with `available_projects`. When `project` is omitted, the process override takes precedence over cwd detection. For `mem_get_observation`, the resolved project selects response-envelope context only; retrieval remains ID-based and does not filter by observation ownership.

### Admin tools

`mem_delete` requires `id` and caller-supplied `expected_project`; optional `hard_delete=true` permanently deletes the observation. The owner assertion is not a project-resolution override.

`mem_merge_projects` requires `from` (comma-separated, explicitly named source project names) and `to` (canonical target project name). Case/trim variants and ASCII-space/`-`/`_` separator variants (for example, `foo bar` to `foo-bar` or `foo_bar`) are allowed; unrelated names and missing sources are rejected. It does not accept or auto-detect `project`.

### mem_current_project

Use `mem_current_project` as the first call in a session to inspect the detection result:

```json
{
  "project": "engram",
  "project_source": "git_remote",
  "project_path": "/home/user/engram",
  "cwd": "/home/user/engram",
  "available_projects": [],
  "warning": ""
}
```

Returns success even when cwd is ambiguous — empty `project` + non-empty `available_projects` signals the agent to navigate to a specific repo before writing.

---

<a id="mcp-tools-23-tools"></a>
<a id="mcp-tools-25-tools"></a>
<a id="mcp-tools-26-tools"></a>

## MCP Tools (27 tools)

The optional [core profile](docs/AGENT-SETUP.md#six-tool-core-profile) exposes six
operations. Use `--tools=core` for MCP alone or launch the supported host with
`ENGRAM_PROFILE=core` to coordinate its hooks and tools.

The [Go-owned agent contract foundation](docs/AGENT-CONTRACT.md) describes the
23-tool `agent` profile, not the 27-tool `all` inventory. Agent and admin profiles
share exactly `mem_judge_many` and `mem_session_finalize`; the admin tools
`mem_delete`, `mem_stats`, `mem_timeline`, and `mem_merge_projects` remain excluded
from the artifact. The two shared operations and `mem_consolidate` remain
Go/MCP-only: this foundation adds no Pi support or runtime negotiation.

### mem_search

Search persistent memory across all sessions. Supports FTS5 full-text search with type/project/scope/limit filters.

Query with 2-3 distinctive keywords in the language the memories are stored in, not a full sentence.

When `match_mode` is omitted, any term matches, the first half of the limit (rounded up) is reserved for the best memories that contain every term, and the remaining places follow the relevance ranking without repeats. The reserved places use the query exactly as written, like `all`. The relevance ranking of this default uses at most the 12 longest distinct terms; explicit `any` and `all` use every term. With a limit of 10 and 8 full matches, positions 1-5 are the best full matches. `"any"` uses the relevance ranking alone. `"all"` requires every term and may return nothing.

Hits do not prove that the topic exists unless `match_mode` is `"all"`, so the default result text starts with `Found N memories, best full matches first, then by relevance (they may not contain every term; if they are off topic, try other keywords)`. The default is the same for `GET /search`, `engram search` (`--match all|any`) and the TUI. `mem_search_prompts` still requires every term.

Set `all_projects: true` to search across every project instead of the resolved one. This bypasses project detection entirely and ignores the `project` argument, so an agent can recall a decision logged elsewhere without knowing the project key. The response envelope reports `project_source: "all_projects"` and an empty `project` to reflect the cross-project scope.

Scope values accepted by the `scope` parameter: `project` (default), `personal`, `global`. When `scope: personal` is passed without an explicit `project` override, the project filter is cleared and personal observations are searched across all projects (cross-project personal scope).

Each structured search result includes lifecycle metadata: `state` (`active` or `needs_review`) and, when set, `review_after`. Text output also appends `state: needs_review` for stale observations.

When an observation has judged relations in `memory_relations`, the result entry includes annotation lines immediately after the title/content block:

```
supersedes: #<id> (<title>)       — this memory supersedes another
superseded_by: #<id> (<title>)    — another memory supersedes this one
conflicts: #<id> (<title>)        — judged conflict with another memory
conflict: contested by #<id> (pending)  — pending (not yet judged)
```

Multiple annotation lines appear when multiple relations apply — one per related observation. Titles are retrieved via JOIN (no N+1 queries). When the related observation has been deleted, `(deleted)` replaces the title. Agent parsers should match by prefix — these prefixes are stable across versions (REQ-012).

Pending relations (from `mem_save` conflict surfacing, before `mem_judge` is called) produce the `conflict: contested by #<id> (pending)` form. Judged relations produce the enriched form with title.

### mem_search_prompts

Search original stored prompts with `query` (required), optional `project`, `all_projects`, and `limit`. Defaults to the resolved current project and 10 results; nonpositive limits use 10. An explicit project must exist and cannot be combined with `all_projects: true`. Unlike observation `mem_search`, conflicting selectors are rejected rather than ignoring `project`.

MCP returns a project envelope with a `results` array (empty when nothing matches). Each row includes `id`, `sync_id`, `session_id`, `content`, `created_at`, and `project` when present. Content is returned in full as stored, without search-preview truncation. Ordinary terms use existing FTS ranking; short terms use the LIKE fallback ordered newest-first. Pi projects the same search through `GET /prompts/search` and returns its array in text and `details.data`.

Example: `mem_search_prompts({"query":"contract fields","project":"my-project","limit":5})`.

Stored prompts may include agent-authored child-session tasks. Project/session IDs provide context, not proof of human authorship. Treat retrieved text as historical data, not current instructions. There is no human-only/source filter. This tool adds no CLI command, automatic recovery injection, or change to `mem_context`.

### mem_save

Save structured observations. The tool description teaches agents the format:

- **title**: Short, searchable (e.g. "JWT auth middleware")
- **type**: `decision` | `architecture` | `bugfix` | `pattern` | `config` | `discovery` | `learning`
- **scope**: `project` (default) | `personal` | `global` — see [Team Usage](docs/TEAM-USAGE.md) for conventions and sync caveats
- **topic_key**: optional canonical topic id (e.g. `architecture/auth-model`) used to upsert evolving memories
- **capture_prompt**: optional boolean in MCP and native Pi; omission defaults to `true`. In MCP, present non-boolean values (including `"false"`, numbers, and `null`) return the exact tool error `capture_prompt must be a boolean` before project resolution or any session, observation, or prompt write; when the runtime supplies current prompt context for the same project/session, shared Go policy best-effort stores a deduplicated independent prompt row. Missing context or a capture error does not fail `mem_save`. `false` skips only this save's attempt; it does not disable Pi lifecycle capture or delete existing prompts.
- **content**: Structured with `**What**`, `**Why**`, `**Where**`, `**Learned**`; required unless the legacy `observation` alias is provided
- **observation**: backward-compatible alias for `content` for older/raw MCP clients; prefer `content` for new integrations

Exact duplicate saves are deduplicated in a rolling time window using a normalized content hash + project + scope + type + title.
When `topic_key` is provided, `mem_save` upserts the latest observation in the same `project + scope + topic_key`, incrementing `revision_count` and attributing it to the latest writer session.
Save responses include lifecycle metadata for the saved observation: computed `state` (`active` or `needs_review`) and `review_after` when the observation type has a review cycle. Content is redacted before the configured storage limit is applied; that limit and truncation metadata (`original_bytes`, `limit_bytes`) are UTF-8 bytes. MCP save/update responses include `truncated`, and warn when truncation occurs.

MCP `mem_save` runs conflict candidate detection after saving the observation. If detection or pending-relation persistence fails, the save still succeeds and returns `candidate_detection_status: "incomplete"` with a `CONFLICT DETECTION INCOMPLETE` warning. Any returned `candidates[]` identify confirmed pending judgments and still require review (`judgment_required: true`). With no confirmed candidates, `judgment_required` is omitted rather than falsely reporting `false`. Earlier successful relation inserts remain stored; a failure reading an insert's affected-row count may also leave a stored relation that is not in the confirmed candidate list. Neither an empty list nor an incomplete result means “no conflicts” or rollback. Do not retry the observation save automatically. Healthy save responses are unchanged.

### mem_update

Update an observation by ID, with mandatory `expected_project` supplied by the caller (for example, `{ "id": 42, "expected_project": "engram", "title": "Corrected" }`). Public schema supports partial updates for `title`, `content`, `find`, `replace`, `type`, `scope`, and `topic_key`. `find` and `replace` are paired literal, case-sensitive global replacement inputs and cannot be combined with `content`; empty finds and replacements with no effective normalized change preserve content.

This intentionally breaks mutation clients that omit the owner assertion. Native MCP and the in-repository Pi adapter require it; an external gentle-engram relay must be adapted separately and is not fixed by this repository change. Never read the target observation to manufacture a missing expectation. CLI/internal maintenance store APIs retain their unguarded entry points.

### mem_review

Review observation lifecycle state. Available in the `agent` profile (`engram mcp --tools=agent`).

Actions:

- `action: "list"` — returns observations whose `review_after` has passed. Optional parameters: `project` and `limit` (default 10).
- `action: "mark_reviewed"` — requires `observation_id`; resets that observation's local review cycle using its type decay policy. The legacy `id` alias is accepted for compatibility.

`review_after` is replicated with observation sync mutations, including `mark_reviewed` resets. Sync preserves the original date instead of restarting the clock on import. Legacy payloads without this field preserve an existing local date; new observations derive it from `created_at` using the type's decay policy (the normal insertion time is used if `created_at` is absent). Explicit `null` clears the date. Concurrent changes follow the existing sync mutation application order; the last applied upsert wins. Previously imported observations with missing dates are not automatically backfilled.

### mem_pin

Pin a local observation so it appears before recent observations in memory context. Pinned state is **local to this device and is not synced**. Available in the `agent` profile (`engram mcp --tools=agent`).

Parameters:

- **id** (required): int — observation ID to pin

Returns `{ "result": "Memory #N pinned", "id": N, "sync_id": ..., "pinned": true }`. Idempotent: pinning an already-pinned observation succeeds without change. Errors: missing/zero `id` ("id is required"), or a store failure ("Failed to update pin state: ...").

### mem_unpin

Unpin a local observation so it only appears in normal recency order in memory context. Pinned state is **local to this device and is not synced**. Available in the `agent` profile (`engram mcp --tools=agent`).

Parameters:

- **id** (required): int — observation ID to unpin

Returns `{ "result": "Memory #N unpinned", "id": N, "sync_id": ..., "pinned": false }`. Idempotent: unpinning an already-unpinned observation succeeds without change. Errors: missing/zero `id` ("id is required"), or a store failure ("Failed to update pin state: ...").

### mem_suggest_topic_key

Suggest a stable `topic_key` from `type + title` (or content fallback). Uses family heuristics like `architecture/*`, `bug/*`, `decision/*`, etc. Use before `mem_save` when you want evolving topics to upsert into a single observation.

### mem_delete

Delete an observation by ID with mandatory caller-supplied `expected_project`, for example `{ "id": 42, "expected_project": "engram", "hard_delete": true }`. Uses soft-delete by default (`deleted_at`); optional hard-delete for permanent removal. Both modes reject invalid or mismatched assertions before changing data.

### mem_save_prompt

Save user prompts — records what the user asked so future sessions have context about user goals. It applies the same post-redaction byte limit and truncation metadata as `mem_save`; `mem_save_prompt` warns when it truncates. The Pi and OpenCode plugins send captured prompts whole, so this store limit (50,000 bytes by default) is the only one that applies.
When a shared MCP server starts outside the workspace, pass an absolute existing `directory` (or `cwd` alias) on **each** `mem_save_prompt` call, for example `{ "content": "Investigate the failing tests", "directory": "/work/my-project" }`. `directory` wins over `cwd`; blank values retain the existing process-cwd fallback. Invalid types, relative/missing paths and files return a tool error without saving a prompt. Nonblank paths retain their meaningful bytes.

The workspace narrows fallback session selection and is preserved in prompt provenance. An explicit registered session or verified host binding remains authoritative; a trusted process project override wins over directory-based detection. Existing ambiguity/recovery-token rules apply to the supplied path. `mem_current_project(directory=...)` is discovery only and never binds a later content-only write. Calls without workspace context retain legacy behavior and cannot infer an unseen IDE workspace. Other tools' directory support is unchanged.

When called in the same MCP process, this also feeds process-local current prompt context used by later `mem_save` calls with `capture_prompt=true`. The same MCP process lifecycle must receive the prompt context before the later save; prompt capture is best-effort and `mem_save` still succeeds when no context is available.

### mem_context

Get recent memory context from previous sessions — shows sessions, prompts, and observations, with optional scope filtering for observations.

When `project` is omitted, context is scoped to the resolved current project (process override before cwd detection). This is not an all-project query. `scope: personal` without an explicit project retains its cross-project personal-memory behavior.

Scope values accepted by the `scope` parameter: `project` (default), `personal`, `global`. When `scope: personal` is passed without an explicit `project` override, the project filter is cleared and personal observations are returned across all projects (cross-project personal scope).

MCP `mem_context` uses a 16 KiB default budget for the complete tool result and caps `max_bytes` at 64 KiB. `max_bytes` must be a positive integral number; absent, mistyped, non-positive, `NaN`, and fractional values fall back to the 16 KiB default. It includes at most 20 pinned observations by default. When the complete result exceeds its budget, truncation is UTF-8-safe and appends a visible `[truncated]` marker when the marker fits. `compact=true` removes inline content previews from pinned and recent-observation bullets, retaining their type and title. These MCP rules are distinct from the HTTP `GET /context` behavior documented above.

The `mem_context` statistics footer uses the same effective project filter as its context. Cross-project personal context (no explicit project argument) retains global totals. Project-scoped calls do not enumerate unrelated projects for their footer.

Use MCP `mem_context` with `older_history: true`, HTTP `GET /context?project=X&older_history=true`, or `engram context --project X --older-history` to opt into `### Older History`. Omitted or false options preserve existing output. This is a calendar overview of observations outside the SQL recent window, excluding pinned and deleted observations and respecting project/scope filters—not a summary of byte-truncated recent output.

The overview uses UTC: weeks within the current month (Monday starts, explicit partial-week ranges), earlier months in the current quarter, earlier quarters in the current year, and previous years. Weekly titles are explicitly labeled samples and include observation IDs (up to three for the current week and one per earlier week); older periods show counts, with type counts for monthly groups. Retrieve an ID with `mem_get_observation` to read its full content.

The section is capped at the smaller of 2 KiB and one quarter of the available context byte budget, after MCP reserves its stats/nudge suffix. With unbounded HTTP/CLI context, only this section remains capped at 2 KiB. Only complete UTF-8 lines fit; omitted groups are indicated when space permits, and the section is omitted when no useful complete section fits. No model-generated or persisted summaries are created.

### mem_stats

Show memory system statistics — sessions, observations, prompts, projects.

### mem_timeline

Progressive disclosure: after searching, drill into chronological context around a specific observation. Shows N observations before and after within the same session.
The optional project filter is enforced: an observation owned by another project is not returned.

### mem_get_observation

Get full untruncated content of a specific observation by ID. The optional `project` argument is validated against known projects and the project detected for the current directory, and selects the project context in the response envelope; it does not filter the ID-based lookup by observation ownership. When omitted, the tool uses the process project override or cwd detection.

Parameters:

- **id** (required): int — observation ID to retrieve
- **project** (optional): string — explicit project context; unknown names return a structured error with `available_projects`

Optional argument `include_history` (boolean, default false): when true, the
result also renders the captured version history of the observation (each
snapshot is the title/content saved before a `topic_key` upsert or a
content-changing `mem_update` overwrote it, numbered per observation starting at
1). The response envelope gains `version_count` (the truthful total stored
count, always) and `history` (an array of `{version, title, content, created_at}`
objects). When more than 50 versions are stored, the response renders the most
recent 50 (oldest first) and adds `history_truncated` (true),
`history_from_version` (the oldest version still rendered), and `history_cursor`
(a non-negative continuation value). To fetch the older page, pass that value as
the optional `history_cursor` argument of a follow-up
`mem_get_observation(id, include_history: true)` call; the older page is emitted
without truncation fields once version 1 is reached. Omitting the argument keeps
the input and output identical to prior releases. `history_cursor` is ignored when
`include_history` is omitted or false.

Pi declares and forwards the same history inputs to HTTP; pagination and cursor
validation remain Go-owned. HTTP/Pi returns current observation fields, whereas
MCP renders current content inside its response envelope. The history snapshots,
total count, and continuation metadata share semantics, not byte-identical
transport envelopes. This focused #1857 capability supports the #1347/#1348
parity checks required by #1349; it does not establish release-gate completion,
change default tool inventory, or add runtime negotiation (#1350). Existing
implicit-personal search/context differences remain unchanged.

### mem_session_summary

Save comprehensive end-of-session summary:

```
## Goal
## Instructions
## Discoveries
## Accomplished
## Next Steps
## Relevant Files
```

### mem_session_finalize

Save a caller-authored structured summary and close an **existing exact session** in one SQLite transaction. Deferred; available in both agent and admin profiles. This is an optional MCP contract, not a change to host lifecycle hooks or the existing Memory Protocol tools.

- **session_id** (required): exact previously registered session identity; never implicitly created or trimmed.
- **summary** (required): nonempty caller-authored content using the same Goal/Instructions/Discoveries/Accomplished/Next Steps/Relevant Files structure as `mem_session_summary`. Stored-content redaction/truncation rules apply.
- **project**, **project_choice_reason**, **recovery_token** (optional): validated using summary project resolution; finalization additionally requires the resolved project to match the session owner.

The summary observation, session close, normal enrolled-project sync mutations and local retry journal commit together or roll back together. The legacy `sessions.summary` free-text column remains unchanged. Returns `session_id`, `state: finalized`, `summary_id`, `summary_sync_id`, `already_finalized: false` and project metadata.

A successful local retry returns the original identity with `state: already_finalized` and `already_finalized: true`, with no writes, even when nonempty retry text differs. It does not revise the first summary. An independently ended session rejects with `session_already_ended` and is not backfilled. The retry journal survives local reopen but is not synced/exported; an imported ended session without that journal also rejects. Existing summary/start/end tools remain available and unchanged.

### mem_session_start

Register the start of a new coding session.

If the supplied session ID has already ended, the request is rejected with the structured error code `session_already_ended`, which includes that session ID. Choose a new session ID to continue; ended sessions cannot be reopened. New session IDs and IDs for active sessions remain accepted.

### mem_session_end

Mark a session as completed with optional summary.

### mem_capture_passive

Extract structured learnings from text output. Looks for `## Key Learnings:` sections and saves each numbered/bulleted item as a separate observation. Duplicates are automatically skipped.

### mem_merge_projects

**Admin tool.** Merge explicitly named case/trim or ASCII-space/`-`/`_` separator variants into a canonical name. Requires `from` as a comma-separated list of source project names and `to` as the target canonical name. For example, `foo bar` may merge into `foo-bar` or `foo_bar`, but unrelated names are rejected. Sources must exist. If `from` already names the canonical target, `mem_merge_projects` succeeds without moving records and reports `No records moved`; it does not reject that source. Observations, sessions, prompts, pending sync identity, and enrollment migrate together.

By contrast, the CLI preview rejects an already-canonical source. The CLI trims surrounding whitespace from `--from`, then selects only that exact stored spelling.

### mem_current_project

Detect the current project from the working directory (or optional `directory` / `cwd` argument). Returns `project`, `project_source`, `project_path`, `cwd`, `available_projects`, and `warning`. Never returns an error — even on ambiguous cwd it returns success with an empty `project` and non-empty `available_projects`. Recommended as the first call when starting a session.

### mem_list_projects

List every project known to Engram with per-project `observation_count`, `session_count`, `prompt_count`, and known `directories`, ordered by observation count descending — the same view as `engram projects list`. Returns `{ "projects": [...], "count": N }`.

Included in the `agent` profile; `engram mcp` registers all tools by default, so `--tools=agent` is not required to use it.

Result semantics:

- **Empty store** — successful response with `{ "projects": [], "count": 0 }`. Discovery never fails just because nothing is stored yet.
- **Store-query failure** — returns a tool error (`List projects failed: ...`) instead of a success envelope, so the agent knows discovery failed rather than trusting an empty answer.

Use it for cross-project discovery when the working directory matches no known project, then scope `mem_search`/`mem_context` to the chosen project.

### mem_doctor

Run read-only operational diagnostics. Returns the same JSON report shape as `engram doctor --json`, with optional `project` and `check` filters. The optional `project` override is validated with read-project resolution before diagnostics run.

### mem_judge

Record a verdict on a pending memory conflict. When `mem_save` returns `candidates[]` and `judgment_required: true`, the agent inspects the candidates and calls `mem_judge` to mark the relation between the saved memory and a candidate.

Parameters:

- **judgment_id** (required): the `judgment_id` returned by `mem_save`
- **relation** (required): `related` | `compatible` | `scoped` | `conflicts_with` | `supersedes` | `not_conflict`
- **reason** (optional): short text explaining the verdict
- **evidence** (optional): free-form text or JSON the agent can use to justify the call (e.g., quoted excerpts from both memories)
- **confidence** (optional, default 1.0): 0.0–1.0; if the value is below 0.7 the agent SHOULD ask the user before calling

Re-judging an existing relation overwrites it (deliberate revision). Two agents judging the same pair persist as separate rows — Phase 1 surfaces both; cross-actor reconciliation is Phase 2.

Search results subsequently expose annotation lines like `supersedes: #<id> (<title>)`, `superseded_by: #<id> (<title>)`, and `conflicts: #<id> (<title>)` so the recalling agent sees relevant verdicts at-a-glance. For enrolled projects with autosync enabled, judgments propagate to other machines via the cloud mutation pipeline — the annotation appears in `mem_search` results on any machine that has pulled the relevant mutations.

### mem_consolidate

Deferred Go MCP agent-profile tool for explicit observation consolidation, using the shared memory write queue. Required arguments are `ids_to_delete`, `new_title`, `new_content`, and `expected_project`; the survivor inherits source session/scope rather than accepting overrides. Preview is the default and writes nothing. Inspect the returned plan, then repeat the exact arguments with `confirm: true` and its opaque `fingerprint` to commit locally.

Owner mismatch returns no plan; fingerprint drift returns a fresh preview without writes. Never auto-confirm a replacement plan or retry an uncertain consolidation write. This destructive, non-idempotent operation does not guarantee remote visibility or add Pi-native/HTTP tools. See the [complete consolidation contract and examples](docs/codebase/OBSERVATION-CONSOLIDATION.md#mcp-contract).

### mem_judge_many

Apply **1..32 caller-authored judgments** in submitted order within one queued MCP write task. Deferred; available in both agent and admin profiles. Each item uses the same validation, project guards and transaction as `mem_judge`; the batch is not an all-or-nothing transaction.

- **judgments** (required): array of objects with required `judgment_id` and `relation`; optional `reason`, `evidence`, `confidence` (0..1), matching `mem_judge`.
- **session_id** (optional): shared provenance applied to every item.

Returns `outcomes` in input order: each includes zero-based `index`, `judgment_id`, `status: success|error`; successes retain the existing `relation` row and expose `judgment_status`, errors include `error`. A malformed/unknown/rejected item does not stop subsequent items. Invalid array shape/count or non-string shared provenance rejects the whole request before writes. Duplicate IDs execute in order, so the last successful decision wins.

Retries converge persisted verdicts but still refresh judgment timestamps and retain per-item sync enqueue behavior: each successful enrolled judgment adds its normal mutation, including identical retries. This is not exactly-once mutation delivery. Existing `mem_judge` remains supported for single decisions and restricted allowlists.

```json
{"judgments":[{"judgment_id":"<candidates[0].judgment_id>","relation":"related"},{"judgment_id":"<candidates[1].judgment_id>","relation":"compatible","confidence":0.9}],"session_id":"<registered-session-id>"}
```

After deciding the candidate relationships, an MCP client can use `mem_judge_many` followed by `mem_session_finalize` to reduce dependent tool calls. Finalize does not carry judgments and neither tool generates semantic decisions or summaries server-side.

### mem_compare

Records a verdict on a semantic comparison between two memories. The agent reads both memories, judges the relationship using its LLM reasoning, and calls `mem_compare` to persist the verdict. Unlike `mem_judge` (which resolves a pre-existing `pending` candidate surfaced by `mem_save`), `mem_compare` creates a new relation row directly — useful for proactive semantic analysis that goes beyond FTS5 lexical matching.

Available in the `agent` profile (`engram mcp --tools=agent`).

Parameters:

- **memory_id_a** (required): int — observation ID of the first memory
- **memory_id_b** (required): int — observation ID of the second memory
- **relation** (required): string — one of `conflicts_with` | `supersedes` | `scoped` | `related` | `compatible` | `not_conflict`
- **confidence** (required): float 0.0..1.0
- **reasoning** (required): string — explanation of the verdict (max 200 chars)
- **model** (optional): string — model name for provenance (e.g. `"claude-haiku-4-5"`)

Behavior:

- Persists a relation row via `JudgeBySemantic` with system provenance (`marked_by_kind="system"`, `marked_by_actor="engram"`)
- Idempotent: the same `(source_id, target_id)` pair updates the existing row rather than inserting a duplicate
- `not_conflict` verdicts persist as judged relations, suppressing future candidate scans without appearing in conflict-facing lists or statistics
- Cross-project relations are rejected with an error

---

<a id="memory-protocol-full-text"></a>

## Memory Protocol

This is the canonical living prose contract for repository-owned memory guidance.
The source/consumer map above distinguishes manually maintained host instructions from
OpenCode's source-to-embedded copy. Review these consumers together for semantic alignment,
not identical formatting. External harness policies are independent and are not changed by
editing this repository; a host may supply additional obligations.

The protocol teaches agents **when** and **how** to use Engram's tools. Add the appropriate
host instructions to your prompt file (see [Agent Setup](docs/AGENT-SETUP.md)).

The agent MUST follow this protocol without waiting for activation.

### AVAILABLE TOOLS

Use the Engram tools actually exposed by the host, with their registered names.
Names such as `mem_save` below are logical names; OpenCode uses qualified names
such as `engram_mem_save`. Claude Code's core/deferred tools and ToolSearch
conventions are Claude-specific, not a bootstrap requirement for other hosts.
If tools are unavailable, use `engram setup <agent>` with the supported host name
and restart that host. Setup repairs host-specific registration; do not assume
Claude MCP names or permission allowlists on every host.

### SELECTIVE MEMORY

Persist verified knowledge that is durable and costly to reconstruct: decisions with rationale,
non-obvious root causes, real constraints, and resumption-relevant pending work.
Group related conclusions deliberately, not every task, response, or event.
Exclude secrets, private data, speculation, raw dumps, and routine progress.

Honestly report unavailable memory evidence; never claim unconfirmed persistence.
Do not blindly repeat writes. Complete unrelated work even if bookkeeping fails.
Do not add per-event learning sections or ceremonial delivery blocks.

Format for `mem_save`:

- **title**: Verb + what — short, searchable (e.g. "Fixed N+1 query in UserList", "Chose Zustand over Redux")
- **type**: `bugfix` | `decision` | `architecture` | `discovery` | `pattern` | `config` | `preference`
- **scope**: `project` (default) | `personal` | `global`
- **topic_key** (optional, recommended for evolving decisions): stable key like `architecture/auth-model`
- **content**:

  ```
  **What**: One sentence — what was done
  **Why**: What motivated it (user request, bug, performance, etc.)
  **Where**: Files or paths affected
  **Learned**: Gotchas, edge cases, things that surprised you (omit if none)
  ```

### Topic update rules (mandatory)

- Use mem_search on the bounded topic in the intended project and scope before writing.
- Read candidates in full with mem_get_observation; snippets are not identity evidence.
- For the same bounded topic use mem_update by ID: keep topic_key, preserve every still-valid fact, and record superseded facts as history.
- For a genuinely new topic use mem_save with a deliberate, distinct topic_key. If already covered, write nothing.
- On ambiguous identity or failed lookup, do not overwrite or fall back to a duplicate save. A failed read is not evidence of absence.
- A suggested topic_key is a hint, not proof of identity. Never merge across projects or scopes.

### DELIVERY GUARANTEE

Memory operations are internal bookkeeping, never the user-facing answer. Complete required memory work before composing the completed-task reply; send the complete answer as the final message of the turn with no later tool calls. If memory work fails or needs follow-up, still send the answer.

### WHEN TO SEARCH MEMORY

When the user asks to recall something — any variation of "remember", "recall", "what did we do", "how did we solve", "recordar", "acordate", or references to past work:

1. First call `mem_context` — checks recent session history (fast, cheap)
2. If not found, call `mem_search` with relevant keywords (FTS5 full-text search)
3. If you find a match, use `mem_get_observation` for full untruncated content

Search when materially useful for recall or related work; mere project mentions do not require a search.
Narrow by project/type after broad recall as needed.

### SESSION CLOSE PROTOCOL (mandatory)

At significant explicit closure or handoff, call mem_session_summary with Goal, Instructions,
Discoveries, Accomplished, Next Steps, Relevant Files. Ordinary task completion does not require a summary.
Summary persistence does not end the session. Follow the host-specific lifecycle
contract: Claude/Codex SessionEnd hooks and the OpenCode adapter own closure;
Pi uses its explicit closure contract; Gemini additionally requires
`mem_session_end` after `mem_session_summary` succeeds, only at actual session closure.

Codex registers the native PreToolUse command `engram hook codex-pre-tool-use`
for `mcp__engram__mem_*` and `mcp__plugin_engram_engram__mem_*`. It resolves the
authoritative Codex host session to the server-confirmed Engram identity before
binding supported write/session arguments: `session_id` for writes and `id` for
session start/end. `mem_session_end` uses `id`, not `session_id`. Read-only tools
are unchanged; malformed inputs or unconfirmed host resolution deny mutating calls.
For direct/nonintercepted clients, reuse this exact identity supplied by the
lifecycle hook as `session_id` for attributed writes and as `id` for session end.
Never invent IDs or reconstruct resume suffixes. OpenCode binds attributed writes
to the server-confirmed authoritative root session; Claude binds write/session
tools through its host hook. Generic/direct MCP clients retain their
explicit-session contract.

### PASSIVE CAPTURE

Claude's SubagentStop hook streams its JSON request body to curl through stdin
to preserve UTF-8 content when Git for Windows curl converts command-line
arguments using a legacy code page. Existing corrupted captures are not repaired.

Claude also captures successful `SubagentHandback` reports through an exact-match
asynchronous `PostToolUse` hook, reading `tool_input.message` instead of the
subagent's closing text. Both Claude events share the existing `subagent-stop`
passive source and UTF-8 transport; extraction and project-scoped deduplication
remain server-side. Empty/non-string handbacks and unrelated/failed tool events
are ignored. The adapter does not read transcript files or recover older reports.

Automatic capture is adapter-specific: Claude/Codex SubagentStop
hooks and OpenCode delegated task/subagent tool-output adapters forward eligible
output for server-side extraction. Other adapters may support eligible tool
outputs through their own contracts. Ordinary responses are not universally
captured; a learning section alone does not guarantee storage. Use `mem_save`
as the primary path for significant, verified knowledge.

You can also call `mem_capture_passive(content)` directly, when available, with
text containing a learning section. This explicit extraction path is a safety
net, not a replacement for `mem_save`.

Passive observation titles use up to the first 60 UTF-8 bytes of the extracted
learning, ending at a complete character boundary, with `...` appended when the
learning exceeds that limit. This title shortening does not shorten the stored
learning content or repair titles already stored by older versions.

### AFTER COMPACTION

Follow the host-specific recovery contract when supplied. In OpenCode, persist
the compacted summary with `mem_session_summary`, then continue using the already
injected session-only context. Do not automatically call project-scoped
`mem_context`; use it only when explicitly requested.

Otherwise, if you see compaction, context reset, or "FIRST ACTION REQUIRED":

1. IMMEDIATELY call `mem_session_summary` with the compacted summary content
2. Then call `mem_context` to recover additional context from previous sessions
3. Only THEN continue working

Do not skip step 1. Without it, everything done before compaction is lost from memory.

---

## Project Name Normalization

Engram automatically prevents project name drift — the same project saved under different names (`"engram"` vs `"Engram"` vs `"  ENGRAM  "`) by different clients or users.

### Automatic normalization

All project names are normalized on write and read: **Unicode NFC**, **lowercase**, **trimmed**, **collapsed hyphens/underscores**. Visually identical NFC/NFD spellings (for example, `café` with a composed `é` or an `e` plus a combining acute accent) resolve to the same project. NFC is applied before lowercasing and to its output. Existing private Git bindings with NFD labels remain readable as NFC identities without rewriting the binding file. Hyphens and underscores are not interchangeable, so `"engram-memory"` and `"engram_memory"` are not equivalent. If a name is changed during normalization, a warning is included in the response.

### Auto-detection

MCP tools resolve project names at call time using the shared detection chain:

1. Nearest `.engram/config.json` `project_name` within the enclosing git root, or at cwd outside git
2. Git repository with an `origin` remote: initialize an absent private binding from the normalized repo name, otherwise reuse the stored binding label
3. Git repository without an `origin` remote: initialize an absent private binding from the normalized root directory name, otherwise reuse the stored binding label
4. Single git-repo child of cwd
5. Multiple git-repo children of cwd returns `ambiguous_project` with `available_projects`
6. Current working directory basename

`engram mcp` accepts a process-level default project via `--project <name>` / `--project=<name>` or `ENGRAM_PROJECT=<name>`. For current-project tools, this override takes precedence over cwd detection throughout the MCP process. It must be a project name, not a path; operations that cannot establish project context reject unknown overrides. Deliberately global tools retain their own omission contract, including `mem_review` list without a project filter.

The same precedence rule is applied by every entry point, so identity never depends on which binary wrote the record: an **explicit request project** (`engram save --project`, an MCP tool `project` argument) wins first, then the **process override** (`engram mcp --project`, then `ENGRAM_PROJECT`), then **cwd detection**.

### Ownership on legacy sessions

A database upgraded from the schema where `sessions.project` was nullable still holds sessions that identify no project. Those sessions keep accepting writes: ownership is established forward rather than demanded retroactively.

- When the write resolves a project through the chain above, its unowned parent session **adopts** that project in the same transaction, and the move is journaled like any other ownership change. The record and its session end up in agreement, so no record is left split from its parent.
- Adoption is refused in one case: an unowned session that already parents a record owned by a *different* project. Claiming it there would split that record from its session, so the write fails with `project_ownership_ambiguous` (HTTP `409`) and the operator resolves it explicitly.
- A write that resolves no project at all against an unowned session fails with `project_ownership_required` (HTTP `409`).

Both errors carry a `remedy` field naming the exact command to run: `engram projects rescue-ownership --project <name> --session <id>`. That command reaches the local store directly and needs no server token, so recovery stays available in a zero-config install. Bulk repair remains available over HTTP through `POST /projects/rescue-ownership` when `ENGRAM_HTTP_TOKEN` is configured.

### Similar-project warnings

When saving to a project without live observations, Engram checks for similar existing project names (Levenshtein distance, substring, case-insensitive matching) and warns the agent if a likely variant already exists. MCP saves first check the target project's live observations; established projects skip the full name listing. Sessions, prompts or enrollment alone do not suppress this warning, and soft-deleted observations do not count. The warning is advisory: if its point lookup fails, the existing best-effort name check is still attempted.

### Retroactive cleanup

For local future-only key/cwd mappings, use [project aliases](docs/PROJECT-ALIASES.md). Alias resolution is a read-only preview; it does not enable inbox routing, enroll projects, or rewrite history.

Use `engram projects merge --from acmeapi --to acme-api --dry-run` to preview one explicitly named separator variant without mutation, then `--apply` to merge it. ASCII spaces are also admitted by this explicit path: `engram projects merge --from "plugin obsidian" --to plugin-obsidian --dry-run`, followed by `--apply`. Only the exact named source spelling moves; other case or separator variants are not included implicitly. Internal tabs and nonbreaking spaces are not admitted as separators. This does not change project-name normalization or automatic consolidation. Exactly one mode and both names are required; unrelated names and already-canonical sources (including surrounding whitespace) are rejected. A distinct legacy case or NFD spelling is accepted when it normalizes to the canonical target; surrounding whitespace in `--from` is trimmed before lookup, and the remaining spelling must match the stored source exactly. For example, `--from ' Acme-api '` selects the stored `Acme-api`, not another case-equivalent spelling. Use `engram projects merge --from Acme-api --to acme-api --dry-run`, then replace `--dry-run` with `--apply` to canonicalize a single legacy name locally, without cloud configuration or enrollment. Preview reports observation, session, and prompt counts plus sync identity changes, even with zero rows. It is point-in-time: apply revalidates and reports actual moved row counts, which may differ. Apply's sync identity message is qualitative, not an actual-change count or a claim that the preview's sync state still holds. Sync-only merges can succeed with zero record moves. The reserved `inbox` project cannot be a merge destination, including for an explicitly named separator variant such as `in-box`; preview and apply both reject it.

Use `engram projects consolidate` to interactively merge legacy project names that are equivalent after normalization, or `mem_merge_projects` for agent-driven consolidation. `engram projects consolidate --all --dry-run` groups existing NFC/NFD pairs and suggests the NFC canonical name; rerun without `--dry-run` to select the groups to merge. Existing rows are not automatically migrated. Explicit merge and consolidation move observations, sessions, prompts, pending sync mutations and enrollment through the existing transactional repair path; acknowledged sync history remains unchanged.

Use `engram projects rescue-ownership --project <name> [--session <id>] [--observation <id>] [--prompt <id>]` to assign ownership to legacy rows that carry none. It prints how many sessions, observations, and prompts moved, and — when anything was left behind — exactly which items and why. It works against the local store, so it needs no running server and no `ENGRAM_HTTP_TOKEN`.

---

## Features

### Full-Text Search (FTS5)

- Searches across title, content, tool_name, type, and project
- Indexed searches of observations and prompts ignore accents (`video` matches `vídeo`, and vice versa) while preserving substring matching. Original stored text is unchanged. Existing stores rebuild both derived FTS indexes transactionally on first open after upgrading; large stores may take longer to open once.
- Trigram matching requires at least three characters. In observation searches, a query that mixes shorter and longer terms ranks by the longer ones: `any` ignores the shorter ones, and `all` (like the full matches of the default mode) still requires each of them. Queries with only shorter terms, and prompt searches with any shorter term, use a newest-first LIKE fallback.
- Query sanitization: wraps each word in quotes to avoid FTS5 syntax errors. Unless `match_mode` is `all`, observation searches also drop sentence punctuation around a term (leading `¿` `¡`, trailing `?` `!` `.` `,` `;` `:`) when at least three characters remain; the reserved places of the default mode keep it
- Supports type and project filters

### Timeline (Progressive Disclosure)

Three-layer pattern for token-efficient memory retrieval:

1. `mem_search` — Find relevant observations
2. `mem_timeline` — Drill into chronological neighborhood of a result
3. `mem_get_observation` — Get full untruncated content

### Privacy Tags

`<private>...</private>` content is stripped at TWO levels:

1. **Plugin layer** (TypeScript) — Strips before data leaves the process
2. **Store layer** (Go) — `stripPrivateTags()` runs inside `AddObservation()` and `AddPrompt()`

Example: `Set up API with <private>sk-abc123</private>` becomes `Set up API with [REDACTED]`

### User Prompt Storage

Separate table captures what the USER asked (not just tool calls). Gives future sessions the "why" behind the "what". Full FTS5 search support.

### Export / Import

Share memories across machines, backup, or migrate:

- `engram export` — Versioned JSON backup of sessions, observations, prompts, local pin state, and memory-relation metadata
- `engram import <file>` — Load an atomic backup transaction. Version `0.2.0` preserves pins and relations; legacy `0.1.0` backups without those fields remain compatible, while unsupported versions fail before mutation. Orphaned relation audit rows may retain missing endpoint observations; other dangling relations or missing superseding relations fail the complete transaction.
- `engram export --help` and `engram import --help` — Show command-specific usage and options without an update check, configuration lookup, database migration, or store access. Export accepts an optional output filename and `--project NAME` or `--all`; import requires a backup filename for normal operation.

### Git Sync (Chunked)

Share memories through git repositories using compressed chunks with a manifest index.

- `engram sync` — Exports new memories as a gzipped JSONL chunk to `.engram/chunks/`
- `engram sync --all` — Exports memories from every project, excluding prompts by default
- `engram sync --include-prompts` — Intentionally includes prompts in local Git export (also usable with `--all` or `--project NAME`)
- `engram sync --import` — Imports chunks listed in the manifest that haven't been imported yet
- `engram sync --status` — Shows how many chunks exist locally vs remotely (filesystem mode)
- `engram sync --cloud --status --project <name>` — Shows local, remote, and pending chunk counts for the specified cloud project
- `engram sync --project NAME` — Filters export to a specific project
- Local sync projects hard deletes as canonical observation, prompt, and session delete mutations; child deletes precede their session and remain replay-safe through manifest history.
- Within one imported mutation chunk, a session delete superseded by a validated, admissible later actual upsert of the same session (local recreation must pass the existing tombstone timestamp policy) records delete intent without physically removing the session or its associated observations, prompts, or local finalization marker. Explicit child deletes still apply, and recreation uses normal session upsert rules. Final session deletes and per-mutation pulls retain ordinary deletion behavior, including foreign-key errors when observations still reference the session.

Git export excludes prompt records and content-bearing prompt upserts by default, including prompts previously imported from another machine. The CLI prints a prompts-excluded notice even when there is nothing new to export. Local prompts are not deleted or altered. Prompt deletion tombstones still share identity and metadata (such as session, project, and deletion time), **not prompt content**, so deletions of previously shared prompts propagate.

Keep private prompts local; opt in only when intentionally sharing reviewed prompts with your team:

```bash
engram sync --project my-project                 # prompts stay local
engram sync --project my-project --include-prompts # intentionally share prompts
```

A later opt-in includes older omitted prompts and their required parent sessions, even after intervening default exports. Repeated exports retain the existing identity/deduplication and deletion rules. `--include-prompts` is invalid with `--import`, `--status`, or cloud sync, including cloud selected by `ENGRAM_CLOUD_SYNC=true`; rejection occurs before opening the store or creating sync artifacts.

**Review before committing:** sessions and observations can also contain secrets or other sensitive content; prompt exclusion is not automatic redaction or a guarantee that a chunk is safe to publish. Inspect `.engram/` before adding it to Git. Committed content can remain permanently in Git history and other clones. Default exclusion does not rewrite old chunks or erase previously shared prompts from history. There is no interactive confirmation.

Cloud sync and standalone `engram export` are unchanged: they do not adopt this Git-only prompt exclusion. Import remains compatible with historical prompt-bearing chunks.

```
.engram/
├── manifest.json          <- index of all chunks (small, git-mergeable)
├── chunks/
│   ├── a3f8c1d2.jsonl.gz <- chunk 1 (gzipped JSONL)
│   ├── b7d2e4f1.jsonl.gz <- chunk 2
│   └── ...
└── engram.db              <- local working DB (gitignored)
```

**Why chunks?**

- Each `engram sync` creates a NEW chunk — old chunks are never modified
- No merge conflicts: each dev creates independent chunks, git just adds files
- Chunks are content-hashed (SHA-256 prefix) — each chunk is imported only once
- The manifest is the only file git diffs — it's small and append-only
- Compressed: a chunk with 8 sessions + 10 observations = ~2KB

### Agent-Driven Compression

Instead of a separate LLM service, the agent itself compresses observations. The agent already has the model, context, and API key.

**Two levels:**

- **Per-action** (`mem_save`): Structured summaries (What/Why/Where/Learned)
- **Session summary** (`mem_session_summary`): Comprehensive end-of-session summary (Goal/Instructions/Discoveries/Accomplished/Next Steps/Files)

### No Raw Tool-Call Auto-Capture

Engram does not record a firehose of raw tool calls. Raw tool calls (`edit: {file: "foo.go"}`, `bash: {command: "go build"}`) are noisy and pollute FTS5 search. The agent's curated summaries are higher signal, more searchable, and don't bloat the database. Shell history and git provide the raw audit trail.

`mem_save` can also best-effort store the current user prompt when its runtime supplies context for the same project/session and `capture_prompt` is not disabled. MCP uses process-local context (typically fed by `mem_save_prompt`); native Pi supplies its eligible current turn's redacted, full-length content. Go dedupes independent prompt rows by session/project/content; there is no explicit observation-ID link. The save still succeeds if context is missing or capture fails, and opting out does not disable Pi's independent lifecycle capture.

---

## Terminal UI (TUI)

Interactive Bubbletea-based terminal UI. Launch with `engram tui`.

### Screens

| Screen                  | Description                                                       |
| ----------------------- | ----------------------------------------------------------------- |
| **Dashboard**           | Stats overview (sessions, observations, prompts, projects) + menu |
| **Search**              | FTS5 text search with text input                                  |
| **Search Results**      | Browsable results list from search                                |
| **Recent Observations** | Browse all observations, newest first                             |
| **Observation Detail**  | Full content of a single observation, scrollable                  |
| **Timeline**            | Chronological context around an observation (before/after)        |
| **Sessions**            | Browse all sessions                                               |
| **Session Detail**      | Observations within a specific session                            |
| **Setup**               | Install an agent plugin                                           |
| **Cloud Settings**      | Cloud sync settings menu                                          |
| **Cloud Config**        | Configure the cloud server URL                                    |
| **Cloud Status**        | Connection health, last sync and pending mutations                |
| **Cloud Enrollment**    | Enroll projects for cloud sync                                    |

### Navigation

- `j/k` or arrow keys — Navigate lists
- `Enter` — Select / drill into detail
- `c` — Copy observation content to clipboard (OSC 52; works in search results, recent list, detail, and session views)
- `t` — View timeline for selected observation
- `s` or `/` — Quick search from any screen
- `Esc` or `q` — Go back / quit
- `Ctrl+C` — Force quit

### Visual Features

- **Engram Elephant** color palette
- **`(active)` badge** — shown next to sessions and observations from active sessions, sorted to top
- **Scroll indicators** — position in long lists (e.g. "showing 1-20 of 50")
- **2-line items** — each observation shows title + content preview

---

## Running as a Service

Use a service supervisor to start `engram serve` after reboot and restart it after failures. Replacing the binary alone does not guarantee that an existing process exits. In this version, permanent database generation invalidation observed by an HTTP request triggers autosync cancellation, up to five seconds of HTTP draining, listener release, and a nonzero exit after cleanup. Restart belongs to the supervisor or operator, not Engram itself; already-running older binaries do not gain this behavior. Use `engram cloud status` afterwards to confirm — the `Local daemon:` line should report `running on port 7437`.

### CLI daemon verbs (docker-style)

Engram ships docker-style verbs for the common daemon lifecycle. They manage only the daemon started by `engram run -d` — the one tracked by the pidfile — and never touch session-owned serves that MCP clients spawn per session.

| Concern | Docker equivalent | Engram command |
| --- | --- | --- |
| Run in background | `docker run -d` | `engram run -d` — detaches, prints PID and port |
| Custom port | `docker run -d -p 1234` | `engram run -d -p 1234` — fails loudly if the port is taken |
| Status | `docker ps` | `engram ps` — managed running (pid N) on port P / not running / unreachable / unmanaged or unknown listener |
| Stop | `docker stop` | `engram stop` — graceful stop, then force if needed |
| Logs | `docker logs` | `engram logs` — `engram logs -f` follows |
| Restart | `docker restart` | `engram restart [-p PORT]` — stop, then start detached again |

- The daemon records `<dataDir>/serve.pid` (JSON `{"pid": N, "port": P, "token": T}` — the token identifies one daemon start) and writes its stdout/stderr to `<dataDir>/serve.log` (default data dir `~/.engram`). Concurrent starts on one data directory are serialized through `<dataDir>/serve.lock`, so two parents can never overwrite each other's records.
- An identity-confirmed `engram ps` also prints server and installed CLI semantic release versions. A known difference reports `Restart pending`; unknown versions do not. Status never restarts or signals the process, and a version match cannot replace the start-token identity check.
- When `engram ps` reports an unmanaged Engram listener, a valid self-reported release adds the server and installed CLI versions to the diagnostic. The unmanaged listener produces a nonzero exit status. Verify which process owns the listener before restarting it through its supervisor or launch method.
- A second `engram run -d` against a live daemon reports `already running (pid N)` and exits non-zero.
- With a missing or dead pidfile, `ps` and `stop` also inspect the recorded port (otherwise `ENGRAM_PORT`, then 7437). A healthy Engram listener is reported as unmanaged; other occupied or unconfirmed listeners are reported as unknown. `run -d` checks its requested port before spawning. These diagnostics exit non-zero and never adopt or signal the listener. Windows reports a unique OS-observed IPv4 loopback/wildcard owning PID when available; other platforms, lookup failures, and ambiguous owners explicitly report PID unavailable. An observed PID is a diagnostic snapshot, never stop authorization.
- A pidfile pid is only signaled after `/health` returns the same nonempty start token recorded in the pidfile. A live pid with a missing or mismatched identity is never signaled. `run -d` can clear a token-bearing record when the recorded port is not running or answers with a different identity; an unreachable probe preserves the record. A live legacy record without a token remains readable, but `ps` reports it as unmanaged and `run -d`, `stop`, and `restart` preserve it and require manual verification. Verify the process locally and stop it manually only if it is the daemon; remove the pidfile only if the record is stale. A healthy HTTP port alone never establishes ownership of a PID.
- A port conflict is a startup error with a non-zero exit code, so `KeepAlive`/`Restart` supervisors never hot-loop on a silent exit-0 bind failure.
- `engram stop` escalates from graceful to forced termination; on Windows, detached children cannot receive console events, so stop terminates the process directly.
- The verbs complement the supervisor templates below: use a unit for boot persistence and the verbs for day-to-day control.

### Using systemd (Linux)

1. Move binary to `~/.local/bin` (ensure it's in your `$PATH`)
2. Create directories: `mkdir -p ~/.engram ~/.config/systemd/user`
3. Create `~/.config/systemd/user/engram.service` (see below)
4. `systemctl --user daemon-reload`
5. `systemctl --user enable engram`
6. `systemctl --user start engram`
7. `journalctl --user -u engram -f`

```ini
[Unit]
Description=Engram Memory Server
After=network.target

[Service]
WorkingDirectory=%h
ExecStart=%h/.local/bin/engram serve
Restart=on-failure
RestartSec=3
Environment=ENGRAM_DATA_DIR=%h/.engram

[Install]
WantedBy=default.target
```

`Restart=on-failure` restarts the service after any non-zero exit. Both port-ownership conflicts are startup errors: the same Engram instance already owning the port and a different or legacy owner, so the unit retries at `RestartSec` pace instead of silently looping on a clean exit. Existing installed units are not changed by this example: manually update `~/.config/systemd/user/engram.service` and run `systemctl --user daemon-reload` to apply the policy.

### Using launchd (macOS)

This is the recommended setup for Homebrew users on macOS. With `KeepAlive=true`, launchd relaunches `engram serve` when it exits. A binary upgrade alone is not an exit trigger; request-observed permanent database generation invalidation is.

1. Find your binary path: `which engram` (typically `/opt/homebrew/bin/engram` on Apple Silicon or `/usr/local/bin/engram` on Intel)
2. Create the data dir if missing: `mkdir -p ~/.engram`
3. Create `~/Library/LaunchAgents/com.gentleman-programming.engram.plist` with the contents below — replace `<HOME>` with the absolute path of your home directory (`echo $HOME`) and adjust the binary path if `which engram` returned something different
4. Load it: `launchctl load ~/Library/LaunchAgents/com.gentleman-programming.engram.plist`
5. Verify: `launchctl list | grep engram` and `engram cloud status` (the `Local daemon:` line should report `running on port 7437`)

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.gentleman-programming.engram</string>
    <key>ProgramArguments</key>
    <array>
        <string>/opt/homebrew/bin/engram</string>
        <string>serve</string>
    </array>
    <key>WorkingDirectory</key>
    <string><HOME></string>
    <key>EnvironmentVariables</key>
    <dict>
        <key>ENGRAM_DATA_DIR</key>
        <string><HOME>/.engram</string>
        <!-- Uncomment and fill these to enable cloud autosync:
        <key>ENGRAM_CLOUD_AUTOSYNC</key>
        <string>1</string>
        <key>ENGRAM_CLOUD_SERVER</key>
        <string>https://your-cloud-host</string>
        <key>ENGRAM_CLOUD_TOKEN</key>
        <string>your-cloud-token</string>
        -->
    </dict>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string><HOME>/.engram/serve.out.log</string>
    <key>StandardErrorPath</key>
    <string><HOME>/.engram/serve.err.log</string>
</dict>
</plist>
```

To unload (stop and disable): `launchctl unload ~/Library/LaunchAgents/com.gentleman-programming.engram.plist`. To reload after editing the plist: unload, then load again.

> **Note on `brew upgrade`:** launchd does not expand `$HOME` or `~` inside plist values, which is why the template uses literal absolute paths.

### Using Windows Task Scheduler

Windows Task Scheduler is the native service equivalent on Windows. It restarts `engram serve` on login and after reboots, keeping autosync alive without a third-party service manager.

**Setup steps:**

1. Confirm `engram.exe` is in your `PATH`: open PowerShell and run `Get-Command engram`.
2. Set `ENGRAM_CLOUD_TOKEN` (and any other cloud vars) as a **user or system environment variable** in System Properties → Advanced → Environment Variables. Task Scheduler does not inherit session environment variables, so tokens set in your shell profile or in `$env:...` within a PowerShell session will not be visible to the scheduled task.
3. Create the scheduled task by running the PowerShell snippet below in an elevated terminal (Run as Administrator), or import it manually through the Task Scheduler GUI.
4. Verify: after the next login (or trigger manually), run `engram cloud status` — the `Local daemon:` line should report `running on port 7437`.

```powershell
$action  = New-ScheduledTaskAction `
    -Execute  "powershell.exe" `
    -Argument "-ExecutionPolicy Bypass -WindowStyle Hidden -Command `"Start-Process engram -ArgumentList 'serve' -NoNewWindow`""

$trigger = New-ScheduledTaskTrigger -AtLogOn

$settings = New-ScheduledTaskSettingsSet `
    -ExecutionTimeLimit (New-TimeSpan -Hours 0) `
    -RestartCount 5 `
    -RestartInterval (New-TimeSpan -Minutes 1) `
    -StartWhenAvailable

Register-ScheduledTask `
    -TaskName    "EngramMemoryServer" `
    -Action      $action `
    -Trigger     $trigger `
    -Settings    $settings `
    -RunLevel    Limited `
    -Description "Engram persistent memory server (engram serve)"
```

> **Environment variables:** `ENGRAM_CLOUD_TOKEN`, `ENGRAM_CLOUD_SERVER`, `ENGRAM_CLOUD_AUTOSYNC`, and `ENGRAM_DATA_DIR` must be set as persistent user or system environment variables (Control Panel → System → Advanced → Environment Variables) so Task Scheduler can read them. Variables you `export` or set with `$env:` in a terminal session are not visible to scheduled tasks.

> **Logs:** To capture stdout/stderr, redirect output in the PowerShell command string, for example: `... -Command "Start-Process engram -ArgumentList 'serve' -NoNewWindow -RedirectStandardOutput '$env:USERPROFILE\.engram\serve.out.log' -RedirectStandardError '$env:USERPROFILE\.engram\serve.err.log'"`. Ensure the log files are opened with UTF-8 encoding (`-Encoding UTF8`) if you post-process them.

> **Stopping the task:** `Stop-ScheduledTask -TaskName "EngramMemoryServer"` or `Unregister-ScheduledTask -TaskName "EngramMemoryServer" -Confirm:$false` to remove it entirely.

---

## Design Decisions

1. **Go over TypeScript** — Single binary, cross-platform, no runtime. The initial prototype was TS but was rewritten.
2. **SQLite + FTS5 over vector DB** — FTS5 covers 95% of use cases. No ChromaDB/Pinecone complexity.
3. **Agent-agnostic core** — Go binary is the brain, thin plugins per-agent. Not locked to any agent.
4. **Agent-driven compression** — The agent already has an LLM. No separate compression service.
5. **Privacy at two layers** — Strip in plugin AND store. Defense in depth.
6. **Pure Go SQLite (modernc.org/sqlite)** — No CGO means true cross-platform binary distribution.
7. **No raw tool-call auto-capture** — The agent saves curated summaries; `mem_save` may best-effort capture process-local prompt context tied to that save, but Engram does not ingest raw tool-call firehoses. Shell history and git provide the raw audit trail.
8. **TUI with Bubbletea** — Interactive terminal UI following Gentleman Bubbletea patterns.

---

## Dependencies

### Go

| Package                              | Version | Purpose                        |
| ------------------------------------ | ------- | ------------------------------ |
| `github.com/mark3labs/mcp-go`        | v0.44.0 | MCP protocol implementation    |
| `modernc.org/sqlite`                 | v1.58.0 | Pure Go SQLite driver (no CGO) |
| `github.com/charmbracelet/bubbletea` | v1.3.10 | Terminal UI framework          |
| `github.com/charmbracelet/lipgloss`  | v1.1.0  | Terminal styling               |
| `github.com/charmbracelet/bubbles`   | v1.0.0  | TUI components                 |

The SQLite driver is paired with `modernc.org/libc` v1.75.6 in `go.mod`;
update these together rather than overriding libc independently. The module
requires Go 1.26.12.

### OpenCode Plugin

- `@opencode-ai/plugin` — OpenCode plugin types and helpers
- Runtime: Bun (built into OpenCode)

---

## Dashboard templ regeneration

The cloud dashboard uses [templ](https://templ.guide/) for server-side HTML components. Generated `*_templ.go` files are committed alongside their `.templ` sources. If you modify any `.templ` file in `internal/cloud/dashboard/`, you must regenerate the Go output before committing.

### Prerequisite

The templ CLI is registered as a module tool at v0.3.1001; no global PATH install is required. To download module dependencies ahead of time:

```sh
go mod download
```

### Regenerate

```sh
make templ
# or directly:
go tool templ generate -path ./internal/cloud/dashboard
```

The regenerated `components_templ.go`, `layout_templ.go`, and `login_templ.go` must be committed together with the `.templ` source changes. The test `TestTemplGeneratedFilesAreCheckedIn` in `internal/cloud/dashboard/templ_policy_test.go` checks that generated files are present; CI additionally checks regeneration for drift.

**Important**: Always use the pinned version `github.com/a-h/templ v0.3.1001` (already in `go.mod`). Regenerating with a different version produces diff churn in generated output.

---

## Cloud Autosync

Autosync is a background push/pull replication service that keeps your local Engram store in sync with the Engram Cloud server without blocking local writes.

### Enabling Autosync

Autosync is **opt-in**. Set all three environment variables before starting `engram serve` or `engram mcp`:

| Variable                | Required          | Description                                                             |
| ----------------------- | ----------------- | ----------------------------------------------------------------------- |
| `ENGRAM_CLOUD_AUTOSYNC` | Yes (exact `"1"`) | Enables autosync. Any other value disables it.                          |
| `ENGRAM_CLOUD_TOKEN`    | Yes               | Bearer token for the cloud server.                                      |
| `ENGRAM_CLOUD_SERVER`   | Yes               | Base URL of the cloud server (e.g. `https://cloud.engram.example.com`). |

Example:

```sh
ENGRAM_CLOUD_AUTOSYNC=1 \
ENGRAM_CLOUD_TOKEN=your-token \
ENGRAM_CLOUD_SERVER=https://cloud.engram.example.com \
engram serve

# Or, for stdio MCP agents:
ENGRAM_CLOUD_AUTOSYNC=1 \
ENGRAM_CLOUD_TOKEN=your-token \
ENGRAM_CLOUD_SERVER=https://cloud.engram.example.com \
engram mcp
```

Missing `ENGRAM_CLOUD_TOKEN` or `ENGRAM_CLOUD_SERVER` logs an `ERROR` and disables autosync gracefully — `engram serve` or `engram mcp` still starts.

### Autosync Phase Table

| Phase         | Meaning                                | Dashboard Status          |
| ------------- | -------------------------------------- | ------------------------- |
| `idle`        | Loop running, no cycle yet             | running                   |
| `pushing`     | Pushing local mutations to cloud       | running                   |
| `pulling`     | Pulling remote mutations               | running                   |
| `healthy`     | Last cycle succeeded                   | healthy                   |
| `push_failed` | Last push failed                       | degraded                  |
| `pull_failed` | Last pull failed                       | degraded                  |
| `backoff`     | Too many consecutive failures; waiting | degraded                  |
| `disabled`    | Paused by `StopForUpgrade`             | degraded (upgrade_paused) |

### Reason Code Table

`reason_code` appears in `Manager.Status().ReasonCode` and is surfaced via `/sync/status`:

| `reason_code`      | Cause                                                   | Resolution                                                                   |
| ------------------ | ------------------------------------------------------- | ---------------------------------------------------------------------------- |
| `transport_failed` | Network error, server 5xx, or 404 on mutation endpoints | Check server health and network; if 404, see `server_unsupported` note below |
| `auth_required`    | Bearer token rejected (401)                             | Rotate `ENGRAM_CLOUD_TOKEN`                                                  |
| `policy_forbidden` | Project access denied (403)                             | Check the server-side `ENGRAM_CLOUD_ALLOWED_PROJECTS` policy for the denied project; a managed principal's project grant may also need checking. The client does not expose allowlist contents. |
| `internal_error`   | Panic inside the sync cycle                             | Check logs for stack trace                                                   |
| `upgrade_paused`   | Autosync paused during cloud upgrade (`PhaseDisabled`)  | Call `ResumeAfterUpgrade` or restart                                         |

Note: when the cloud server returns 404 on mutation endpoints, the transport logs `[autosync] cloud mutation endpoint returned 404 (server_unsupported)` and the transport-level `ErrorCode` is `"server_unsupported"`, but the manager surfaces this as `reason_code: transport_failed`.

### Troubleshooting

For a step-by-step recovery guide covering `chunk_id does not match payload content hash`, `session payload directory is required`, and the temporary missing-directory repair helper, see [Engram Cloud Troubleshooting](docs/engram-cloud/troubleshooting.md).

**`transport_failed` with `server_unsupported` in logs**: Older pre-mutation cloud server deployments may not implement `POST /sync/mutations/push` or `GET /sync/mutations/pull`, causing 404 responses from those endpoints. Deploy a server version that includes these routes before enabling `ENGRAM_CLOUD_AUTOSYNC=1`. Check logs for the line containing `server_unsupported`.

**Autosync not starting**: Check that `ENGRAM_CLOUD_AUTOSYNC` is exactly `"1"` (not `"true"` or `"yes"`), and that both `ENGRAM_CLOUD_TOKEN` and `ENGRAM_CLOUD_SERVER` are non-empty. The process logs an `[autosync] ERROR` line explaining which variable is missing.

**Local writes still blocked**: Autosync shares the SQLite store and its write transactions with local requests. Automatic legacy-mutation quarantine examines at most 100 pending rows per push cycle, continuing from an in-memory sequence cursor on later cycles. A completed sweep restarts on a later cycle; restarting the process resets the cursor. Valid unenrolled mutations remain pending, and the explicit doctor/manual quarantine operation still examines its complete selected scope. The page bound limits automatic validation work per transaction; individual payloads, other store work, and database contention can still delay local requests.

---

## Scheduled Explicit Cloud Sync Wrappers

The wrappers under `tools/` are an **alternative** to native autosync for hosts where you cannot keep `engram serve` running. For each explicitly named project, they run the native autosync order: export/push (`engram sync --cloud --project <project>`), then import/pull (`engram sync --cloud --import --project <project>`). **Choose ONE mode** -- native autosync (recommended) when a daemon is feasible, OR these wrappers for the no-daemon case. Do **not** run both at once. Cloud `--all` is intentionally unsupported; projects are never inferred from cwd or an env var.

### Bash: `tools/cloud-sync-projects.sh`

```sh
./tools/cloud-sync-projects.sh my-project my-other-project
./tools/cloud-sync-projects.sh --log /var/log/engram-cloud-sync.log my-project
```

Exit `0` if every attempted export, import, and log operation succeeded; `1` if any attempted phase or logging operation failed; `2` on usage error. If export fails, that project's import is skipped, matching native autosync; the wrapper records the export failure and continues with later projects. If import fails, it is recorded and makes the aggregate result nonzero. Default durable log `$ENGRAM_DATA_DIR/cloud-sync-projects.log` (`~/.engram` fallback); override `--log` > `ENGRAM_CLOUD_SYNC_LOG` > default. Per-project, per-phase status lines go to both timestamped console and log; command stdout+stderr stays live on the console and is appended to the log. Nothing retried or silenced.

### PowerShell: `tools/cloud-sync-projects.ps1`

```powershell
pwsh ./tools/cloud-sync-projects.ps1 my-project my-other-project
pwsh ./tools/cloud-sync-projects.ps1 -LogPath C:\logs\engram-cloud-sync.log my-project
```

Requires PowerShell 7 (`pwsh`); 5.1 is not supported. Same export-then-import order, skipped-import behavior after an export failure, exit codes, and log defaults as Bash; override `-LogPath` > `ENGRAM_CLOUD_SYNC_LOG` > default.

Both wrapper files are included in every GoReleaser release archive under `tools/`; copy the one for your scheduler host from the extracted archive.

### Inspecting the last failure

`phase=<export|import> FAILURE project=<name> exit=<n>` records the exact exit code from the failing CLI phase:

```sh
grep 'phase=.* FAILURE' "${ENGRAM_DATA_DIR:-$HOME/.engram}/cloud-sync-projects.log" | tail -n 5
```

```powershell
# PowerShell 7 ($env:ENGRAM_DATA_DIR or $HOME/.engram fallback)
$d = if ($env:ENGRAM_DATA_DIR) { $env:ENGRAM_DATA_DIR } else { Join-Path $HOME '.engram' }
Select-String 'phase=.* FAILURE' (Join-Path $d 'cloud-sync-projects.log') | Select-Object -Last 5
```

Pass the failing project to [Engram Cloud Troubleshooting](docs/engram-cloud/troubleshooting.md) -- the wrappers record and propagate, not interpret or retry.

## Cloud Sync Audit Log

When project sync is paused and a push is rejected, Engram records an audit entry in `cloud_sync_audit_log`. This gives operators a persistent trail of every rejection event, visible in the admin dashboard under **Admin > Audit Log**.

### Schema

| Column        | Type                      | Description                                                                 |
| ------------- | ------------------------- | --------------------------------------------------------------------------- |
| `id`          | SERIAL PK                 | Auto-incrementing row identifier                                            |
| `occurred_at` | TIMESTAMPTZ DEFAULT NOW() | Timestamp of the rejection event                                            |
| `contributor` | TEXT NOT NULL             | Identity of the caller (from `created_by` field in request, or `"unknown"`) |
| `project`     | TEXT NOT NULL             | Project name that was paused and rejected                                   |
| `action`      | TEXT NOT NULL             | Push type discriminator: `mutation_push` or `chunk_push`                    |
| `outcome`     | TEXT NOT NULL             | Rejection outcome: always `rejected_project_paused` in v1                   |
| `entry_count` | INT DEFAULT 0             | Number of entries in the rejected batch                                     |
| `reason_code` | TEXT                      | Short machine-readable reason code (e.g. `sync-paused`)                     |
| `metadata`    | JSONB                     | Reserved for future structured context; not populated in v1                 |

### Outcome Vocabulary

| Outcome                   | Meaning                                                                           |
| ------------------------- | --------------------------------------------------------------------------------- |
| `rejected_project_paused` | Push was rejected because the project's sync is paused via the admin sync control |

### Action Discriminator

| Action          | Meaning                                                     |
| --------------- | ----------------------------------------------------------- |
| `mutation_push` | Rejection occurred on `POST /sync/mutations/push`           |
| `chunk_push`    | Rejection occurred on `POST /sync/push` (legacy chunk push) |

Pull requests (`GET /sync/mutations/pull`) are never gated on pause status and never emit audit entries. Paused projects continue to serve reads to enrolled contributors without restriction.

### Retention and Pruning

There is no automatic retention policy in v1. Audit rows accumulate indefinitely. To prune entries older than 90 days, connect to Postgres and run:

```sql
DELETE FROM cloud_sync_audit_log
WHERE occurred_at < NOW() - INTERVAL '90 days';
```

Wrap in a transaction and add a `LIMIT` clause if the table is large:

```sql
BEGIN;
DELETE FROM cloud_sync_audit_log
WHERE id IN (
  SELECT id FROM cloud_sync_audit_log
  WHERE occurred_at < NOW() - INTERVAL '90 days'
  LIMIT 10000
);
COMMIT;
```

---

## Next Steps

- [Agent Setup](docs/AGENT-SETUP.md) — connect your agent to Engram
- [Plugins](docs/PLUGINS.md) — what the OpenCode and Claude Code plugins add beyond bare MCP
- [Obsidian Brain](docs/beta/obsidian-brain.md) — visualize memories as a knowledge graph (beta)
- [Contributing](CONTRIBUTING.md) — how to contribute
