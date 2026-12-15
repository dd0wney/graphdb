# Session handoff — 2026-12-15 05:33 UTC

**Date**: 2026-12-15 (one session, resumed after the 01:37 handoff: a consumer check, the three Cypher tasks from that handoff, and a peer question; 3 PRs merged)
**Outgoing model**: Claude Opus 5.5
**Delegation**: none. Every read, fix and check ran in the main loop.
**Format defined in**: `CLAUDE.md` § "Preparing a new session (handoff convention)"

## TL;DR

The three Cypher tasks from the 01:37 handoff are done (#789, #790, #791), two of them Breaking. `[Unreleased]` now holds three Breaking Cypher entries and an exported type change, so the next release is v1.14.0, and it is not cut.

## What's done this session

| PR | Title | Notes |
|---|---|---|
| — | Consumer check, no PR | snare, mapper and graphdb-coord checked against the two v1.13.0 Breaking refusals. None is affected: graphdb-coord sends GraphQL only, mapper's `/query` goes to the wiki-graph daemon, snare sends three `MATCH ... RETURN` queries from tests only. snare's `internal/graph` and `internal/ingest` tests pass against main through a `go.work` replace. |
| #789 | fix(query): keep no row for RETURN ... LIMIT 0 | `Query.Limit` is now `*int` (user's choice over a `LimitSet bool`). The test found a second defect: a keyless aggregate (`RETURN count(p)`) returned before post-processing, so it ignored `SKIP` and `LIMIT`. `sliceRows` is now generic and serves `WITH` and `RETURN`. EXPLAIN shows `limit=none`. |
| #790 | fix(query): refuse a repeated SKIP or LIMIT, and SKIP after LIMIT | Breaking. `SKIP after LIMIT` was not in the task; a probe found `LIMIT 2 SKIP 1` gave the rows of `SKIP 1 LIMIT 2`, and the user chose to include it. Two local flags in `Parse`, not a field change, because `SKIP 0` looks like no `SKIP`. `TestParser_LimitSkip` (first commit) used `LIMIT 10 SKIP 5` and now uses `SKIP 5 LIMIT 10`. |
| #791 | fix(query): refuse MERGE on a null property, and store no null on CREATE | Breaking, both halves. CREATE stored null as the bytes `6e756c6c` (JSON text `null`). `TestCypherCreate_NullStoresNull` from #637 required that; the user chose the openCypher rule, and the test is now `TestCypherCreate_NullStoresNoProperty`. REST `POST /nodes` (CC24) is unchanged. One helper, `createProps`, replaced five copies of the property loop. |
| — | Peer question, no PR | The snare session asked how two graphdb servers connect. Answer from `main`: no wired link exists (`pkg/cluster` unwired, replication deleted, `pkg/pubsub` has no production constructor). The snare user then chose one store per programme with a bridge; no graphdb change was asked. |

## Current state

- `origin/main` HEAD: `4b92eec` (#791).
- Open PRs: none.
- Branches: `main` only, from this session. `ci/retention-and-concurrency` in the worktree `../graphdb-wt-ci` belongs to another session; do not touch it.
- Uncommitted changes: none.
- Gates at `4b92eec`: `pkg/query` tests pass; `pkg/api`, `pkg/queryutil`, `pkg/graphql` pass in the private network namespace; `make contract-guard` OK (31 contracts); golangci-lint v2.15.0 (go1.27.4) 0 issues on `pkg/query` and `pkg/api`; CI green on all three PRs (10 checks each).
- Coord: `v1.4-cypher-return-limit-zero`, `v1.4-cypher-repeated-skip-limit`, `v1.4-cypher-merge-null-property` are `done` with their PRs linked. graphdb counts: 121 done, 3 in progress (other sessions), 85 pending.

## What's next

1. **Release v1.14.0** (user instruction needed). `[Unreleased]` holds two Fixed entries (#788 vector unreadable record, #789), three Breaking entries under Changed (#791 CREATE null, #791 MERGE null, #790 SKIP/LIMIT) and the `query.Query.Limit` type change (#789). A minor bump follows the v1.13.0 practice; see open question 2.
2. **Cypher**: 39 `v1.4-cypher-*` tasks are pending in coord. `v1.4-cypher-skip-limit-parameter` touches the same parser case as #790 (`TokenLimit, TokenSkip` in `pkg/query/parser.go`). `v1.4-cypher-aggregate-argument-dropped` and `v1.4-cypher-vector-step-refusal-depends-on-plan` came from #783.
3. **Track E**: `v1.4-set-encryption-live-store` (design first), `v1.4-encryption-envelope-test-cannot-fail`, `v1.4-encryption-key-zeroing`.
4. **Track W**: `v1.4-wal-default-remeasure` (user decision).

### New gaps not yet on the planning doc or in coord

- **An API key has no tenant.** `APIKey` (`pkg/auth/apikey_store.go:11-23`, read at `5865ec6`) has no `TenantID`, and the claims built from a key (`pkg/api/middleware_auth.go:152-157`) carry none, so `resolveTenantID` (`pkg/api/middleware_tenant.go:101-107`) puts a non-admin key caller in `default`. Only a JWT with `tenant_id` or an admin `X-Tenant-ID` reaches a named tenant. It could be intended; not seeded (open question 1).
- **The optimiser counts across tenants.** `estimateCardinality` calls `FindNodesByLabelAcrossTenants` (`pkg/query/optimizer.go:454`, read at `5865ec6`) and returns only a count, which chooses a plan. No data leaves, but another tenant's label size changes the plan. Not measured.
- **No test reads the EXPLAIN text of `ReturnStep`.** #789 changed `limit=0` to `limit=none` for a query with no `LIMIT`; nothing failed, so nothing pins it.

## Stale assumptions to retire

- `docs/internals/design/NEXT_SESSION_PROMPT.md` (the 01:37 version) lists the three Cypher tasks as next and the Cypher-consumers question as open. All four are done; this handoff overwrites it.
- 01:37 handoff § "Open questions" item 4 (Cypher consumers vs v1.13.0): answered, none affected (see the table above). Item 3 (SSH key): SSH push worked three times in this session, so the HTTPS fallback was not needed today.
- 01:37 handoff § "New gaps": the vector step that skips unreadable rows is fixed (#788, another session), and #787 seeded the follow-ups. Do not re-seed them.
- The user said that "graphdb supports communication between different graphdb servers" (relayed by the snare session). The code at `main` has no such link. If a doc or memory says otherwise, it is wrong; `pkg/cluster/doc.go:8-15` and `pkg/wal/apply/apply.go:1-20` are the evidence.

## Open questions for the user

1. Seed a coord task for the API-key tenant gap (§ "New gaps")?
2. `docs/STABILITY_POLICY.md:13-34` covers `/query` as REST API and calls "changing default behavior in a way that alters results for an unchanged request" a major-version change. v1.13.0 and now #790/#791 ship Cypher Breaking changes in minor releases. Release v1.14.0 as a minor, as before, or state a Cypher exception in the policy?
3. Carried from 01:37: request a CVE for GHSA-73jr-qf3w-93fx?
4. Carried from 01:37: check the Docker image `dd0wney/graphdb:1.13.1`?

## Next-session prompt (paste-ready)

```
Read docs/internals/design/SESSION_HANDOFF_2026-12-15-0533Z.md first.
Ask the user its four open questions (API-key tenant task; stability policy vs minor Cypher breaks; CVE; Docker 1.13.1).
If the user asks for v1.14.0: tag the code commit on main after main CI is green, then the documents PR
(CHANGELOG [1.14.0], README pointer, docs/ROADMAP_post_1.0.md, Helm Chart.yaml appVersion).
Else take the next v1.4-cypher-* task from coord, red-first, one PR each; run pkg/queryutil and pkg/api in every Cypher gate.
v1.4-cypher-skip-limit-parameter shares the TokenLimit/TokenSkip case in pkg/query/parser.go with #790.
Do not touch the ci/retention-and-concurrency worktree; another session owns it.
"Merge on green" is per session: ask one time; never for a release or the handoff PR.
End with the session-handoff skill.
```
