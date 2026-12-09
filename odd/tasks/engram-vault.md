# engram-vault

Objective: a local vault of credentials and access targets that agents can use but never read, with user-controlled switches that are off by default.
Branch: `feat/vault-core`. Delivery strategy: `ask-on-risk`. Test runner: `go test ./...`.
Design and threat model: `docs/VAULT-DESIGN.md`.

## Specs

- **S1 — No disclosure to the model.** "que funcionen como secrets, digamos, pero que no se puedan de ninguna forma leer con el agente de inteligencia artificial ni filtrar de ninguna manera" / "Que utilice este Vault para llenar la información, pero que no se exponga de ninguna forma al modelo".
  Acceptance: no API, CLI output, MCP tool, log line or error returns a secret value; listing returns names and metadata only.
- **S2 — Switches, off by default.** "deberían funcionar como switches que le van permitiendo accesos. A ver, por defecto están todos apagados, como dice la regla de Gentle AI, pero estaría muy bueno que si nosotros activamente los activamos y los permitimos, que los pueda utilizar".
  Acceptance: a session with no grant cannot use any entry; only the user can create a grant.
- **S3 — Configuration panel.** "Debería poder configurarla desde un panel que me debería permitir configurar qué permisos le doy a mis sesiones, ¿sí? O sea, si le doy permisos para accesos a SSH y a cuáles le doy acceso, qué nombre tiene ese servidor, con qué usuario y contraseña, qué IP".
  Acceptance: the user can create entries and toggle grants per session from a UI the agent cannot drive through its tools.
- **S4 — No per-use prompts.** "a mí tampoco me gusta que el agente de inteligencia artificial me ande molestando todo el tiempo diciéndome, ¿puedo usar esta contraseña?".
  Acceptance: a granted use runs without confirmation.
- **S5 — Deploy verification and logins.** "que el mismo agente espere los deploys y luego vaya y verifique cuando el deploy está terminado, que verifique en producción en un tenant aislado" / "que testee, que utilice usuarios y contraseñas, que se loguee en diferentes cosas, pero que el sistema simplemente no los sepa".
  Acceptance: with grants on, an agent can open SSH to a named host, call an API with a stored key and log in to a web app, without receiving any of the values.
- **S6 — Vendor cannot know.** "Esas contraseñas no las puede saber quien haya hecho el software. Esas contraseñas las sabe quien utiliza".
  Acceptance: values are encrypted at rest with a user-derived key; the vault is excluded from sync, export and cloud.
- **S7 — Whole stack.** "nosotros en el stack de Gentleman Programming, o sea, Gentle AI, Gentle Shell, Desktop, GPUI, en todos esos proyectos necesitamos tener la capacidad de utilizar esto".
- **S8 — Three operating systems.** "esto debe andar en los 3 OS".
  Acceptance: every vault piece builds and its tests pass on Linux, macOS and Windows; behavior that differs per system is stated in the docs.

Assumptions (not user requirements): passphrase-unlocked vault; broker process inside the Engram binary; audit log of uses.

## Tasks

- [x] T1 — Vault core store: `internal/vault` (encrypted file, entries, redacting secret type). S1, S6 (at rest). Route: delegated (user asked for Opus writers). Risk: item 2. Evidence: `go test -count=1 ./internal/vault/...` ok; independent verifier, 2 blockers fixed. Commit: `feat(vault): add encrypted vault core store`.
- [ ] T2 — `engram vault` CLI for the human: init, unlock, add (TTY input only), list, remove, passphrase change; help and docs. S1, S3. Route: inline. Risk: item 2.
- [ ] T3 — Broker (`engram vault serve`): session tokens, in-memory key, grants per session, audit log, SSH target use. S2, S4, S5. Risk: item 2.
- [ ] T4 — HTTP credential proxy with per-entry host allowlist. S5. Risk: item 2.
- [ ] T5 — Gentle Shell: session vault grants, tool-call guard before every permission mode, environment injection, removal of ambient `SSH_AUTH_SOCK`, deny on the vault directory. S2, S7. Risk: item 2.
- [ ] T6 — Panel: `/gentle:customize` category and desktop RPC `get_vault_grants` / `set_vault_grant` (not agent-callable). S3.
- [ ] T7 — Vault-owned web login tool (origin-bound, fill and submit in one step). S5. Risk: item 2.
- [ ] T8 — Gentle AI installer: deny rules for the vault directory in Claude Code and OpenCode. S7. Risk: item 2.
- [ ] T9 — Engram issue with this design for approval (required by `CONTRIBUTING.md` before a PR); `SECURITY.md` threat-model update. Needs the user's go-ahead to publish.
- [ ] T10 — Windows file protection: owner-only ACL on the vault directory and file through `golang.org/x/sys/windows` (already a dependency), with a Windows test. S6, S8. Risk: item 2.

Forecast: well over 400 authored lines in total; T1 alone is about 400 with tests.

## Log

- **L1 (2026-12-09, user, verbatim):** "necesito hacer algo que se llame Ngram Vault, ¿sí? Ngram con E adelante, ¿sí? Es decir, la tecnología que tenemos adentro de Gentleman Programming, el repositorio de memoria de agentes. Necesito que agreguemos lo que se llamarían vaults o baúles, ¿no? Básicamente, te explico qué es lo que yo quiero lograr y vos me ayudás con la planificación. La cosa es así. Nosotros en Gentleman Programming, o sea, en Gentle AI y todo lo que utilicen nuestro arnés, lo que tiene es que no permite tocar archivos de environment. O sea, los .env no se pueden tocar. Entonces tenemos un problema porque, por ejemplo, si nosotros queremos darle a la gente acceso a capaz una VPS o un SSH o alguna cuenta en particular para que utilicen no sé, en pruebas o que las utilice de alguna forma y queremos dárselas a la gente sin necesidad de filtrar los datos, o por ejemplo API keys o lo que sea, necesitamos algún lugar que sea completamente aislado y que la gente no pueda leer que esté ahí adentro, pero que los valores que estén almacenados ahí, así como hacen otros arneses, por ejemplo Claude Code, que tengan una forma de almacenarse que solamente lo pueda ver el usuario, que funcionen como secrets, digamos, pero que no se puedan de ninguna forma leer con el agente de inteligencia artificial ni filtrar de ninguna manera. Entonces tenemos que investigar bien cómo podemos hacer esto para incorporarlo en Ngram, ¿sí? La lógica sería que desde lo que utilice Ngram, o sea, nosotros en el stack de Gentleman Programming, o sea, Gentle AI, Gentle Shell, Desktop, GPUI, en todos esos proyectos necesitamos tener la capacidad de utilizar esto, ¿vale? Pero evalúalo bien porque esto trata temas de seguridad y nosotros no queremos ser vulnerados y no queremos que nos echen la culpa de que a alguien le hayan robado datos de ningún lado, ¿sí?"
- **L2 (2026-12-09, user, second message, key passages verbatim; quoted in S1-S6):** wants it to work like open-source password managers where the vendor cannot know the passwords; no per-use prompts; a panel with switches per session, off by default; own SSH setup uses signed devices, no password; wants agents to wait for deploys and verify in production on an isolated tenant; "Armame todo el plan de eso, evalúalo todo... Y quiero que también evaluemos toda el área de seguridad, todo. Que lo diseñemos todo y después, bueno, delegáselo a agentes con Opus 5.5 para que vayan arrancándolo."
- **L3 (2026-12-09, evidence):** Engram has no encryption at rest, no keyring and no crypto dependency beyond the standard library (`go.mod`); release builds are CGO-free. Default HTTP API is unauthenticated on loopback (`internal/server/server.go:198-232`). `ChunkData` and `ExportData` list their tables explicitly, so a separate vault file is excluded from sync and export by construction (`internal/sync/sync.go:103-110`, `internal/store/store.go:778-786`).
- **L4 (2026-12-09, evidence):** Gentle Shell blocks sensitive paths lexically in its `tool_call` handler and documents that it is not an OS sandbox (`gentle-shell/lib/sensitive-paths.ts`, `docs/permission-modes.md:151`). It has no code gate for `ssh`; remote access is a prompt rule. `ForeignTargetGrants` is the template for per-session grants; Pi's `spawnHook` can change the environment of agent subprocesses.
- **L5 (2026-12-09, decision):** T1 first because it is valid under every threat-model level. Standard-library crypto only, to avoid a new dependency that needs an approved issue.
- **L6 (2026-12-09, open):** `CONTRIBUTING.md:9-57` requires an approved issue and design before implementation of security changes. Work stays on a local branch until the user decides on T9.
- **L7 (2026-12-09, verification of T1):** independent verifier found two blockers, both fixed with regression tests in `internal/vault/hardening_test.go`: an unlocked `Vault` printed secrets and the data key through `fmt` and `slog`; no test pinned the header as authenticated data. Also fixed: no upper bound on the iteration count (planted file hung `Open`). Not verified by execution: POSIX file modes (test skips on Windows) and the race detector (needs cgo here).
- **L8 (2026-12-09, follow-ups from verification):** before T3, add a mutex and a lock file (two writers lose updates; racing `Create` can overwrite). T2 must reject a `HeaderTemplate` without a placeholder, because `List` returns it. Open design item: key rotation that revokes old copies. Minor: derive both passphrase keys from one PBKDF2 block to halve unlock time; fsync the directory after rename; `Create` changes the mode of an existing directory.
- **L9 (2026-12-09, native review of T1):** commit `08d7ca8`, assessed high (escalated, item 2), consent granted by the user, lenses risk, resilience and reliability. Outcome: approved and acknowledged (lineage `review-add42e5eb0aba748`); no correction opened. Six non-blocking advisory findings to weigh in T2/T3: `vault.go:114-121` (risk), `vault.go:132-139` and `vault.go:303-311` (reliability), `vault.go:390-394` and `vault.go:135-139` (resilience), `crypto.go:44` (suggestion). Reviewed boundary is now `08d7ca8`.
- **L10 (2026-12-09, user, verbatim):** "esto debe andar en los 3 OS". Added S8 and T10.
- **L11 (2026-12-09, evidence for S8 on T1):** `go vet ./internal/vault/...` clean for linux, darwin and windows on amd64 and arm64 with `CGO_ENABLED=0`. Tests pass on Windows (native) and on Linux (test binary cross-compiled and run in WSL Ubuntu on a native filesystem, 22 of 22 including `TestFileAndDirectoryModes`). macOS: compiled only, not executed; Engram CI runs macos-15 on a pull request. Gap: on Windows `Chmod` does not restrict access, so the vault file relies on the ACL inherited from the user profile (T10).
- **L12 (2026-12-09, S8 consequences for later tasks):** T3 broker transport must be a Unix socket on Linux and macOS and a named pipe on Windows (Engram's socket listener is POSIX only, `internal/server/unix_socket_unix.go`); SSH brokering must cover the Windows OpenSSH agent pipe as well as `SSH_AUTH_SOCK`; broker hardening (threat-model row 8) is different code on each system.
