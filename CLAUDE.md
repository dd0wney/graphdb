# Project guide for Claude Code agents

Repo-specific instructions to make agent iteration cheap. Loaded automatically by Claude Code when working in this directory. Pairs with the user's global `~/.claude/CLAUDE.md`; this file should only contain things that don't apply elsewhere.

Keep this file under ~200 lines. If something only matters once a quarter, it doesn't belong here.

## Orient first — read these before doing substantive work

In this order:

1. **`docs/CAPABILITIES_2026-05-10.md`** — what exists in `pkg/` + `cmd/` + the enterprise repo, with maturity tags. Read this before claiming anything is "missing" or "scaffolding only" — coarse grep is misleading because the codebase is large.
2. **`docs/NEXT_STEPS_2026-10-08.md`** — current planning checkpoint (rebuilds the queue from coord after v1.5.0–v1.7.0 in five ranked tracks; records that roadmap themes are milestones, not version numbers). Task state lives in coord (`coord status graphdb`); this file ranks it. The header date is the source of truth; if a newer `NEXT_STEPS_<DATE>.md` exists, that supersedes. (Chain: `2026-05-10` → `05-13` → `05-14` → `05-15` → `06-03` → `06-17` → `06-18` → `10-08`; earlier docs are historical only.)
3. **`docs/internals/design/AUDIT_*_2026-05-06.md`** — multi-specialist audits (architecture, security, performance, code-quality). Most of the current work derives from these. Skim only if your task touches the named area.

If the user names a task by track letter (`A4-edges`, `H2`, `F1.1`, `S1`, etc.) or audit-finding ID (`CRIT-1`, `HIGH-2`), that resolves via `NEXT_STEPS_<DATE>.md` or the audit docs. Don't guess what these mean — look them up.

## Open-core: a sibling private repo exists

graphdb is dual-repo:

- `dd0wney/graphdb` (this repo, public): OSS core + plugin/license framework.
- `dd0wney/graphdb-enterprise` (private): `.so` plugin implementations.

Before claiming a feature is "missing" or that a `pkg/plugins`-style interface is "scaffolding," check what's in the enterprise repo via `gh api repos/dd0wney/graphdb-enterprise/contents`. The OSS-only inspection lies — `prometheus-metrics` (advanced monitoring) and `r2-backup` already ship there; 4 more named in `docs/ENTERPRISE_PLUGINS.md` are unbuilt but documented.

This caught the productization-gaps PR (#71) — corrected in `docs/CAPABILITIES_2026-05-10.md`. Don't repeat the pattern.

**The inverse direction also bites**: the gemini-bulk archive (`origin/archive/gemini-bulk-2026-05-13`) imports packages that **don't exist on OSS main**. C6 sizing (2026-05-13) found that `pkg/query/procedures.go` imports `pkg/gnn` (Subset 🟢 spike) and `pkg/intelligence` (Subset 🟡 mock-prone) — both absent from this repo *as of 2026-05-13*. (Update 2026-06-02: `pkg/intelligence` has since landed on main — the Track-R auto-embed/LSA-embedder work lives there; `pkg/gnn` remains absent.) The archive was prepared against a tree that included unbundled experimental packages; what compiled there won't compile here. Before lifting from the archive, `git ls-tree origin/archive/gemini-bulk-2026-05-13^3 -- <path>` for the target files AND `grep -E '^\s*"github\.com/dd0wney/cluso-graphdb/' <file>` to enumerate imports, then verify each import resolves on current main. If it doesn't, the lift narrows — sometimes substantially (C6 collapsed from 3 procedures to 1 because of this).

## Repo layout quick reference

- `pkg/` — 42 packages. `storage` and `query` are the largest (~50/30 test files); see `CAPABILITIES_2026-05-10.md` for the per-package map.
- `cmd/` — 24 binaries. **`cmd/server` is the production REST server** (what the Dockerfile and goreleaser build); `cmd/graphdb` is a hardcoded trust-network *demo*, despite the flagship name — easy to trip on (also noted in `TRACK_R_AUTO_EMBED_DEPLOYMENT_VERIFICATION_2026-06-02.md`). `cmd/benchmark*` are 13 separate exercisers (proliferation; consolidation might come later).
- `workers/graphdb-client/` — first-party TypeScript client for Cloudflare Workers.
- `clients/go/` — first-party Go client SDK (own module; v1.3 track, #458). Has its own `go-client` CI workflow; run its tests from inside the directory, not via `./clients/go/` from the root module.
- `docs/` — heavy on `AUDIT_*.md` and `NEXT_STEPS_*.md`; sparse on customer-facing onboarding (a productization-gap, see `CAPABILITIES_2026-05-10.md`).

## Common workflows

### Build, test, lint at CI's surface

```bash
go build ./...
go vet ./...
go test ./pkg/<area>/ -short -timeout 90s -count=1     # pkg/storage needs -timeout 300s (suite runs ~120-170s as of 2026-06)
go test -race ./pkg/storage/ -count=3 -timeout 300s   # for storage/concurrency changes
golangci-lint run ./...                                # MUST pass before PR; CI cap is "same issue × 3"
gofmt -s -l ./pkg ./cmd                                # MUST be empty; plain `gofmt` is a WEAKER gate
make contract-guard                                    # consumer registry vs the tests that enforce it
```

**The local `golangci-lint` must be built with a Go at least as new as the
`go.mod` floor (1.27.0 since 2026-09-03).** A golangci-lint built with an older
Go refuses the module before any analyser runs:
`can't load config: the Go language version (go1.26) used to build golangci-lint
is lower than the targeted Go version (1.27.0)`. `make lint-local` dies the same
way, exit 2. That is an environment error, not a result about the code. CI pins
v2.13.2 (`lint.yml`); v2.13.0 was the first release built against go1.27.
Either install it, `go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.13.2`,
or run CI's exact linter without installing:
`go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.13.2 run ./pkg/... ./cmd/...`
(the path list, not `./...`, keeps the gitignored `enterprise-plugins` tree
out of it). Built with go1.27 it typechecks the whole module, so all eleven CI
linters run locally, govet and staticcheck included. See
`docs/internals/design/GATE0_GO127_RESULTS_2026-09-03.md`.

**The ceiling bites too: on go1.27.4 the `go run …@v2.13.2` line above fails
(checked 2026-11-30).** Every package reports `typecheck` errors with `export
data version 5 is greater than maximum supported` before any analyser runs,
while `go vet` passes on the same package — the tool cannot read the newer
toolchain's export data. That is an environment error, not a result about the
code, and it is not what CI sees (CI runs v2.13.2 under Go 1.27.0). Locally,
use a golangci-lint built with the local Go — v2.15.0 built with go1.27.4
lints the module and passes `make lint-local-selftest` — and say which version
ran. CI stays the exact gate. Do not download a toolchain to make v2.13.2 work
without asking.

`make lint-local` still runs nine of the eleven: `scripts/lint-local.sh`
generates a config from `.golangci.yml` with govet and staticcheck removed from
the `linters.enable` block, a leftover from when a build-Go-vs-target-Go gap
made those two fail to typecheck. `make lint-local-selftest` proves it can
report a finding. Two things it will not do, both deliberate:

- It never claims to be CI. Run the pinned version above for that.
- A package that fails to load exits 2, not 1. The analysers did not run on it,
  so that is not a result about the code.

The errcheck finding that failed PR #494 would have been caught by this.

**`gofmt` is not the format gate; `gofmt -s` is.** `.golangci.yml` sets
`gofmt.simplify: true`, so CI's lint job rejects what plain `gofmt` accepts — an
empty `import ()` block, for one. PR #485 was formatted with `gofmt`, passed the
`Run go fmt check` step (which used `go fmt ./...`), and failed `golangci-lint`
on the same commit. Two format gates that disagree cost a round trip every time
the weaker one is the one you run. The CI step now uses `gofmt -s -l ./pkg ./cmd`.

**`enterprise-plugins/` is not in the repository at all.** `.gitignore:151`
excludes it, and `git ls-tree -r HEAD` finds zero files under it. A clean
checkout has no such directory: `git archive HEAD` into an empty tree, then
`go build ./...`, exits 0 with no output (verified 2026-08-29, with a
deliberately broken file as the positive control).

The directory exists only in a local working tree, mirrored from
`dd0wney/graphdb-enterprise`. In such a tree `go build ./...` fails with 7
errors, because `r2-backup` has no `go.mod` of its own and its AWS imports
join the root module. 16 files there are not `gofmt -s` clean, and both
plugins still import the pre-rename path `github.com/dd0wney/cluso-graphdb/...`.

**That failure is an artefact of your worktree, never of the repository.** Do
not report it as a repo defect, and do not try to repair it here — the path is
gitignored, so the fix belongs in the enterprise repo. Until 2026-08-29 this
paragraph said "`go build ./...` fails there on a clean checkout". That was
wrong, and it cost a session a recommended fix for a problem that does not
exist.

`/preflight` runs an equivalent set; `/review` checks the diff before commit.

**`make test-local` runs the package tests inside a private network namespace,
because Portmaster (the Safing application firewall) can drop a loopback SYN
to a closed port on this machine and outlast a test's dial timeout** — seen as
`pkg/auth/oidc` `TestOIDCHandler_Callback_Success` hanging to a 136 s timeout
on a 127.0.0.1 dial (auto-memory `localhost-connect-timeouts-are-portmaster`).
A new network namespace has its own loopback and none of Portmaster's
netfilter hooks, so a closed port there is refused at once instead of hanging.
`scripts/lib/netns.sh` is a copy of graphdb-coord's library of the same name
(header comment names the origin commit); `make netns-selftest` proves the
namespace isolates and that the check can report a failure to isolate, not
only a pass. On a host that cannot make a private network namespace,
`test-local` falls back to a direct run and prints a warning line naming the
reason — it does not fail silently into the slower, flakier path.

### Pre-PR

Per the user's global `CLAUDE.md`, run `/review` then `/preflight` before opening a PR.

Always pass `--delete-branch` to `gh pr merge` so squash-merged branches don't accumulate as stale local references — that debt was the H3 task this repo just closed (#69).

### Red-first: a test that has never failed is not evidence

Every fix lands with a test that was **seen to fail against the pre-fix code**,
and the pull request says what it printed when it did.

This is not ceremony. On 2026-08-28 the repository found 13 defects, and 3 of
them were in the test apparatus rather than the system: a coverage floor taken
from the wrong machine, a `-tags nng` job that compiled an identical file set,
and an N-sweep that asserted a wrong invariant about itself. A fourth, the
metamorphic tests, asserted nothing at all while appearing to pass. A test
nobody has watched go red is the artefact most likely to be lying.

The registry in `docs/CONSUMER_CONTRACTS.md` has required this for contracts
since Track Q. It applies to every test, not only those rows.

Two mechanics make it cheap:

- To prove a new test is a gate, revert the fix and run it:
  `git checkout <pre-fix-sha> -- <source files>`, run, restore with
  `git checkout HEAD -- <dir>`. Record the seed or the operation count at which
  it failed.
- `scripts/contract-guard-selftest.sh` is the pattern for a gate that is a
  script rather than a test: build a fixture for each way the check should fail,
  and assert the exit code.

### Consumer contracts

graphdb owns regression tests for behaviours its downstream consumers depend on. See
`docs/CONSUMER_CONTRACTS.md` (catalogue + growth rule) and `grep -rn "CONSUMER CONTRACT:" pkg/`.
When driving a consumer surfaces a divergence, fix it in graphdb with a tagged contract test +
a catalogue row. `scripts/consumer-drive.sh` runs the real consumers on demand.

### Atomic-commit convention

PRs are squash-merged with `(#NN)` suffix on main (see `git log --oneline | head`). Multi-commit PRs are fine while in flight — squash collapses them. Within a PR, prefer the structural / lock-grain / bench split that A4 (#67) and A4-edges (#70) used: each commit self-consistent, last commit captures the verification numbers.

## Idioms specific to this repo

### Tenant scoping (`*ForTenant` convention)

Every public storage method has a `Foo` (tenant-blind, legacy) and `FooForTenant` (tenant-strict) pair. New code goes through `FooForTenant`. Cross-tenant lookups return `ErrNodeNotFound` / `ErrEdgeNotFound` (NOT a distinct error) to avoid existence-leak side channels. See `pkg/storage/node_operations.go:GetNodeForTenant` for the canonical example.

### Partitioned shard maps + per-shard locks (A4 / A4-edges idiom)

`gs.nodeShards [256]map[uint64]*Node` and `gs.edgeShards [256]map[uint64]*Edge` are partitioned by `id & shardMask`. Helpers in `pkg/storage/storage_helpers.go`: `lookupNodeShard` / `storeNodeInShard` / `deleteNodeShardEntry` / `nodeCount` (and edge variants), plus `forEachNodeUnlocked` (node-only — the `forEachEdgeUnlocked` variant was removed in #261). Rules:

- **Readers** (`GetNode`, `GetEdge`): take `rlockShard(id)` only.
- **Writers** (`Create*`, `Update*`, `Delete*`, cascade helpers): take `gs.mu.Lock` for global indexes (`nodesByLabel`, `edgesByType`, `outgoingEdges`, `incomingEdges`, tenant indexes) PLUS `lockShard(id)` for the shardmap mutation.
- **Cross-shard ops** (DeleteNode cascading edges): collect IDs, sort by shard index, acquire in order. (Currently moot because `gs.mu.Lock` serializes writers, but the discipline matters if that ever changes.)

If you add a third partitioned structure, mirror this exactly. Don't re-invent.

### Atomic + lock-free counters

`closed atomic.Bool`, `nextNodeID` / `nextEdgeID` use `atomic.AddUint64`. Per-tenant counters use atomics with underflow protection (`atomicDecrementWithUnderflowProtection`).

### Snapshot format stability

`rules.json` (ADR 0001, the uniqueness-rules registry, `pkg/storage/uniqueness_rules.go`) is a **third** on-disk artefact in the same data directory, with its own `version` field (1; an encrypted store writes version 2, sealed with the store's engine) independent of both snapshot formats below — changing the registry's shape never bumps a snapshot version, and vice versa. `keycheck.json` (the encryption key check, `pkg/storage/keycheck.go`) is a **fourth** such artefact with its own `version` field (1), written only by an encrypted store. `tenants.json` (the tenant list and the masking policies, `pkg/storage/tenant_document.go`, ADR 0004) with the empty `tenants.marker` is a **fifth**: `version` 1, or 2 when sealed. Its content is `pkg/tenant/registry_codec.go`, which refuses an unknown field, so a new field needs a new version.

There are **two** on-disk snapshot formats:

1. **JSON (default)** — `snapshot.json`, a flat `map[uint64]*Node` / `map[uint64]*Edge` even though in-memory storage is partitioned. `flattenNodesForSnapshot` / `rebucketSnapshotNodes` (and edge variants) handle the conversion.
2. **mmap binary (`snapshot.mmap`, magic `GMNP`, version 4)** — written when `StorageConfig.UseMmapSnapshot` / `GRAPHDB_STORAGE_MODE=mmap` is set (graphdb ask #1, "cheap reopen"). Layout: header → node records + dense dir → edge records + dir → CSR adjacency (out/in runs + combined dir) → membership section (per-tenant node/edge enumeration + by-label/by-type inverted runs + dir) → metadata blob. Reopen maps the file and serves nodes/edges/indexes lazily from it (open ~7ms, membership lookup ~11ms at 937k nodes). **mmap mode is plaintext-only and in-memory-adjacency-only** — encrypted stores and `UseDiskBackedEdges` fall back to the JSON path. **On by default since v1.2 (#447)** — opt out with `UseMmapSnapshot:false` (library) or `GRAPHDB_STORAGE_MODE=json` (cmd). This file said "off by default" until 2026-08-28; the flip landed in #447 and the doc was not updated with it.

**Both formats carry an additive `WALBoundaryLSN` field since #611 (2026-09-14)** — the WAL LSN the snapshot covers, in `snapshot.json` and in the mmap metadata blob; absent reads as 0 and skips nothing, so no version bump. `replayEntry` skips WAL entries at or below it. This only works because the WAL LSN is **monotonic for the life of the data directory**: `Truncate` keeps the counter on every backend and the constructor raises it to the recorded boundary (`RaiseLSNTo`) before replay. A binary from before #611 resets the LSN on truncate; the guard for that downgrade is coord `graphdb:v1.4-boundary-lsn-downgrade-guard`.

**Do not change either on-disk format without a version bump** — the snapshot file is customer-data-equivalent, and graphdb's format is load-bearing across external consumers. For the mmap path specifically, the correctness gate is a **JSON↔mmap public-interface equivalence oracle** (`fingerprintTenant` / `assertFingerprintEqual` in `pkg/storage/mmap_reopen_test.go`): an mmap-reopened store must enumerate byte-identically to the same store via JSON. Strengthen that oracle before relying on any new mmap optimization. (`CheckInvariants` — promoted out of the test binary in #468 — dispatches on representation. The mmap path (#474) rebuilds ground truth as `shard records ∪ (mmap base records − tombstones)`, shard winning, from raw records rather than the membership helpers — those fuse base and overlay and are the thing under test. Since 2026-09-07 both paths run the same three checks over the adjacency lists, the vector index and the property indexes (`checkAdjacency`, `checkVectorCounts`, `checkPropertyIndexes` in `invariants.go`), each with an mmap teeth test that corrupts the structure by hand. Since this change the mmap path also runs the same count-chain checks (`stats` and `tenantStats` against the live record set) and a sticky-key check (every label/type a live entity carries is a key of `nodesByLabel`/`edgesByType`, not necessarily a bucket member) as the shard path. `ErrInvariantsUnsupported` means one thing only: a snapshot with no membership directory. This paragraph was corrected three times on 2026-08-28 (#471, #474 and a third edit) and again on 2026-09-07 and 2026-09-08 — it tracks fast-moving code, so verify it against `pkg/storage/invariants.go` before relying on it.)

### `//nolint:` per-site convention

`//nolint:` directives MUST include a reason after the lint name. Plain `//nolint` is rejected by lint policy. See `docs/internals/design/AUDIT_code_quality_2026-05-06.md` and PR #63 for the rationale.

### `getEdge` / `getNode` benchmarks: prevent Clone elision

When writing benchmarks that mirror production paths (e.g., comparing a per-shard-RLock variant to a `gs.mu.RLock` Legacy baseline), the compiler will dead-code-eliminate `Clone()` if the result is unused. Use `var benchSink atomic.Pointer[T]` and `benchSink.Store(...)` to force the allocation. See `pkg/storage/bench_concurrent_read_test.go` for the pattern.

## Known infra patterns

- **Historical: CI Ubuntu matrix-test jobs (`test-verbose`, `test-race`) consistently exited 143 with `runner has received a shutdown signal`.** Closed 2026-05-13 by **PR #181** moving the matrix `test` job to macOS-only. Cause was external SIGTERM (NOT internal `go test -timeout`, NOT race-detector OOM — PR #159 ruled out OOM by capping `-p 2` with no observed change); likely account-level concurrent-job contention or runner-pool eviction. Non-matrix Linux jobs (`coverage`, `benchmarks`, `build`, `tagged-build-nng`) still run on `ubuntu-latest` and could theoretically hit the same pattern under heavy contention, but historically haven't because they're short-running and unparallel. Re-investigate if they start failing on those jobs.
- **Historical: CI benchmark workflow consistently failed on the comment step.** Closed 2026-06-10 by **PR #368**: the workflow had no `permissions:` block, so the read-only default token 403'd on `createComment`. Fixed with `pull-requests: write` + a same-repo gate + `continue-on-error` on the comment step. **Green now means green** — `UNSTABLE` on any PR is a net-new failure needing investigation, no longer a tolerated normal state. (Fork PRs skip the comment step by design — read-only token.)
- The matrix-test Linux exit-143 SIGTERM cause is also closed (PR #181). With both historical patterns fixed, there is no expected-failure set to classify against.

## Known pitfalls

- **`git branch -d <squash-merged>` refuses** because the squashed commit on main is content-equivalent but not ancestor-equivalent to the branch tip. Use `-D` after verifying the PR is merged via `gh pr list --head <branch> --state merged`. Or just `--delete-branch` at merge time.
- **A planning-doc row that cites `file:line` goes wrong in silence, and nobody notices until someone navigates by it.** The `NEXT_STEPS` V1-spike row cited `match_path.go:94`, `:158-163`, `:182-210`. Those were right at `a07150e`, wrong by `d6bcaae`, and wrong again after #563 — three times, across two handoffs, each time discovered only when a session re-read the file. A line number in a doc is a claim with no test behind it. When you write one, say which revision it was read at; when you find one, re-read it before acting, and if the row is being updated anyway, add "do not navigate by these" beside the historical numbers rather than silently refreshing them.
- **`gh pr merge` merges on the SERVER, so your local `main` is behind the moment it returns.** A later `git fetch` moves `origin/main` while the local `main` ref stays where it was, and a `git log` or a `sed -n` against the worktree then describes the pre-merge tree. Always `git checkout main && git pull --ff-only` before reading or branching from main after a merge. The failure is silent — the files are simply the old ones.
- **`gh pr merge` deletes the LOCAL branch when `--delete-branch` is passed** (in addition to the remote). A subsequent `git branch -D <name>` will error with "branch not found"; that's expected, not a problem.
- **`gh pr merge --delete-branch` on a stack-bottom PR auto-CLOSES dependent PRs (it does NOT retarget them).** When you delete the branch a dependent PR is based on, GitHub closes the dependent and refuses to reopen it (`gh pr reopen` fails with `GraphQL: Could not open the pull request`; `gh pr edit --base main` is rejected on closed PRs). When merging a stack: either retarget the dependent first (`gh pr edit <dep> --base main` *before* merging the parent — cleanest), or merge the parent without `--delete-branch` and clean the stale branch later. Recovery if it happens: rebase the orphan locally (`git rebase --onto origin/main <old-base-tip> <orphan-branch>`), force-push, open a fresh PR. Costs ~5 min + one extra PR number per orphan.
- **The cluster code (`pkg/cluster/`, ~2,800 LOC) is real but its production wiring is unverified.** The planning doc says "single-node assumption baked in" — the honest interpretation is "no sharded write path." Don't claim the cluster is unwired without checking; don't claim it's production-ready without checking either.
- **`pkg/compliance` exists with GDPR/SOC2 controls.** F3 ("Compliance API not started") is about the HTTP-API surface, not the framework itself. Scope F3 narrowly.

## When in doubt, ask the user

This codebase has had multiple audits and the planning doc sometimes misframes things (the cluster + compliance examples above). When the planning doc and the code disagree, **trust the code, then surface the discrepancy to the user** — don't silently work around the planning doc.

## Tooling notes

- `golangci-lint` is configured with `max-same-issues: 3` (per `.golangci.yml`); cleanup PRs that touch many files often need 1-2 follow-up runs because new findings surface as originals clear. Plan the lint sweep accordingly.
- The repo's bench harness is reusable across data types — see `bench_concurrent_read_test.go` (nodes) and `bench_concurrent_edge_read_test.go` (edges) for the template if you partition a third data type.

## Preparing a new session (handoff convention)

When a session is about to end with substantive multi-PR work (≥3 merged PRs, or any work that left non-obvious state), write a session handoff at `docs/internals/design/SESSION_HANDOFF_<YYYY-MM-DD>-<HHMM>Z.md` before stopping. The next session opens by reading the most recent one.

**Skill**: `session-handoff` (`.claude/skills/session-handoff/SKILL.md`) automates this — it gathers state, fills the 7-section template, and opens a PR. Use it instead of writing the doc by hand. The convention below is what the skill follows; if you're inspecting why the skill produces what it does, this is the spec.

**Filename format**: `SESSION_HANDOFF_<YYYY-MM-DD>-<HHMM>Z.md` — UTC date + 4-digit 24-hour time (no separator), explicit `Z` suffix for UTC. Example: `SESSION_HANDOFF_2026-05-10-0208Z.md`. The time component is required because multiple handoffs can land in the same calendar day; UTC avoids timezone ambiguity. Pull the time from `git log -1 --format="%aI"` on the previous commit (or `date -u +"%Y-%m-%dT%H:%MZ"` if writing pre-commit).

**Distinct from `docs/HANDOFF_<DATE>_<TOPIC>.md`** — those are task-focused (one deliverable, full implementation brief, see e.g. `HANDOFF_2026-05-06_VECTOR_SEARCH_PROPERTY_FILTER.md`). `SESSION_HANDOFF_<YYYY-MM-DD>-<HHMM>Z.md` is session-state-focused (what shifted, what's queued, what to retire).

A session handoff should contain, in order:

1. **TL;DR** — one or two sentences on what changed at the project level.
2. **What's done** — this session's merged PRs, one line each. Include PR numbers.
3. **Current state** — `main` HEAD commit, open PRs (if any), open branches (if any), uncommitted changes (should be none — flag if not).
4. **What's next** — the ranked queue from the planning doc, with notes for any items the session moved (e.g., "A4-edges is now done, removed from the queue").
5. **Stale assumptions to retire** — anything in the user's auto-memory or in `NEXT_STEPS_<DATE>.md` that this session's work invalidated. Be specific: name the file, the line range, the corrected claim. The next session should be able to update the planning doc / refresh memory from this list alone.
6. **Open questions for the user** — decisions that came up but weren't resolved. The next session opens by either resolving these or by acknowledging them and proceeding.
7. **How to use this handoff** — a one-line pointer (e.g., "Read this first, then `NEXT_STEPS_<DATE>.md`, then act").

**Don't bundle a handoff into a task PR.** The handoff is its own commit/PR (single-file diff, fast review, doesn't churn alongside code). If the session also produced a planning-doc update, those can land in the same PR.

**Don't rely on the auto-memory system to substitute** — memory is per-user, the handoff is per-repo. A different agent (or a different model) reading this repo cold should be able to pick up where the previous session left off using only the handoff + the planning doc.

## Project-level skills available

Single-agent / session-lifecycle skills live in `.claude/skills/<name>/SKILL.md` in this repo:

| Skill | When | Output |
|---|---|---|
| `session-handoff` | At session-end with substantive multi-PR work, or "prepare a handoff." | `docs/internals/design/SESSION_HANDOFF_<...>.md` + PR. Stops before merge. |
| `planning-doc-update` | After a tracked task closes, or "mark X done in the planning doc." | Targeted edits to `docs/NEXT_STEPS_<DATE>.md` + PR. Single-file diff. |
| `ci-status-triage` | Before merging a PR with any failing check. (Since PR #368 fixed the benchmark comment-step 403, green-is-green — any failure is net-new and needs classification.) | Categorised failure list + merge/hold/investigate recommendation. Doesn't modify anything. |
| `branch-cleanup` | After multi-PR work, or "clean up stale branches." | Local `git branch -D` of confirmed-merged branches. Asks user before bulk delete. |
| `integration-checkpoint` | Long-running branch (>4h) before merging, after high-leverage main changes, when the user says "sync against main." | Clean rebase + re-run tests + advisor confirmation that original framing still holds. |

**Parallel-agent coordination tooling lives in a sibling repo: [`dd0wney/graphdb-coord`](https://github.com/dd0wney/graphdb-coord)**. Extracted on 2026-05-10. Includes `work-claim`, `worktree-spawn`, `merge-coordinator`, `coord-next`, `coord-subtask`, `coord-clusters` skills + `cmd/coord-mcp` MCP server + `scripts/coord-*.sh` operational tooling. The atomic uniqueness primitive that makes the claim semantics correct (`pkg/storage.CreateNodeWithUniquePropertyForTenant`, reached through the uniqueness-rules registry's `CreateNodeWithUniquenessRulesForTenant`, ADR 0001) stayed here in graphdb because it's a useful generic primitive — graphdb-coord is the consumer, and declares the `claim_for_task`/`Claim` rule itself rather than graphdb hardcoding it.

To use the parallel-agent skills, clone graphdb-coord alongside this repo and follow its README.

## Parallel-agent coordination workflow (cross-repo)

When ≥2 Claude Code agents are or might be active on this repo simultaneously, the discipline lives in graphdb-coord; the *primitives* it relies on live here:

- **B-lite atomic uniqueness** (graphdb's `pkg/storage.CreateNodeWithUniquePropertyForTenant`) is what makes concurrent claims for the same task race-free.
- **The uniqueness-rules registry** (ADR 0001, `pkg/storage/uniqueness_rules.go`, `CreateNodeWithUniquenessRulesForTenant`) replaced the old `:Claim`/`for_task` resolver special-case in both `pkg/graphql/mutations_resolvers.go` and `pkg/api/handlers_nodes.go`. graphdb ships no coord-specific knowledge any more: graphdb-coord declares the `claim_for_task`/`Claim` rule itself, via `GRAPHDB_REQUIRED_UNIQUENESS_RULES` at daemon startup and a `POST /admin/uniqueness-rules` call in its bootstrap path.

The user's global `~/.claude/CLAUDE.md` parallel-agent rules ("Never modify shared interfaces without explicit coordination," "Own your directory," "If you need an interface change, stop and propose it — don't implement," "Run full tests before marking any task complete," "Commit frequently with small atomic changes") are the discipline; graphdb-coord's skills + MCP tools are the mechanism.

## What this file is NOT for

- Today's TODO list. Use the planning doc.
- General Go advice. Use the user's global `CLAUDE.md`.
- Long-form architecture narrative. Use `docs/ARCHITECTURE*` (if it exists) or the audit docs.
- Cross-conversation memory. The agent's memory system handles that.
