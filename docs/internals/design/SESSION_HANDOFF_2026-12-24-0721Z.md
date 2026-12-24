# Session handoff — 2026-12-24 07:21 UTC

**Date**: 2026-12-24 (one session, compacted once: doc corrections, three Cypher text and aggregate fixes, and the v1.15.0 release; 6 PRs merged, #795 to #800)
**Outgoing model**: Claude Opus 5.6
**Delegation**: four `reviewer` runs (tier from the agent definition), one per diff: #795, #796, #797, #800. Each ran after the local gates and before the merge. The main loop checked every finding against the code before it acted. Two findings were wrong: `ExecuteWithText` reaching `parseGroupKey` (#797), and `eval`+newline as a new filter bypass (#800, the old code accepted it too). The #800 run returned NO-GO, with two false changelog sentences, a wrong token line and a test gap; all four were real and are fixed. No other subagent ran.
**Format defined in**: `CLAUDE.md` § "Preparing a new session (handoff convention)"

## TL;DR

v1.15.0 is released (tag on `e80fb79`): a Cypher string literal keeps text outside ASCII, which every earlier version stored corrupted, and an aggregate takes any expression as its argument. #800 merged after the tag, so **`[Unreleased]` already holds one Breaking fix**: `POST /query` no longer changes white space, and a `//` comment ends at its line.

## What's done this session

| PR | Title | Notes |
|---|---|---|
| #795 | docs: correct stale release, test-count and mmap-default claims | README and `docs/STABILITY_POLICY.md` only. Came from a request to describe the project to another agent. |
| #796 | fix(query): evaluate any expression as an aggregate argument | `parseReturnItem` kept a property or a variable and dropped the rest in silence, so `sum(1)` was 0. Breaking: a fault inside the argument now fails the query. The column of an aggregate with no alias shows its argument. |
| #798 | chore(coord): seed three text-handling defects and extend the sanitizer task | Seed file only. The three tasks are listed under "What's next". |
| #797 | fix(query): keep the text of a string literal that is not ASCII | `readString` did `value += string(input[i])`: mojibake, and quadratic time (400 KB took 15 s, now 0.86 ms). Breaking: the same literal no longer finds the text it corrupted. **Stored values are not repaired**; the changelog has the method. A differential test of 12.3 M random queries against the old lexer found only the intended changes. |
| #799 | chore(release): v1.15.0 changelog, release pointers and chart appVersion | Merged after the Release and Docker Publish workflows passed. |
| #800 | fix(query): keep the white space of an HTTP query | `SanitizeQuery` collapsed every run of white space before the lexer. Breaking: clauses after a `//` comment now run, a `DELETE` included. Two TCK rows moved from `no-parse` to `error-at-parse`, as the TCK expects. Closes half of its coord task; see open question 1. |

## Current state

- `origin/main` HEAD: `624d72d` (#800).
- Latest release: v1.15.0, 11 assets like v1.14.0. The tag carries an SSH signature; v1.14.0's had none. Nobody downloaded the assets or pulled the Docker image to check them.
- Open PRs: none apart from this handoff.
- Branches: `main` only, from this session. `ci/retention-and-concurrency` in the worktree `../graphdb-wt-ci` belongs to another session; do not touch it.
- Uncommitted changes: none. `.handoff.md` in the main checkout is an untracked local note; do not commit it.
- Gates on #800's code: build, vet, `gofmt -s`, golangci-lint v2.15.0 (0 issues), `make contract-guard` (31 contracts, 43 tests), 57 package suites, `pkg/api` 424 of 424 tests. CI green on all six PRs. The CI of `main` at `624d72d` had started and not finished when this was written; read it before you branch. Not run: `-race` locally, and `scripts/consumer-drive.sh`.
- Coord: `v1.4-cypher-aggregate-argument-dropped` and `v1.4-cypher-literal-utf8` are `done` with their PRs. `v1.4-query-sanitizer-skip-literals` has #800 linked and no claim; its status stays `in-progress`, because its second half waits for open question 1.

## What's next

1. **Decide open question 1** (`file:` and `data:` inside a literal). It is the only thing left in `v1.4-query-sanitizer-skip-literals`.
2. **`v1.4-rest-string-value-truncated`** — a REST write above 10,000 bytes answers 201 and stores 10,000 bytes, which can end inside a character. Silent data loss, so it ranks first of the new tasks. It needs a user decision (refuse, or store in full), and it belongs with `v1.4-rest-property-encoding-rule`; tell the Ulysses session before a change.
3. **`v1.4-cypher-string-functions-bytes`** — `size` and `substring` count bytes, and `substring('abc', 1, -1)` panics (recovered, answers 500).
4. **`v1.4-cypher-duplicate-column-names`** — two columns with one name lose a value.
5. **Release v1.16.0** when the user asks. `[Unreleased]` holds the Breaking entry of #800.
6. Carried over: the other `v1.4-cypher-*` tasks, `v1.4-set-encryption-live-store` (design first), `v1.4-wal-default-remeasure` (user decision).

### New gaps not yet on the planning doc or in coord

- **A parse error counts columns in bytes**, so the column is too high after a character outside ASCII. The changelog says so; nothing else does.
- **Error lines start at the first text.** `SanitizeQuery` trims the front of the query, so a template literal that opens with a newline gets a line number one too low. A plain fix is not free: the trim also removes Unicode white space such as U+00A0, which the lexer refuses.
- **An API key has no tenant** and **the optimiser counts across tenants**: carried from the 05:33 handoff, still not seeded.

## Stale assumptions to retire

- `docs/NEXT_STEPS_2026-10-08.md` release table ends at v1.14.0. Add v1.15.0 (2026-12-24): #796, #797, two Breaking changes.
- `docs/NEXT_STEPS_2026-10-08.md` Track C, item 3 lists `v1.4-query-sanitizer-skip-literals` as a Ulysses ask that has not started. The white space half is done (#800); the pattern half waits for question 1. The two finished tasks and the three new ones have no row.
- 05:33 handoff § "What's next", items 1 and 2: v1.14.0 is released, and the aggregate argument task is done.
- The coord title of `v1.4-query-sanitizer-skip-literals` says to run the white space collapse "on non-literal tokens only". #800 removed the collapse instead, because the lexer skips white space and a newline ends a comment.
- "The fault did not affect Go programs" is wrong for the HTTP faults: `clients/go` sends `POST /query`. Say "a Go program that embeds the engine".

### Two traps this session hit

- **`go test -overlay` ignores a key that uses the other path of this tree.** `/home/ddowney/...` is a symlink to `/mnt/ssd2/...`. Two mutation tests passed because the overlay never applied. Build the key from `go list -f '{{.Dir}}'`.
- **A clean merge can put a changelog entry in a released section.** After #799 moved `[Unreleased]` to `[1.15.0]`, git merged #800's entry into `[1.15.0]` with no conflict. Read `CHANGELOG.md` after every merge that crosses a release.

## Open questions for the user

1. **Accept `file:`, `data:`, `<script` and the other refused patterns inside a string literal?** For: the coord task asks for it, a parameter already carries the same text past the filter, and the admin UI has no raw HTML sink. Against: it relaxes a security filter, and `TestUlysses_InlinedValueMeetsTheSanitizer` (CC17's control) pins the refusal, so the contract needs a new control. If the answer is no, close the task.
2. `docs/STABILITY_POLICY.md` calls a change that alters results for an unchanged request a major-version change. v1.13.0, v1.14.0 and v1.15.0 shipped such Cypher changes as minor releases. State a Cypher exception, or change the practice?
3. Refuse a REST value above 10,000 bytes, or store it in full (`v1.4-rest-string-value-truncated`)?
4. Carried: seed a coord task for the API-key tenant gap?
5. Carried: request a CVE for GHSA-73jr-qf3w-93fx?
6. Carried: check the published Docker images (`1.13.1`, and now `1.15.0`)?

## Next-session prompt (paste-ready)

```
Read docs/internals/design/SESSION_HANDOFF_2026-12-24-0721Z.md first.
Ask the user open question 1 (refused patterns inside a string literal) and question 3 (REST values above 10,000 bytes),
then the others: stability policy vs minor Cypher breaks, API-key tenant task, CVE, Docker images.
Update docs/NEXT_STEPS_2026-10-08.md from the handoff's "Stale assumptions" list (planning-doc-update skill, its own PR).
Then take v1.4-rest-string-value-truncated if question 3 is answered; tell the Ulysses session before the change.
Else take v1.4-cypher-string-functions-bytes. Red-first, one PR each; run pkg/queryutil (TCK) and pkg/api in every Cypher gate.
For a mutation test with `go test -overlay`, build the key from `go list -f '{{.Dir}}'`: this tree has two paths.
After any merge that crosses a release, check that CHANGELOG entries are still under [Unreleased].
Do not touch the ci/retention-and-concurrency worktree; another session owns it.
"Merge on green" is per session: ask one time; never for a release or the handoff PR.
End with the session-handoff skill.
```
