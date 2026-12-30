# Session handoff — 2026-12-30 02:35 UTC

**Date**: 2026-12-30 (one session, compacted once: two Cypher fixes, and a security fix with the v1.16.1 release; 5 PRs merged into `main` and 1 into `release/v1.16.x`)
**Outgoing model**: Claude Opus 5.6
**Delegation**: four runs, all on Sonnet through the agent definition. `reviewer` on #807: GO, and its two findings (an incomplete changelog entry, a weak `MERGE` test) were real. `reviewer` on #808: NO-GO, because two tests passed with a filter that accepts everything and one contract sentence was false; all real. `security` on the first masking fix: NO-GO with four defects, among them a `CALL` + `UNWIND` that still gave the clear value. `security` on the corrected fix: NO-GO, no new leak, one cost fault (12 s for 100,000 rows with `auto_detect`). The main loop reproduced each finding before it fixed it. **The last correction, the cost fix, had no third review**; a cost test covers it.
**Format defined in**: `CLAUDE.md` § "Preparing a new session (handoff convention)"

## TL;DR

**v1.16.1 is released with a public advisory** (GHSA-p4rc-4hq9-4662, medium, CVSS 6.5): from v0.4.0 to v1.16.0 a tenant masking policy did not cover query columns, search text and GraphQL edge properties. `main` has the same fix, plus two Cypher fixes that are not released yet, one of them Breaking.

## What's done this session

| PR | Title | Notes |
|---|---|---|
| #805 | chore(coord): seed seven traversal and retrieval defects | From the session before; merged here, and its seven tasks applied. |
| #808 | fix(query): ignore refused patterns inside a string literal | Closes `v1.4-query-sanitizer-skip-literals`. The user accepted the change to the security filter. CC17 has a new control. |
| #809 | fix(masking): apply the policy to query columns, search text and GraphQL edges (v1.16.1) | Into `release/v1.16.x`, not `main`. The first fix (`f0f8fa7`, an earlier session) covered query columns only, and missed one form of them. Search text, retrieval text and GraphQL edges were added here. Also fixes a server crash: two `tokenize` calls at one time wrote a shared map. |
| #807 | fix(query): match a path whose first node has no variable | Breaking. Closes `v1.4-cypher-anonymous-start-node-no-rows`. `MERGE` of such a path wrote a duplicate on every run; the upgrade does not remove them. |
| #810 | fix(masking): the same fix for `main` | The merged tree is equal to the tree that was tested together with #807. |

Release v1.16.1: SSH-signed tag on `31ff2c9`, 11 assets with the same names as v1.16.0, Docker image published, a security notice at the top of the release page.

Merged after the previous handoff (2026-12-24 07:21 UTC) by other sessions, with no handoff of their own: #802 (REST strings in full), #803 (Track X), #804 (v1.16.0), #806 (words outside ASCII in full-text search, link lists).

## Current state

- `origin/main` HEAD: `388d3b4` (#810).
- Open PR: **#811** (`docs/planning-v1.16.1`): planning document, the advisory number in the changelog and roadmap, and two seeded tasks. Its CI ran when this was written. The user agreed to merge on green.
- `[Unreleased]` on `main`: two Breaking entries of #806, the Breaking entry of #807, and #808. That makes the next release a minor one by present practice (see open question 1).
- Branches: `release/v1.16.x` stays for later patches. The worktree `../graphdb-wt-ci` belongs to another session; do not touch it. `../graphdb-wt-projection` (`f0f8fa7`, contained in #809) and `../graphdb-wt-text-search` (#806, merged) are clean and look obsolete, but this session did not make them.
- Uncommitted: `.handoff.md` and `.handoff-2026-12-24-graphdb.md` in the main checkout are untracked local notes; do not commit them.
- Gates on the code of #810: `make test-local` (55 packages), golangci-lint v2.15.0 (0 issues), `gofmt -s`, `make contract-guard`, and 12 green CI checks. `-race` ran on the five changed packages of the release branch, not on `main`. The masking random test also passed 500,000 queries with five other seeds. On `main` at `388d3b4`, Lint and Docker were green; Tests and Benchmarks still ran.
- Not checked: nobody downloaded the v1.16.1 assets or pulled its Docker image, and `scripts/consumer-drive.sh` did not run.

## What's next

Order of `docs/NEXT_STEPS_2026-10-08.md` (as changed by #811):

1. **Track G item 1, `v1.4-tenant-registry-persistence`** — tenants, quotas and suspensions are lost at a restart. Design first. `v1.4-search-index-definitions-persist` depends on it.
2. **Track G items 2 and 3** — `v1.4-traverse-breadth-first` (nodes missing with no sign) and `v1.4-retrieve-documented-defaults`. Trial patches of an earlier session are in `/tmp/claude-1000/s/280268501025/scratchpad/wiki-feedback/` if the directory still exists.
3. **Track X item 1**, `v1.4-btree-audit`.
4. Parallel and small, both new and seeded in #811:
   - `v1.4-query-filter-refuses-correct-queries` — `MATCH (file:File)`, `MATCH (data:Dataset)` and `n.onload` answer 400. Recommended: remove the web-page patterns, keep the null-byte and length checks.
   - `v1.4-server-log-holds-stored-value` — the error of a failed `CALL algo.*` prints its argument into the log.
5. **Release v1.17.0** when the user asks.

### New gaps not yet on the planning doc or in coord

- `/v1/retrieve` prints raw bytes for a value that is not text when it builds the fallback text of a node (`string(v.Data)` in `pkg/retrieval/retrieval.go`). Read in the code, not reproduced.
- The scores of `/vector-search` and the filters of GraphQL and Cypher let a caller test a masked value. This is documented in `docs/COMPLIANCE.md` 4.4 as a limit, not a defect: a masking policy is not access control.

## Stale assumptions to retire

- `docs/NEXT_STEPS_2026-10-08.md` before #811: Track C items 3 and 3a are open, and the release table ends at v1.16.0. #811 corrects both. If it did not merge, apply it first.
- `SESSION_HANDOFF_2026-12-24-0721Z.md`, open questions 1 and 3: answered. Patterns in a literal are accepted (#808), and a REST value is stored in full (#802).
- `CHANGELOG.md` `[Unreleased]`, the entry about the links of a variable-length pattern (#806), says that the masking policy "now applies to these links". v1.16.1 already masks them. Correct the sentence when the section becomes a release; what is new there is the form of each link.
- "A masking policy covers REST and GraphQL" was true only for whole nodes and relationships before v1.16.1. A new surface that returns stored data is not covered on its own: each one calls the policy itself.

### Three traps this session hit

- **GitHub refuses a release branch that starts at a tag** (GH007, its email privacy check on the tip commit). Start at the tag plus the release's changelog commit, made with the local git identity (`--reset-author`). Do not create the ref through the API to skip the check.
- **A test that expects "400" does not test the filter.** The parser and the executor also answer 400. Assert the message, and run the test one time with a filter that accepts everything.
- **A masking test on a few named queries finds little.** The named tests of the first fix passed while `CALL` + `UNWIND` still leaked. The random query test, written after the review, fails on that code.

## Open questions for the user

1. `docs/STABILITY_POLICY.md` calls a change that alters the results of an unchanged request a major-version change, but v1.13.0 to v1.16.0 shipped such changes as minor releases, and `[Unreleased]` holds three more. State a Cypher exception, or change the practice?
2. `v1.4-rest-property-encoding-rule`: must REST keep the HTML escape of text? Tell the Ulysses session before a change.
3. Remove the two worktrees `../graphdb-wt-projection` and `../graphdb-wt-text-search`?
4. Carried: a coord task for the API key that has no tenant? A CVE for GHSA-73jr-qf3w-93fx, and now for GHSA-p4rc-4hq9-4662? A check of the published Docker images?

The user answered "proceed with recommendations" to a report that recommended the removal of the web-page patterns; the question at its end named only the coord task. Confirm the removal in one line before the PR.

## Next-session prompt (paste-ready)

```
Read docs/internals/design/SESSION_HANDOFF_2026-12-30-0235Z.md first, then Track G in docs/NEXT_STEPS_2026-10-08.md.
If #811 is still open and green, merge it (ask one time for "merge on green"; it is per session).
Take graphdb:v1.4-tenant-registry-persistence: tenants, quotas and suspensions are lost at a restart. It needs a design before code
(where the registry is stored, its own version field like rules.json and keycheck.json, an encrypted store, a damaged file).
Give the alternatives with pros and cons, get the user's choice, then build it red-first.
Small items that can go in between: v1.4-query-filter-refuses-correct-queries (tell the Ulysses session first, CC17 pins the refusal)
and v1.4-server-log-holds-stored-value.
Any new REST, GraphQL or Cypher path that returns stored data must apply the tenant masking policy: extend
pkg/api/query_projection_masking_random_test.go or text_masking_test.go in the same PR.
After any merge that crosses a release, check that CHANGELOG entries are still under [Unreleased].
Do not touch the ci/retention-and-concurrency worktree; another session owns it.
End with the session-handoff skill.
```
