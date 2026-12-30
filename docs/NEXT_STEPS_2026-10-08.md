# Plan: Next Steps (graphdb) — 2026-10-08

**Predecessor**: [`NEXT_STEPS_2026-06-18.md`](./NEXT_STEPS_2026-06-18.md). Its status updates run to
2026-07-17; everything after that lived in coord and in session handoffs only. This checkpoint
rebuilds the queue from coord (`coord status graphdb`) as of v1.7.0.

**Why a fresh doc**: four months and three releases (v1.5.0, v1.6.0, v1.7.0) since the predecessor,
and the 2026-10-08 session alone seeded about 30 coord tasks. Nothing ranked them as one queue.

**`main` HEAD at write time**: `26de5d2` (#660, the v1.7.0 release).

**Source of truth for task state is coord**, not this file: `coord status graphdb`, and
`coord insight list --task graphdb:<id>` before trusting a title written on 2026-10-08 (two titles
are corrected by insights). This file ranks and groups; it does not track status.

---

## Decision: roadmap themes are milestones, not version numbers (2026-10-08)

The roadmap's minor line named a theme per version (`v1.7.0 — Backup, DR & data protection`,
`v1.8.0 — Connectors & SDK completion`, ...). Releases stopped following it: v1.5.0 shipped the
"v1.4" work and v1.6.0/v1.7.0 shipped correctness fixes. The user decided to decouple them: a
theme is a **named milestone** that ships in whichever minor is next when it is ready, and a
version number says only what `docs/STABILITY_POLICY.md` requires (minor for additive or
behaviour-correcting changes, major for breaking ones). `docs/ROADMAP_post_1.0.md` is updated in
the same PR as this file.

## Releases since the predecessor

| Release | Date | Headline |
|---|---|---|
| v1.5.0 | 2026-10-07 | GraphQL index paging, SDK parity, WAL durability arc, Cypher value conversion, Ulysses contracts |
| v1.6.0 | 2026-10-08 | Cypher silent results (index lookup, edge DELETE/SET), bulk-import WAL guard, mmap record-width refusal, decoder checks, readiness probe |
| v1.7.0 | 2026-10-08 | Cypher MATCH join and repeated clauses, per-row CREATE/MERGE with bound-node reuse and direction, plain-DELETE deprecation |
| v1.8.0 | 2026-10-21 | Cypher implicit grouping (#664), lock release on a panic in storage (#665) |
| v1.9.0 | 2026-10-21 | Node upsert (storage, REST, Go client), uniqueness rules on every REST, Cypher and update write path (Track U items 1–3), stream and telemetry fixes |
| v1.10.0 | 2026-10-22 | Data-directory lock (#695), uniqueness rules in `Batch`/`Transaction` (#692, #698), `StreamNodes` ID gaps (#697), `-host` bind (#701) |
| v1.11.0 | 2026-11-06 | `StorageConfig.Ephemeral` (#712), one uniqueness rule per key (#703), 500 on a registry write failure (#706) |
| v1.11.1 | 2026-11-07 | `DeleteAllNodes` resets counts, tenant ID sets and vectors (#714); no WAL encode without a sink (#715); no bulk-create clone without an observer (#716) |
| v1.12.0 | 2026-11-07 | Encrypted stores seal `rules.json`, and `Storage.SetEncryption` returns `error` (#721); `lsm` `GetStats` lock-order deadlock (#726) |
| v1.12.1 | 2026-11-14 | Patch from `release/v1.12.x` (#758): Cypher writes with a property index honour the full `WHERE`, and a parameter has its value in each query segment (GHSA-fjm7-wf5c-2jhh) |
| v1.13.0 | 2026-11-30 | Cypher follows openCypher null, three-valued logic, `ORDER BY`, `UNWIND` and `WITH ... SKIP/LIMIT`, with two Breaking refusals; an encrypted store refuses a wrong key at open (`keycheck.json`, #779) |
| v1.13.1 | 2026-12-15 | Security patch (#783): a Cypher `vector.similarity` query reads only the caller's tenant (GHSA-73jr-qf3w-93fx, medium) |
| v1.14.0 | 2026-12-15 | Cypher follows openCypher for `RETURN ... LIMIT 0` (#789), `SKIP`/`LIMIT` repeats and order (#790) and null in `MERGE` and `CREATE` (#791), three Breaking changes; a `vector.similarity` query fails on an unreadable record (#788); `query.Query.Limit` is `*int`. Tag on `4b92eec`, documents #793 |
| v1.15.0 | 2026-12-24 | A Cypher string literal keeps text that is not ASCII (#797); an aggregate takes any expression as its argument (#796); two Breaking changes. Tag on `e80fb79`, documents #799 |
| v1.16.0 | 2026-12-24 | REST stores a string in full, and a node or edge that replay cannot read is refused (#802); `POST /query` keeps white space and ends a `//` comment at its line (#800); two Breaking changes. Tag on `ab06b3a`, documents #804 |
| v1.16.1 | 2026-12-30 | Security patch from `release/v1.16.x` (#809, on `main` as #810): a masking policy covers `POST /query` columns, search text and GraphQL edge properties, and `tokenize` no longer crashes the server (GHSA-p4rc-4hq9-4662, medium). Tag on `31ff2c9` |

A new embedding consumer, `oit-cyber/mapper` (session `mapper-6b`), drove most of the 2026-10-08
findings. It pins v1.6.0 and moves to v1.7.0 next.

---

## The queue

Ranked within each track; tracks are ordered by the cost of their worst defect (silent wrong
data first, then hidden failures, then missing features). **D** marks an item that needs a design
or spec before code; **S** a spike.

### Track C — Cypher correctness

1. ~~`v1.4-cypher-implicit-grouping`~~ ✅ **DONE 2026-10-08 (#664)** — non-aggregate `RETURN`
   items are the grouping keys, null is its own group, and ORDER BY a non-key after aggregation
   and `sum`/`avg`/`min`/`max` of an entity are refused. Aggregates inside `WITH` remain:
   `v1.4-cypher-with-aggregates`.
2. `v1.4-cypher-with-undefined-variable` (seeded in #663) — `WITH` binds `nil` for an undefined
   variable (`pkg/query/executor.go`), so a misspelled name after `WITH` writes or matches nothing
   with no error.
3. `v1.4-traverse-truncation-header-alias` — a Ulysses ask. The other ask,
   ~~`v1.4-query-sanitizer-skip-literals`~~, is ✅ **DONE 2026-12-30** (white space #800 in v1.16.0,
   refused patterns inside a literal #808). The filter still refuses a correct query with such a pattern
   outside a literal, for example `MATCH (file:File)`: `v1.4-query-filter-refuses-correct-queries`.
3a. ~~`v1.4-cypher-anonymous-start-node-no-rows`~~ ✅ **DONE 2026-12-30 (#807)** — a path whose first
   node has no variable matched nothing, and a `MERGE` of one wrote a duplicate on every run. Breaking,
   not released yet.
4. `v1.4-cypher-merge-update-errors` — `_ =` in `pkg/query/physical_ops_mutate.go`, which only the
   unused `planner.go` reaches. Dead-code hygiene, not a live defect.
5. `v2.0-cypher-plain-delete-refuses-attached-node` — the v2.0 half of the #655 deprecation.
6. ~~`v1.4-cypher-vector-tenant-scope`~~ ✅ **DONE 2026-12-15 (#783, released in v1.13.1)** — the
   `vector.similarity` fast path searched the default tenant's vector index and fetched nodes
   tenant-blind, so a tenant got the default tenant's nodes (advisory GHSA-73jr-qf3w-93fx). The
   step and the optimiser now use the caller's tenant. Three follow-ups, seeded in #787:
   `v1.4-vector-step-unreadable-row-skipped` (the step skips a row on any node-fetch error, so
   `ErrRecordUnreadable` (CC11) disappears with no error; fix in #788, released in v1.14.0),
   `v1.4-vector-search-drop-race-error` (an index drop between the existence check and the search
   fails the query instead of falling back to the scan), and **D**
   `v1.4-vector-rebuild-skips-unreadable-record` (an mmap reopen rebuilds the vector index without
   a record that does not decode, and says nothing).
7. ~~`v1.4-cypher-return-limit-zero`~~ ✅ **DONE 2026-12-15 (#789, released in v1.14.0)** —
   `RETURN ... LIMIT 0` kept every row because `Query.Limit` 0 also meant "no `LIMIT`"; the field
   is now `*int`. The test found that a keyless aggregate (`RETURN count(p)`) ignored `SKIP` and
   `LIMIT` too. `WITH` and `RETURN` now cut rows with one helper, `sliceRows`.
8. ~~`v1.4-cypher-repeated-skip-limit`~~ ✅ **DONE 2026-12-15 (#790, released in v1.14.0)** —
   Breaking. A repeated `SKIP` or `LIMIT` after `RETURN` is refused, and so is `SKIP` after `LIMIT`
   (a probe found `LIMIT 2 SKIP 1` gave the rows of `SKIP 1 LIMIT 2`; added with the user's
   approval). Related, pending: `v1.4-cypher-skip-limit-parameter` (same parser case).
9. ~~`v1.4-cypher-merge-null-property`~~ ✅ **DONE 2026-12-15 (#791, released in v1.14.0)** —
   Breaking. A `MERGE` with a literal null or a null parameter is refused with no write, and a
   `CREATE` with a null value stores no property (it stored the JSON text `null`). The user chose
   the openCypher rule over the #637 parity with REST `POST /nodes`; CC24 (REST) is unchanged.
   Open: `docs/STABILITY_POLICY.md` calls such a change major, while v1.13.0 and v1.14.0 shipped
   Cypher Breaking changes as minor (handoff `SESSION_HANDOFF_2026-12-15-0533Z.md`, question 2).
10. ~~`v1.4-cypher-aggregate-argument-dropped`~~ ✅ **DONE 2026-12-24 (#796)** and
   ~~`v1.4-cypher-literal-utf8`~~ ✅ **DONE 2026-12-24 (#797)**, both released in v1.15.0.

### Track S — storage robustness

1. ~~`v1.4-lock-panic-safety`~~ ✅ **DONE 2026-10-08 (#665)** — 37 critical sections now unlock
   by `defer`; also fixed a nil-map panic in `Transaction.Commit` and a held `txWALBarrier` after a
   panic in the transaction WAL append. One site is left: `snapshotWithBoundary` (item 1a).
1a. ~~`v1.4-snapshot-rlock-panic-safety`~~ ✅ **DONE 2026-10-21 (#672)** — `captureJSONSnapshot`
   and `captureMmapSnapshot` take the read lock with `defer`; an interleaved A/B benchmark showed no
   change in `Snapshot()` cost (−2.3% JSON, −0.3% mmap).
2. ~~`v1.4-batched-wal-flush-interval-validation`~~ ✅ **DONE 2026-10-21 (#670)** — a non-positive
   `FlushInterval` or a negative `BatchSize` is refused at open with `*wal.BatchConfigError`.
3. `v1.4-foreach-node-tenant-and-lock` — tenant-blind, holds `gs.mu.RLock` across the callback;
   `GetEdgesByTypeForTenant` skips a damaged record silently.
4. ~~`v1.4-datadir-flock`~~ ✅ **DONE 2026-10-22 (#694 design, #695)** — the constructor takes
   `flock` on `<DataDir>/LOCK`; a second open fails with `ErrDataDirLocked`, and the kernel
   releases the lock on a crash. Two follow-ups are unseeded (see "Unseeded gaps").
5. `v1.4-tenant-quota-enforcement` — quotas are stored and never checked.
6. ~~`v1.4-telemetry-stop-waits`~~ ✅ **DONE 2026-10-21 (#671)** — `Stop` waits for the report
   loop; the tests' handler counters raced on `main` and are atomic now.
7. `v1.4-vector-index-backfill-on-create`, `v1.4-label-propagation-cache-neighbours` — Ulysses asks.
8. **D** `v1.4-subsecond-timestamps` — needs a new value type or format version.
9. ✅ **DONE 2026-11-07 (#714)** — not a coord task. `DeleteAllNodes` left `stats`, the tenant ID
   sets and every HNSW index behind, so `GetStatistics` reported the deleted graph and
   `VectorSearch` returned deleted IDs. Vector index definitions now survive a clear. Three
   follow-ups seeded in #717:
   - `v1.4-clear-vector-insert-window` — a vector insert after the unlock can land in the emptied
     index for a deleted node (silent wrong result; needs an epoch check or a lock change).
   - `v1.4-clear-property-index-definitions` — the clear keeps vector definitions but drops
     property ones; pick one rule.
   - `v1.4-clear-disk-backed-edges` — the clear never touches `gs.edgeStore`; probe first.
10. ✅ **DONE 2026-11-07 (#726)** — not a coord task. `lsm.LSMStorage.GetStats` took `stats.mu`
   then `mu`, while `flush` and `compact` take them in the opposite order, so a `GetStats` during a
   flush could deadlock. Found while labelling the snare lock rule's findings (see "Static analysis
   with snare" below); snare's lock-order rule now reports it before #726 and nothing after.
11. ~~`v1.4-rest-string-value-truncated`~~ ✅ **DONE 2026-12-24 (#802, released in v1.16.0)** — a REST write cut a
   string at 10,000 bytes. The same PR closed a second loss that its review found: the WAL wrote a
   record above 64 MiB that replay refuses, and a crash then lost it and every later write. Such a
   write is now refused (`storage.ErrRecordTooLarge`, 413). The HTML escaping of REST text is a
   separate, open decision: `v1.4-rest-property-encoding-rule`.
12. `v1.4-server-log-holds-stored-value` — the error of a failed `CALL algo.*` query prints its argument,
   so a stored value can reach the server log. The HTTP answer does not have it.

### Track W — WAL throughput and memory

1. **S** `v1.4-wal-default-remeasure` — the per-write fsync default was justified by numbers that
   reproduce only on tmpfs; batching is about 7x faster on real disks with concurrency. Measure
   (single writer too), then the user decides the default.
2. `v1.4-bulk-create-group-commit` with `v1.4-storage-batch-atomic-commit` — one WAL group per bulk
   call; `Batch.Commit` keeps partial work on error.
3. **D** `v1.4-mmap-close-memory` — Close builds the snapshot in memory, about 0.75 KB per record.
4. ✅ **DONE 2026-11-07 (#715, #716)** — snare asks 4 and 5, not coord tasks. A store with no WAL
   sink no longer encodes WAL records, and the bulk creates clone an entity only for an observer.
   Snare measured one 882k-node batch on the v1.11.1 tag: peak RSS 2,569 MB to 1,713 MB (-33%,
   one run each, 35 MB between two base runs).

### Track M — consumer primitives (mapper first)

1. ~~node upsert~~ ✅ **DONE 2026-10-21** — spec
   `docs/internals/design/SPEC_node_upsert_2026-10-21.md` (#676, approved by the user with its
   eleven recommended calls); storage `UpsertNodeForTenant` (#677), REST
   `POST /nodes[/batch]?on_conflict=merge` (#683, CC27–CC31), Go client `Nodes.Upsert` /
   `BatchUpsert` (#684). The builder check and a review of the first build each caught a gap
   before merge (D6; "every covering rule must be the key").
2. ~~`v1.4-rest-conflict-node-id`~~ ✅ **DONE 2026-10-21 (#675)** — the 409 carries
   `conflicting_node_id` (CC26); the Go client exposes `Error.ConflictingNodeID`.
3. `v1.4-unique-create-property-index` — size with a graphdb benchmark, not mapper's numbers
   (insight on the task).
4. `v1.4-mapper-consumer-contracts` — pin mapper's six storage behaviours.
5. `v1.4-rest-edge-upsert`, `v1.4-rest-property-index-routes`, `v1.4-rest-schema-introspection`,
   `v1.4-rest-idempotency-key`, `v1.4-rest-property-encoding-rule`, `v1.4-node-label-mutation`.
6. **D** `v1.4-optimistic-concurrency` — version field (format bump) plus `If-Match`/412.

### Track U — uniqueness-registry coverage (added 2026-10-21)

ADR 0001 named two enforcement surfaces, GraphQL and the REST single create. Three more write paths
skipped the registry and stored a duplicate of a registered key with no error — the failure class
the ADR's own risk section names. Ranked above Track S items 3+ because each is silent wrong data.

1. ~~`v1.4-rest-batch-create-uniqueness-rules`~~ ✅ **DONE 2026-10-21 (#674)** — each batch item
   goes through `CreateNodeWithUniquenessRulesForTenant`.
2. ~~`v1.4-patch-node-uniqueness-rules`~~ ✅ **DONE 2026-10-21 (#685)** — every write through
   `patchNode` (REST `PUT`, Cypher `SET`, GraphQL update) checks the rules; `PUT` answers 409 with
   `conflicting_node_id`.
3. ~~`v1.4-cypher-create-uniqueness-rules`~~ ✅ **DONE 2026-10-21 (#680)** — a refused `CREATE`
   stops the query; a `MERGE` whose create loses a race matches once more; `/query` answers 409.
   The concurrent-`MERGE` duplicate reproduced in 3 of 20 runs before the fix.
4. ~~`v1.4-tx-batch-uniqueness-rules`~~ ✅ **DONE 2026-10-22 (#692, #698)** — the storage `Batch`
   and `Transaction.Commit` check the registry on create and update; a transaction update does not
   conflict with its own node (#698).
5. ✅ **DONE 2026-10-22 (#703, #706)** — not tracked as coord tasks. `RegisterUniquenessRule`
   refuses a second rule on a held key (409, ADR 0001 amendment, the user's call on the 00:07
   handoff's open question); `POST /admin/uniqueness-rules` answers 500, not 400, when `rules.json`
   cannot be written, and no longer sends the data-directory path to the client.

### Track E — encryption at rest

1. ~~`v1.4-encryption-no-plaintext-test`~~ ✅ **DONE 2026-11-07 (#709)** — the acceptance check
   for the next item.
2. ~~`v1.4-encrypt-uniqueness-rules-file`~~ ✅ **DONE 2026-11-07 (#721, released in v1.12.0)** —
   an encrypted store writes `rules.json` version 2, sealed with its engine. A version 1 file is
   sealed only by an open that proves the key, and `SetEncryption` rewrites the file under the new
   engine and now returns `error` (user-approved signature change; Go packages are outside the
   stability policy).
3. `v1.4-encryption-envelope-test-cannot-fail` — searches raw text; values are base64.
4. `v1.4-encryption-key-zeroing` (seeded in #663) — no way to zero the engine key on Close.
5. ~~`v1.4-encryption-key-check-artefact`~~ ✅ **DONE 2026-11-30 (#734 spec, #779, released in
   v1.13.0)** — an encrypted store writes `keycheck.json`, a random value sealed under its engine,
   and an open refuses a wrong key (`ErrEncryptionKeyMismatch`) before it creates any WAL or
   edge-store file. The text below is the original
   item. **D** (seeded in #723) — an encrypted store that holds no
   ciphertext cannot prove a key at open: with a version 1 `rules.json`, no snapshot and no WAL, a
   wrong key opens and its `Close` writes the snapshot under that key, locking out the right key.
   `TestProbe_WrongKeyOpenThenCloseLocksOutRightKey` (#721) shows it and is skipped. Needs a design
   (for example a sealed key-check file) and a format version.
6. ~~`v1.4-encryption-no-plaintext-test-flake`~~ ✅ **DONE 2026-11-07 (#732)** — snappy in the
   compressed WAL split a marker across a back-reference in about 3% of runs, so the raw search
   missed data that was on disk. The search now also reads the decompressed records, which also
   closes the same blind spot in the leak check.
7. **D** `v1.4-set-encryption-live-store` (seeded in #735) — `SetEncryption` on a store that holds
   data can leave a WAL under two keys, a snapshot under the old key, or a plaintext
   `snapshot.mmap`. Design first: hold writers out across the rewrite, or refuse the call on a
   store that holds data.

### Track X — indexes and algorithms (added 2026-12-24)

Queued by the user on 2026-12-24 for a later session, in this order. Each gate comes before code.

1. **S** `v1.4-btree-audit` → **D** `v1.4-ordered-index-key-encoding` →
   `v1.4-ordered-property-index` — range filters, `STARTS WITH` and `ORDER BY ... LIMIT` from an
   index. Audit `pkg/btree` first. The key encoding is specified before code: one key for 40 and
   40.0, one for -0 and 0, and an explicit rule for NaN.
2. `v1.4-optimizer-statistics` — counts per tenant and label, so that an estimate fetches no node.
3. **S** `v1.4-vector-demand-check` — does any client need vector search in graphdb, after the
   wiki-graph no-vector-sync follow-up? It comes before `v1.4-vector-index-rebuild-on-open`, a
   disk HNSW or int8 vectors.
4. `v1.4-leiden-communities`.

Gated on a measurement, so not seeded: Roaring bitmaps (a profile that shows the ID sets as the
cost) and personalised PageRank (a retrieval test that shows a better answer than the present
expansion). Out of scope by the user's decision: worst-case optimal joins and MVCC.

### Track G — traversal and graph retrieval over HTTP (added 2026-12-24)

Findings of the obsidian-wiki session, measured on a v1.14.0 server with 2,943 nodes and 200 questions,
and each confirmed in the code at `ab06b3a`. The first three give a wrong answer with a 200.

1. **D** `v1.4-tenant-registry-persistence` — tenants, quotas and suspensions are lost at a restart.
2. `v1.4-traverse-breadth-first` — `/traverse` loses nodes with no sign.
3. `v1.4-retrieve-documented-defaults` — without options, `/v1/retrieve` orders by node ID.
4. `v1.4-search-index-definitions-persist` — after item 1.
5. `v1.4-fulltext-any-word-bm25` — its test set is also the measurement that gates personalised
   PageRank in Track X.
6. `v1.4-traverse-property-projection`, `v1.4-input-filter-refuses-search-text`.

### Critical path (proposed)

~~`implicit-grouping`~~ (#664) → ~~`lock-panic-safety`~~ (#665) → ~~release v1.8.0~~ (2026-10-21)
→ ~~node-upsert spec~~ (#676) → ~~node upsert~~ (#677, #683, #684) → ~~Track U items 2–3~~
(#685, #680) → ~~Track U item 4~~ (#692) → ~~`datadir-flock`~~ (#695) → ~~release v1.10.0~~
(2026-10-22) → ~~release v1.11.0~~ (2026-11-06) → ~~release v1.11.1~~ (2026-11-07) → ~~Track E
item 2~~ (#721) → ~~release v1.12.0~~ (2026-11-07) → ~~release v1.12.1~~ (2026-11-14) → ~~Track E
item 5~~ (#779) → ~~release v1.13.0~~ (2026-11-30) → ~~release v1.13.1~~ (2026-12-15) → ~~release v1.14.0~~
(2026-12-15) → ~~release v1.15.0~~ (2026-12-24) → ~~release v1.16.0~~ (2026-12-24)
→ ~~Track C item 3a~~ (#807) → ~~release v1.16.1~~ (2026-12-30) → Track G items 1–3
→ Track X item 1 → Track W.

Parallel-safe at any time: the small Track S items and the Ulysses asks.

### Static analysis with snare (added 2026-11-07)

graphdb carries its own rules for the snare static analyser in `rules/snare/` (`make snare`,
`make snare-selftest`; not a CI gate). The rules encode defect classes graphdb has already fixed,
and the labelled corpus in `rules/snare/testdata/` comes from graphdb's fix history, so its
labels are independent of the rule authors. Rules and engine fixes come from the snare session;
graphdb commits a rule only after reading its measurement.

- `go/lock-call-without-defer.star` (#725) — a call between `Lock` and an explicit `Unlock`. A
  regression gate, not a defect finder: 0 of its findings on main are real. On the corpus, line
  exact, with snare `0895313`: TP 19 / FP 29 / FN 22.
- `go/lock-order-inversion.star` (#731) — two mutexes taken in both orders. Corpus TP 2 / FP 0 /
  FN 0; it reports the #726 deadlock before the fix and nothing after.
- Corpus (#727): 115 fixtures in three sets; the third (`graphdb-error-text-in-response`) has no
  rule yet, because a taint rule cannot see the `errors.Is` guard of the #706 fix (snare needs
  barrier guards).
- Follow-ups: a CI job once snare publishes a release binary; label rule 3's findings once it
  exists.

---

## Unseeded gaps

#663 seeded the three that were listed here before (`v1.4-cypher-with-undefined-variable`,
`v1.4-float-index-nan-negative-zero`, `v1.4-encryption-key-zeroing`), and #691 seeded five more
(`v1.4-stream-nodes-id-gaps`, closed by #697, and four API and Go-client items).

Two found on 2026-10-22 are not seeded, because no coord session was live. File:line is in
`docs/internals/design/SESSION_HANDOFF_2026-10-22-0007Z.md`, "New gaps":

- `Snapshot()` and `CompactWAL()` do not refuse after `Close`, and `Close` does not take
  `compactMu`, so a handler that outlives shutdown can write `snapshot.*` after the directory lock
  is released (#695 now promises one writer per directory).
- `graphdb-admin backup restore --into` takes no directory lock.

## Corrections to older claims

- `pkg/algorithms/community_test.go` called `TestClusteringCoefficient_Triangle` a "known flake"
  caused by `sync.Pool` reuse and retried it three times. It was a defect in
  `ClusteringCoefficient`: each neighbour pair was checked in one direction, in map order, so a
  directed triangle scored 1.0 or 0 at random (about 16% of first attempts). Fixed in #682.

- `pkg/storage/storage.go` `DefaultStorageConfig` comment: "per-write fsync ... fastest on
  local/NVMe (~11µs)" reproduces only on tmpfs (`b.TempDir()` is `/tmp`). See
  `v1.4-wal-default-remeasure` and the 2026-10-08 handoff.
- `docs/CAPABILITIES_2026-05-10.md` lists `query` as mature with no Cypher gaps. Nine silent-result
  or dropped-clause defects were found on 2026-10-08; all are fixed (#641, #644, #646, #657,
  #659, and #664 for implicit grouping).
- `CLAUDE.md` gives the `pkg/storage` suite as ~120-170 s; it ran in 43-44 s throughout 2026-10-08.
- The branch-claim hook from #583 is not installed in every clone; claim coord tasks by hand.
