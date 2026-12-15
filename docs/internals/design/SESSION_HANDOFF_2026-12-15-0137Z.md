# Session handoff — 2026-12-15 01:37 UTC

**Date**: 2026-12-15 (single session: a paper review found a cross-tenant read; fix, patch release and advisory followed; 2 PRs merged)
**Outgoing model**: Claude Opus 5.5
**Delegation**:
- `web-fetch` (haiku): fetched arXiv 2609.03874. It read only the abstract (the PDF body did not decode); the main loop read the saved PDF itself. The first call was refused by the Agent hook for want of a `model`, the second had to be re-issued because a hook rewrote its input.
- `reviewer` (opus, tier reason: cross-tenant security fix, plan/run interaction): six numbered doubts on the #783 diff. Verdict GO. Its Q5 was right and changed the test (see §3); its Q6 comment fix and cache-comment recommendation were applied. Each claim was checked against the code before acting.
**Format defined in**: `CLAUDE.md` § "Preparing a new session (handoff convention)"

## TL;DR

The Cypher `vector.similarity` fast path read the default tenant's vector index for every caller, so a
tenant got the default tenant's nodes and missed its own. #783 fixed it, v1.13.1 shipped it, and
advisory GHSA-73jr-qf3w-93fx (medium, CVSS 3.1 6.5, `>= 0.4.0, <= 1.13.0`, patched 1.13.1) is published.

## What's done this session

| PR | Title | Notes |
|---|---|---|
| #783 | fix(query): scope the vector.similarity fast path to the caller's tenant | Found while checking whether `pkg/intelligence` chunks text (it does not: one node, one property, one vector) for the STAIR paper (arXiv 2609.03874). `VectorSearchFunc`, `HasVectorIndexFunc`, `GetNodeFunc` now take the tenant first (Breaking for direct Go callers of `SetVectorSearch`; no sibling repo calls them). New `Optimizer.OptimizeForTenant`; `executeSegment` passes `tenant.MustFromContext(ctx)`. A tenant with no index at search time leaves the rows alone, so the scan and the function answer. Red first through `handleQuery`; four mutations each turned a check red. The first test passed with the step searching as tenant `""` (a silent no-op), so it now also requires `similarity_score`, which only the step sets. Also carries the coord seed commit. |
| #784 | chore(release): v1.13.1 changelog, release pointers and chart appVersion | Same four files as #780. Chart 0.1.13 / appVersion 1.13.1. |

Outside PRs:
- Tag `v1.13.1` (annotated, on `c50e1e4`, the merge commit of #784; v1.13.0's tag sits before its release PR, this one after). `Release` and `Docker Publish` runs succeeded. Release notes start with a security notice.
- Signatures checked on the downloaded release (user allowed the download): key fingerprint matches `docs/RELEASE_SIGNING.md`, `checksums.txt.asc` and all four archive `.asc` are `GOODSIG`, SHA-256 all `OK`; a one-byte tamper gave `BADSIG` and a checksum mismatch.
- Advisory GHSA-73jr-qf3w-93fx published. A probe on v1.13.0 showed `SET`/`REMOVE`/`DELETE`/`DETACH DELETE` through the same path fail with HTTP 500 and change nothing, hence I:N. The workaround (drop the default tenant's vector indexes) was proved on v1.13.0 code; it slows every tenant's vector queries there.
- Coord: `graphdb:v1.4-cypher-vector-tenant-scope` seeded, claimed, released `--pr 783`, done, with lesson `lesson-1797293714-367f38` (a fast-path test that compares only rows cannot see a no-op fast path).

## Current state

- `origin/main` = `c50e1e4` (#784). Local `main` matches.
- Open PRs: none.
- Branches: `main`, plus `ci/retention-and-concurrency` (2026-11-16, `6620484`, checked out in the worktree `../graphdb-wt-ci`, no PR). Not this session's; left alone.
- Uncommitted changes: none.
- Gates on #783: `make test-local` 55 packages ok; local golangci-lint v2.15.0 (go1.27.4) 0 issues; CI all green, including CI's v2.13.2 lint. #784: 12 checks green, `helm lint + template` included.
- **SSH push and fetch fail**: `sign_and_send_pubkey: signing failed ... agent refused operation`. This session pushed and fetched over HTTPS with `git -c credential.helper= -c 'credential.helper=!gh auth git-credential' push https://github.com/dd0wney/graphdb.git ...` per command; git config is unchanged.

## What's next

From `docs/NEXT_STEPS_2026-10-08.md` and the 2026-11-30 handoff (all still `pending` in coord):

1. **Cypher**, red-first, one PR each: `v1.4-cypher-return-limit-zero`, `v1.4-cypher-repeated-skip-limit`, `v1.4-cypher-merge-null-property`. Run `pkg/queryutil` in every Cypher gate.
2. **Track E**: `v1.4-set-encryption-live-store` (design first), `v1.4-encryption-envelope-test-cannot-fail`, `v1.4-encryption-key-zeroing`.
3. **Track W**: `v1.4-wal-default-remeasure` (user decision).

### New gaps not yet on the planning doc or in coord

- `VectorSearchStep` skips a row with `continue` on any `getNodeFn` error, so `ErrRecordUnreadable` (CC11) vanishes silently instead of failing the query (`pkg/query/executor_vector_step.go`, the fetch loop; read at `c50e1e4`). Pre-existing; #783 did not make it worse.
- An index drop between `HasIndexForTenant` and `SearchForTenant` returns a plain "no vector index exists" error, which fails the query instead of falling back (`pkg/storage/vector_index.go`, `SearchForTenant`; read at `c50e1e4`).
- `ExecuteWithText` caches plans keyed by text alone and runs as the default tenant; documented in #783, only `cmd/integration-test` calls it. A tenant-serving caller would need the tenant in the key.
- Related existing task: `v1.4-cypher-vector-step-refusal-depends-on-plan` (pending).
- STAIR idea for graphdb: model a ToC as `:Section` nodes with parent edges and embed leaves only. `VectorSearchStep` applies the label filter after taking `k = max(100, LIMIT×10)` candidates, so leaves that share an embedding property with other nodes can return fewer rows than `LIMIT` with no error. Not measured.

## Stale assumptions to retire

- `docs/NEXT_STEPS_2026-10-08.md` release table (line 40 is the last row, v1.12.0): rows for v1.12.1 (2026-11-14), v1.13.0 (2026-11-30) and v1.13.1 (2026-12-15, #783, GHSA-73jr-qf3w-93fx) are missing. The 2026-11-30 prompt asked for this `planning-doc-update` (with Track E item 5 done, #779); it has not been done.
- Auto-memory `session-start-tiers-and-peer-contact.md` says to message the coord peer before a seed write. No `graphdb-coord-*` session was running today (ListAgents), so the seed was applied without one. The rule needs a line for that case.

## Open questions for the user

1. Request a CVE for GHSA-73jr-qf3w-93fx? (GHSA-fjm7-wf5c-2jhh has none.)
2. The Docker image `dd0wney/graphdb:1.13.1` was published but not pulled or checked. Check it?
3. Unlock the SSH key (`ssh-add`), or keep the per-command HTTPS push?
4. Carried from 2026-11-30: Cypher consumers (snare, mapper, graphdb-coord) against the v1.13.0 Breaking refusals.

## Next-session prompt (paste-ready)

```
Read docs/internals/design/SESSION_HANDOFF_2026-12-15-0137Z.md first.
Ask the user its open questions (CVE for GHSA-73jr-qf3w-93fx; Docker 1.13.1 check; SSH key; Cypher consumers vs v1.13.0).
If SSH push fails, push over HTTPS with the gh credential helper per command, as §4 shows.
Run planning-doc-update: release rows v1.12.1, v1.13.0, v1.13.1; Track E item 5 done (#779).
Seed coord tasks for the §5 "new gaps" (step skips unreadable rows; drop-during-search error).
Then work the Cypher tasks red-first, one PR each:
v1.4-cypher-return-limit-zero, v1.4-cypher-repeated-skip-limit, v1.4-cypher-merge-null-property.
A fast-path test must assert a value only the fast path sets, not rows alone (lesson-1797293714-367f38).
"Merge on green" is per session: ask one time; never for a release or the handoff PR.
End with the session-handoff skill.
```
