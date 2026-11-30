# Session handoff — 2026-11-30 08:49 UTC

**Date**: 2026-11-30 (a session from 2026-11-07 resumed after three weeks: it finished the
encryption key check, fixed what it came across, and released v1.13.0; 5 PRs merged)
**Outgoing model**: Claude Opus 5.5
**Delegation**:
- `worker` (sonnet), the final-review fix wave of the key check: stopped when the earlier session
  ended, resumed from its saved transcript, finished the brief. Used after a scoped re-review
  (`reviewer`, sonnet) found all three findings addressed; the main loop then stopped it so it
  could not touch the worktree after the rebase.
- Earlier in the same session (2026-11-07): four `worker` (sonnet) implementers and `reviewer`
  (sonnet, or opus for the constructor and `SetEncryption` changes) per task, plus an opus final
  review. Two Task 3 fix rounds; the final review found one more lockout path.

**Format defined in**: `CLAUDE.md` § "Preparing a new session (handoff convention)"

## TL;DR

v1.13.0 is released from `main`: Cypher now follows the openCypher null, three-valued-logic,
`ORDER BY`, `UNWIND` and `WITH ... SKIP/LIMIT` rules (two Breaking refusals), and an encrypted store
refuses a wrong key at open through a sealed `keycheck.json` (#779). Local `golangci-lint` v2.13.2
cannot run on go1.27.4; the installed v2.15.0 is the local gate (#778).

## What's done this session (2026-11-30)

| PR | Title | Notes |
|---|---|---|
| #779 | feat(storage): refuse a wrong encryption key at open with keycheck.json | Replaced #734 (closed; its spec and plan are this branch's first commits). Rebased over 42 `main` commits; the rebase put the changelog entry inside the released `[1.12.0]` section, and a follow-up commit moved it to `[Unreleased]`. Coord `v1.4-encryption-key-check-artefact` released `done`. |
| #735 | chore(coord): seed v1.4-set-encryption-live-store | Had a merge conflict on the seed file. Fixed by a merge of `main` (the force push was refused); the tree equals the validated resolution. |
| #778 | docs(claude): go run golangci-lint@v2.13.2 fails on go1.27.4 | New `CLAUDE.md` paragraph; see "Stale assumptions". |
| #711 | chore(deps): Bump securego/gosec | Dependabot; merged on the user's explicit word (the classifier refused it inside "merge all"). |
| #780 | chore(release): v1.13.0 changelog, release pointers and chart appVersion | Tag `v1.13.0` on `8b046ff` (#711) after the `main` CI there was green. Release and Docker Publish passed; 11 assets, 6 signatures. Chart `0.1.12`, `appVersion` `1.13.0`. |

## Current state

- `origin/main`: `7070ff6` (#780). Latest tags: `v1.13.0` → `8b046ff` (from `main`), `v1.12.1`
  (from `release/v1.12.x`, not an ancestor of `main`).
- Open PRs: none from this session.
- Local branches: `main`, and `ci/retention-and-concurrency`, which another session's worktree
  `graphdb-wt-ci` holds. Not this session's.
- Worktrees: the key-check worktree is gone (`gh pr merge --delete-branch` removed its branch);
  `git worktree prune` ran.
- Uncommitted changes: none.
- Gates on #779 before push: `gofmt -s` clean, vet clean, `pkg/storage` suite and `-race -count=3`
  green, `pkg/backup` and `cmd/graphdb-admin` green, `make test-local` exit 0, installed
  `golangci-lint` 2.15.0 0 issues. CI green on every merge.

## What's next

From `docs/NEXT_STEPS_2026-10-08.md` and the previous handoff's queue (all `pending` in coord):

1. **Cypher**, red-first, one PR each (carried from the 2026-11-16 handoff):
   `v1.4-cypher-return-limit-zero`, `v1.4-cypher-repeated-skip-limit`,
   `v1.4-cypher-merge-null-property`. Run `pkg/queryutil` in every Cypher gate (TCK baseline).
2. **Track E** remaining: `v1.4-set-encryption-live-store` (design first: `SetEncryption` on a
   store that holds data can leave a mixed-key WAL, a snapshot under the old key, or a plaintext
   `snapshot.mmap`; a crash between the `rules.json` and `keycheck.json` writes belongs here too),
   `v1.4-encryption-envelope-test-cannot-fail`, `v1.4-encryption-key-zeroing`.
3. **Track W**: `v1.4-wal-default-remeasure` (the per-write fsync default; user decision).

### New gaps not yet on the planning doc

- `CHANGELOG.md` `[1.13.0]` (formerly `[Unreleased]`) repeats the headings `Added`, `Changed` and
  `Fixed`; earlier sessions appended new groups instead of adding to the old ones. A tidy-up is
  cosmetic but makes the next release section easier to read.
- The v1.13.0 Breaking refusals (clauses graphdb would run out of text order) can change what a
  consumer sees: such a query now answers HTTP 400. Consumers that send Cypher (snare, mapper,
  graphdb-coord) have not been checked against v1.13.0.

## Stale assumptions to retire

- `docs/NEXT_STEPS_2026-10-08.md` Track E item 5 (`v1.4-encryption-key-check-artefact`, "Next on
  the critical path") → done in #779 (v1.13.0). The critical-path line should move to Track E's
  remaining items or Track W. The releases table stops at v1.12.0; add v1.12.1 (release branch)
  and v1.13.0.
- `CLAUDE.md` § "Build, test, lint": the sentence "run CI's exact linter without installing:
  `go run …@v2.13.2`" is still there; #778 added a paragraph after it saying that this command fails
  on go1.27.4. Read both together until someone rewrites the paragraph.
- `docs/internals/design/NEXT_SESSION_PROMPT.md` (2026-11-16) asked to resolve "v1.13.0" and
  "local lint"; both are resolved (released; #778).

## Open questions for the user

1. Check the Cypher consumers (snare, mapper, graphdb-coord) against v1.13.0's two Breaking
   refusals, or tell them about it?
2. Tidy the repeated headings in `CHANGELOG.md` `[1.13.0]`?

## Next-session prompt (paste-ready)

```
Read docs/internals/design/SESSION_HANDOFF_2026-11-30-0849Z.md first.
Ask the user its two open questions (Cypher consumers vs v1.13.0 Breaking refusals; CHANGELOG headings).
Run planning-doc-update: Track E item 5 done (#779), releases v1.12.1 and v1.13.0.
Then work the Cypher tasks red-first, one PR each:
v1.4-cypher-return-limit-zero, v1.4-cypher-repeated-skip-limit, v1.4-cypher-merge-null-property.
Claim each with `coord claim graphdb:<id>`; release with `--pr N` after merge.
Run `pkg/queryutil` in every Cypher gate. Local lint: the installed golangci-lint, not `go run @v2.13.2`.
"Merge on green" is per session: ask one time; never for a release or the handoff PR.
End with the session-handoff skill.
```
