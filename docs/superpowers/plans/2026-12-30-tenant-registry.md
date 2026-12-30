# Tenant Registry Persistence: Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Tenants and masking policies survive a restart, a crash and a power cut, and a server that cannot trust the file does not start.

**Architecture:** `pkg/storage` keeps one opaque document safe in `tenants.json`. `pkg/tenant` holds tenants and policies as one immutable state and writes the complete state through a two-method interface. `pkg/api` reads one state for each request.

**Tech Stack:** Go 1.27, standard library only.

**Spec:** `docs/superpowers/specs/2026-12-30-tenant-registry-persistence-design.md`

**Before this plan:** `2026-12-30-faults-before-tenant-registry.md` (#813, #814, #815 and the backup pull request) is merged.

## Global Constraints

- Two pull requests: D (Tasks 1 to 5, `pkg/storage` and `pkg/backup`, no change for a client) and E (Tasks 6 to 10, `pkg/tenant` and `pkg/api`).
- `pkg/storage` does not import `pkg/tenant` or `pkg/masking`.
- Limits: 16 MiB for the content, 24 MiB for the file. File mode 0600.
- Lock order: registry, `rulesMu`, `tenantDocMu`, `gs.mu`. `tenantDocMu` is never held while `compactMu` or `snapshotMu` is taken.
- An answer to a client never contains a path or a raw file system error.
- Each new test must fail against code without the part that it checks. The pull request text quotes that failure.
- No snapshot, WAL, `rules.json`, `keycheck.json` or archive format changes.

## Review Focus

1. A store with a wrong key: `keycheck.json` refuses first, and `tenants.json` must not be touched (Task 2).
2. A policy for a tenant with no record: it must survive a restart (Task 6).
3. `"properties": {}` or `null` in a stored policy: it must mean the same after a restart as before (Task 6).
4. A tenant ID with letters that JSON escapes, and metadata with invalid UTF-8: the hash must still fit after a restart (Task 1, Task 6).
5. A request that waits for a slow write while the server stops: `Close` must wait for the write or refuse it, and never lose it silently (Task 3).

---

## Pull request D: `feat/tenant-document`

### Task 1: The envelope

**Files:** Create `pkg/storage/tenant_document_codec.go`, test `pkg/storage/tenant_document_codec_test.go`. Modify `pkg/storage/errors.go`.

**Interfaces:**
- Produces: `encodeTenantDocument(content []byte, engine encryption.EncryptDecrypter) ([]byte, error)` and `decodeTenantDocument(data []byte, engine encryption.EncryptDecrypter) (content []byte, sealed bool, err error)`.
- Produces: `ErrTenantDocumentDamaged`, `ErrTenantDocumentTooLarge`, `ErrTenantDocumentLost`, `ErrTenantDocumentUnknownResult`.
- The content must be valid JSON. The hash covers `json.Compact` of the content. `decode` returns the compact form.
- An absent key for a sealed file gives `ErrEncryptionRequired`.

- [ ] **Step 1: Failing tests.** `TestTenantDocument_RoundTrip` (plain, sealed, content with `<`, `>`, `&`, U+2028 and an escaped surrogate). `TestTenantDocument_RefusesDamage`: for each byte of a plain file, change one bit. The result is `ErrTenantDocumentDamaged` or the same content, never a different content. A table: version 0 and 3, an unknown field on each level of the envelope, a second JSON value after the first, a hash in upper case, empty file. `TestTenantDocument_Limits`: content of 16 MiB passes and 16 MiB + 1 gives `ErrTenantDocumentTooLarge`, for plain and sealed. The sealed file of a 16 MiB content is below 24 MiB.
- [ ] **Step 2: Run** `go test ./pkg/storage/ -run TestTenantDocument -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** No error text contains bytes of the file.
- [ ] **Step 4: Run again.** Expected: PASS.
- [ ] **Step 5: Commit.** `feat(storage): add the envelope of the tenant document`

### Task 2: Read at the start, write safely

**Files:** Create `pkg/storage/tenant_document.go`, test `pkg/storage/tenant_document_test.go`. Modify `storage_types.go` (field `tenantDocMu sync.Mutex`).

**Interfaces:**
- Produces: `func (gs *GraphStorage) ReadTenantDocument() (content []byte, found bool, err error)`. The caller calls it one time at the start. It removes `tenants.json.new`, refuses according to the start table, fsyncs the file and the directory, writes a plain file again when an engine is set, and writes an absent marker.
- Produces: `func (gs *GraphStorage) WriteTenantDocument(content []byte) error`. A failure before the rename wraps nothing of the four errors except `ErrTenantDocumentTooLarge`. A failure at the rename or after it wraps `ErrTenantDocumentUnknownResult`. The first successful write of a new store also fsyncs the parent of the data directory and writes `tenants.marker`.
- Without a data directory, and for an Ephemeral store, `Write` returns `ErrEphemeralStore` and `Read` returns `found == false`.

- [ ] **Step 1: Failing tests.** One test for each row of the start table. `TestWriteTenantDocument_FailureBeforeAndAfterTheRename` with `RoleFS`: each operation fails one time, the class of the error fits the table, no temporary file stays, and the next write succeeds with a new temporary file. `TestReadTenantDocument_WrongKeyTouchesNothing`.
- [ ] **Step 2 to 4:** run, implement, run. Extend `writeFileAtomic` with an error type that tells the step, and keep its present callers unchanged.
- [ ] **Step 5: Commit.** `feat(storage): keep one tenant document safe`

### Task 3: Close and key change

**Files:** Modify `persistence.go` (`Close`, `SetEncryption`), `tenant_document.go`. Test `tenant_document_test.go`, `keycheck_test.go`.

- [ ] **Step 1: Failing tests.** `TestWriteTenantDocument_AfterCloseIsRefused` (`ErrStorageClosed`, bytes unchanged). `TestClose_WaitsForATenantWrite`: pause a write at its fsync, start `Close`, and check that `LOCK` is still held. `TestSetEncryption_RewritesTheTenantDocument` (plain to key, key to key, key to plain, absent file stays absent). `TestSetEncryption_RestoresAllThreeFiles`: each write fails one time, the three files have their old bytes and the old key opens the store.
- [ ] **Step 2 to 4:** run, implement, run. `SetEncryption` holds `tenantDocMu` from the read of the old bytes until `gs.encryptionEngine` is set.
- [ ] **Step 5: Commit.** `feat(storage): include the tenant document in close and key change`

### Task 4: Power cuts

**Files:** Test `pkg/storage/tenant_document_crash_test.go`.

- [ ] **Step 1: Tests**, with `vfstest.SweepCrash`, `vfstest.LoseDirEntries` and all three policies. The store opens on the real file system, then `gs.fs` becomes the simulated disk.
  - `TestTenantDocument_CrashSweep`: first write, second write, a write of a smaller content. A confirmed content is there after the cut. An unconfirmed one gives the old or the new content. A start never refuses after a cut.
  - `TestTenantDocument_StopThenPowerCut`: an injected error at the directory fsync, a new start on the same simulated disk, `Read`, then `Crash()`. The next `Read` gives the same content.
- [ ] **Step 2: Prove the tests.** Remove, one at a time: the file fsync, the directory fsync, the fsync at the start, the marker order. Each removal must fail a test.
- [ ] **Step 3: Commit.** `test(storage): cut the power at each step of a tenant write`

### Task 5: Backup

**Files:** Modify `pkg/backup/archive.go`. Test `pkg/backup/tenant_document_test.go`. Modify `CHANGELOG.md`, `CLAUDE.md` (the list of on-disk artefacts).

- [ ] **Step 1: Failing tests.** `TestBackup_CarriesTheTenantDocument`: the marker is the first entry of the archive, `tenants.json` is present, a restored store reads the same content, plain and encrypted. `TestBackup_HalfRestoreRefusesToStart`: extract only the first entry and the snapshot, then `Read` gives `ErrTenantDocumentLost`. A store without the files gives the same archive as before.
- [ ] **Step 2 to 4:** run, implement, run.
- [ ] **Step 5: Commit**, then open pull request D.

---

## Pull request E: `feat/tenant-registry`

### Task 6: The registry

**Files:** Create `pkg/tenant/registry.go`, `pkg/tenant/state.go`, `pkg/tenant/registry_codec.go` with tests. Remove `pkg/masking/policy_store.go`, and move `ErrPolicyNotFound` to `pkg/masking/policy.go`.

**Interfaces:**
- `type DocumentStore interface { ReadTenantDocument() ([]byte, bool, error); WriteTenantDocument([]byte) error }`
- `func OpenRegistry(store DocumentStore) (*Registry, error)`. A nil store works in memory only. `(*Registry).Created() bool` tells that the start made an empty list.
- `func (r *Registry) State() *State`. A `State` never changes. Methods: `Get`, `GetActive`, `List`, `ListAll`, `Policy(id string) (*masking.Policy, error)`. A record that a caller gets is a copy.
- Changes: `Create(*Tenant) error`, `Update(id string, change func(*Tenant) error) (*Tenant, error)`, `Suspend`, `Activate`, `FinishDelete(id string) (policyRemoved bool, err error)`, `SetPolicy(id string, p *masking.Policy) (*masking.Policy, error)`.
- `ErrNotSaved` and `ErrResultUnknown` in `pkg/tenant`. A storage error is wrapped by one of the two. `ErrDocumentTooLarge` is separate.
- The usage counters keep their own lock and stay in memory.
- The decoder refuses unknown fields, a duplicate tenant ID, an invalid tenant ID and an unknown status.

- [ ] **Step 1: Failing tests.** Round trip of each field, also a policy with no tenant record, empty and `null` properties, and metadata with invalid UTF-8. `TestRegistry_FailedSaveKeepsTheOldState`. `TestRegistry_TwoWritersKeepBothChanges`, `TestRegistry_ReadersDoNotWait` (a store that blocks in `Write`), `TestRegistry_UpdateBesideList`, all with `-race`. The tests of `store_test.go` and `policy_store_test.go` move to the new type.
- [ ] **Step 2 to 4:** run, implement with one `sync.Mutex` for writers and one `atomic.Pointer[State]`, run.
- [ ] **Step 5: Commit.** `feat(tenant): hold tenants and policies in one saved state`

### Task 7: The server uses the registry

**Files:** Modify `pkg/api/server_init.go`, `server_types.go`, `server.go`, `middleware_tenant.go`, `server_helpers.go`, `server_handlers.go`, `handlers_tenant.go`, `handlers_compliance.go`, `pkg/graphql/masking_hook.go`, `pkg/graphql/limits.go`, `cmd/server`.

- [ ] **Step 1: Failing tests.** `TestRestart_KeepsTenantsAndPolicies`: the probe of the design. Copy the directory before `Close`, open a second server on the copy, and compare the masked query, the suspended default tenant and `acme` with its quota and policy. `TestOneRequestUsesOneState`: a delete in the middle of a query does not remove the mask. `TestMaskingFailsClosed`: an error that is not "no policy" fails the request on REST, GraphQL and traversal.
- [ ] **Step 2 to 4:** run, implement, run. `withTenant` puts the `*tenant.State` in the context. The masking helper of the REST handlers and the GraphQL hook read the policy from it. A server that cannot read the document returns the error from its constructor, and `cmd/server` stops with a non-zero exit code.
- [ ] **Step 5: Commit.** `feat(api): keep tenants and masking policies across a restart`

### Task 8: Answers, delete order, `TENANT_ENABLED=false`

**Files:** Modify `handlers_tenant.go`, `handlers_compliance.go`, `middleware_tenant.go`. Test `handlers_tenant_persistence_test.go`.

- [ ] **Step 1: Failing tests.** One test for each row of the failure table with the two exact texts "The change was not saved." and "The result is not known. Send the request again.", 413 above the limit, no path in an answer. The delete: a failure at each of the three steps leaves a suspended tenant with its policy, and a repeated delete completes it. The final record has only ID, status and times. `TENANT_ENABLED=false`: unknown tenant 200, suspended and deleted tenant 403.
- [ ] **Step 2 to 4:** run, implement, run.
- [ ] **Step 5: Commit.** `feat(api): suspend a tenant before its data is deleted`

### Task 9: Audit events and the log line

- [ ] **Step 1: Failing tests** for each event of the section "Audit" of the design, and for the log line about a tenant that has data and no record.
- [ ] **Step 2 to 4:** run, implement, run.
- [ ] **Step 5: Commit.** `feat(api): audit the tenant registry`

### Task 10: A real process, and the documents

**Files:** Test `cmd/server/tenant_restart_test.go`. Modify `docs/COMPLIANCE.md` 6.1, `CLAUDE.md`, the stability policy, `CHANGELOG.md`. Create `docs/adr/0004-tenant-document.md`.

- [ ] **Step 1: Test.** Start the server binary, send changes, stop it with `kill -9` after a confirmed change, start it again, and compare. Ten runs in less than 30 seconds.
- [ ] **Step 2: Documents.** The changelog says at the top: after the upgrade, set tenants and policies one last time, and keep clients away until then.
- [ ] **Step 3: Commit**, then a security review of the complete branch, then open pull request E.
