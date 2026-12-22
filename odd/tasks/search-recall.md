# Search recall without embeddings

Branch `feat/search-recall`, worktree `.worktrees/search-recall`, base `f575a0bb` (v3.8.0). Related issue: #233.
Constraint from the user: no embeddings, no external database, no resident resources. Engram stays simple.

## Specs

- S1. A term shorter than 3 characters must not remove relevance ranking. Today one such term ("de", "la", "se") sends the whole query to a LIKE path ordered by `updated_at` (`hasShortFTSTerm`, `buildSearchLIKEQueryWithColumns` in `internal/store/store.go`).
  - `match_mode=any`: when the query has at least one term of 3+ characters, ignore the shorter terms and use the ranked FTS path. "zzzz de" with `any` must not return every row containing "de".
  - `match_mode=all` (and default): every term must still match. Use ranked FTS for the 3+ character terms and keep the shorter terms as an extra LIKE condition.
  - A query with only short terms keeps today's LIKE behavior exactly.
  - Applies to both `SearchContext` and `SearchPreviewsContext`.
- S2. Relevance is the default. When `match_mode` is omitted, a memory matches with any term. The first half of the limit (rounded up) is reserved for the best ranked memories that contain every term, in the order explicit `all` gives them. The remaining places are filled with the `any` ranking, without repeating a memory. With fewer full matches than reserved places, `any` results take the free ones. This replaces the earlier "retry when empty" and "exactly like `any`" versions.
  - The reserved places use the query exactly as written, with no trimming: they are what explicit `all` returns for the same text. "error: timeout" keeps the memory that contains "error: timeout" first.
  - The relevance pass of the omitted mode ranks with at most 12 distinct terms. A longer query keeps its 12 longest terms (ties by position). Explicit `any` and `all` have no such limit.
  - Example with limit 10 and 8 full matches: positions 1-5 are the 5 best full matches, positions 6-10 follow the `any` ranking and may include the other 3.
  - Explicit `any` stays the plain relevance ranking, with no reserved places.
  - It lives in the store, once, so MCP, HTTP, Pi, CLI and TUI behave the same. The retry code (`agentops.Search`, `searchBroadening`, `broadened`, `hasSearchText`, `BroaderMatchNote`) goes away if nothing else needs it.
  - Explicit `all` stays strict: every term must match and it may return nothing. Explicit `any` stays valid. Other values are still rejected.
  - A query made only of quotes or spaces keeps returning empty without error when the mode is omitted.
  - A result set is no longer proof that the topic exists. With the mode omitted or `any`, the MCP text and the compact summary must say that results are ordered by relevance, may not contain every term, and that other keywords are worth trying if they are off topic. Explicit `all` keeps today's text. The full HTTP response stays a plain array.
  - Every text that says the default is strict, or tells agents to retry with `any` after an empty search, must match the new behavior.
- S6. With the mode omitted or `any`, sentence punctuation around a term does not prevent a match: leading `¿` and `¡`, trailing `?`, `!`, `.`, `,`, `;`, `:`. "nube?" matches "nube". A term is not trimmed when that would leave fewer than 3 characters: "Go:" stays "Go:". Other characters, inner punctuation and explicit `all` are unchanged.
- S7. Texts that use a search to decide whether something exists must ask for `match_mode: "all"`, because default hits no longer prove it: the uncertain-save recovery texts in the Pi, Claude Code, Codex and OpenCode plugins. The Pi protocol and README must not wait for an empty result before widening to `all_projects`: do it when the scoped search is empty or still off topic after other keywords.
- S3. The `mem_search` tool must stop inviting full sentences. It currently says "Search query — natural language or keywords". It must ask for 2-3 distinctive keywords in the language the memories are stored in, and suggest translating the user's question. The Go tool, the Pi tool and the generated agent contract must agree.
- S4. Recall is measured on a copy of a real store with questions the implementer did not choose, before and after S1-S3.
- S5. If S1-S3 are not enough, design something new: "algo que nos ayude a esta problematica sin ocupar recursos".

## Tasks

- [x] T1 (S1, S2, S3) route: worker. Corrections with tests and docs.
- [x] T2 (S4) route: parent plus blind question and query writers. Measurement.
- [x] T3 (S5) route: parent. Prototypes measured; none of the new mechanisms earned its place (L6, L9).
- [x] T4 (S2 rewritten, S6) route: worker. Relevance as the default.
- [x] T6 (S2 literal reserve and 12-term limit, S6 short terms, S7) route: worker. Fixes from the first verification (L16, L17).
- [x] T5 route: independent verifier. Contract change, all S#. Two rounds (L16, L20).

## Log

- L1. User request, verbatim: "hagamos algo, hace las correcciones y volve a intentar a ver si mejora y sino... vamos a crear algo nuevo, que no exista no quiere decir que no se pueda, algo que nos ayude a esta problematica sin ocupar recursos"
- L2. The corrections the user accepted: fix the short-term defect, tell the agent how to search, retry with `any` on zero results.
- L3. Method (T2): 100 memories picked by seed from a copy of the store (60 random from engram and gentle-ai, 40 saved within an hour of a Spanish prompt). A blind agent wrote one Spanish question per memory. Two other blind agents wrote the searches, one with the current `mem_search` text and one with the S3 text. A hit is the exact memory, so scores are a lower bound. Sanity check with exact titles: 96.7% in the top 10.
- L4. Baseline 3.8.0, top 1 / 3 / 10 over 100 questions:
  - Raw Spanish question, default mode: 0 / 0 / 0, all 100 empty.
  - Current guide, first query, default mode: 0 / 1 / 1, 91 empty.
  - S3 guide, first query, default mode: 34 / 47 / 57, 5 empty.
  - S3 guide, first query, explicit `any`: 37 / 54 / 68.
- L5. Prototypes over the same questions, S3 guide, first query:
  - Strict, ranked `any` only when empty (S2): 35 / 48 / 61.
  - Strict first, then filled with ranked `any`: 35 / 50 / 70.
  - Ranked `any` as the default: 38 / 63 / 82.
- L6. New mechanisms tried for S5:
  - Learning translations from prompt and memory co-occurrence: rejected, it learns session topics, not translations.
  - Reaching memories through the prompt that preceded them: rejected, 5% and 17.5% in the top 10 for the two samples.
  - Re-ranking by concept coverage: rejected, tuning chose zero weight for it.
  - Word stems (first 5 letters of words with 7 or more): kept as candidate. Top 10 for the current guide goes from 40 to 52, raw Spanish on the random sample from 30 to 45, and the S3 guide stays level (82 and 80).
- L7. T1 real binary, S3 guide, first query, default: 37 / 55 / 69, none empty; `any`: 39 / 64 / 82. With the old guide, an agent that retries after empty answers did better before (24 / 35 / 40) than with the retry (14 / 25 / 37), because it stops trying. The result text must therefore invite another attempt.
- L8. User decision, verbatim: "si hagamoslo ese 82 porciento es una locura". It answers the question of making relevance the default and adding stems.
- L9. Stems rejected after a wider check. Replacing words by stems drops an exact single-word search from 88 to 11 in the top 1. Searching both drops it to 81 and adds nothing with the S3 guide. Trimming sentence punctuation costs nothing and moves raw questions from 23 to 30 on the random sample.
- L10. User decisions on closing, verbatim: "cerramos ese issue en favor de este diria yo no ?", "explicando los porque", "no hay que hablar con dnlrsls sino que lo pones en el mismo issue suyo y listo, soy el creador". Authorized: once the new PR exists and the numbers are confirmed with the final binary, comment the reasons on PR #2006 (mention @dnlrsls) and close it. The new PR carries `Closes #233`, and #233 gets the full explanation.
- L11. User question, verbatim: "te fijaste que no haya ninguna regresion ni nada no ?". Differential check of 3.8.0 default against plain `any`, 60-100 cases per set: queries whose words are all in the memory got worse (2 words: 13 of 100, 3 words: 11 of 100 with 3 gone from the top 10). Cause: relevance alone can put partial matches above full ones.
- L12. Ways to combine both rankings were compared on the same sets. Reserving the first 5 of 10 for full matches keeps 82 in the top 10 for the S3 guide and loses no query that works today (1 of 100 two-word queries moves down). "All full matches first" loses 4 points (78). Titles improve from 84 to 97 in the top 1. Median latency of plain `any` goes from about 20 to 50 ms on a 27,871-memory store.
- L13. User authorization, verbatim: "ok y cuando veas todo bien ahi si merge y todo el resto". Covers merging #2628 and the search PR once checks are good, commenting on and closing #2006, and explaining on #233. A release was not part of the plan discussed.
- L14. Final binary (T4) on the same 100 questions, first query, default mode, top 1 / 3 / 10: S3 guide 37 / 57 / 82, old guide 14 / 28 / 41, none empty. Regression sets against 3.8.0: titles 84 to 97 in the top 1; topic keys, one rare word, three and five words unchanged; one two-word query of 100 moves down; nothing leaves the top 10. Median latency on a 27,871-memory store: two words 11 to 27 ms, three words 18 to 49 ms, titles 42 to 120 ms.
- L15. Accepted side effects: explicit `any` with only quotes or spaces returns empty instead of a syntax error; explicit `all` with a short term is ordered by relevance instead of date, so a result set cut by the limit can differ.
- L16. First independent verification of c20ad04b: not ready. The reserved pass used trimmed terms, so "error: timeout" lost its literal match when many memories matched without the colon, and "Go:" fell to the date-ordered path. A 100-word query took 2.4 s on 20,000 synthetic memories and held the only store connection. Several recovery texts used a search to decide whether a save exists. `docs/TEAM-USAGE.md` had a false example. Accepted: explicit `all` with a short term now ignores accents and case in the other terms ("migración de" finds more); places 6-10 can change when a query has more than 5 full matches.
- L17. Term limit measured on the real copy. 16 and 12 terms give the same recall as no limit in every set; 8 loses 5 points on raw questions. With 12, a 100-word query goes from 790 to 222 ms at p95.
- L18. T6 binary on the same 100 questions: unchanged (37 / 57 / 82 with the S3 guide, 14 / 28 / 41 with the old one). Previous regression sets unchanged. New sets against 3.8.0, top 1 / 3 / 10: two-word phrases with punctuation 58 / 69 / 80 to 60 / 69 / 74, four-word ones 77 / 90 / 96 to 82 / 93 / 95; the lost cases were at places 6-10. A 100-word query takes 445 ms at p50 (50 before).
- L19. In 24 of 847 queries a memory from the old top 5 left the new top 10. All 24 contain a term under 3 characters, which 3.8.0 ordered by date (S1). The searched memory was never one of them.
- L20. Second independent verification, of c0c9f31f: S1, S2, S3 and S6 met, results equal to an independent reading of S2 in 11,088 of 11,088 cases. One blocker in S7, now fixed: Pi gives every summary the same title, so checking an uncertain save by title found old ones. The Pi texts now ask for words from its content. Claude Code, Codex and OpenCode are right to use the title, because the agent chooses it there.
- L21. Accepted consequence of S2: with a limit under 10 the reserved half is smaller than 5, so places 4-5 of the old top 5 can change with limit 5 (175 of 800 synthetic cases).
- L22. Automated reviews of the PR found three real defects, each reproduced with a failing test and fixed: a query with doubled quotes lost its strict match, repeated terms bypassed the 12-term limit and skewed the ranking, and a decomposed accent next to a short term matched nothing. Strict search now always runs first, which removes the shortcuts behind the first defect and costs a few milliseconds on one-word searches. A fourth report, that limit 1 can return a partial match, was false; a test now covers it.
- L23. Compared with the build verified in L20 on the real store: 2 of 847 default searches differ, both with a repeated word. Reserved places equal explicit `all` in 847 of 847. The 100 questions keep the same result, 37/57/82.
