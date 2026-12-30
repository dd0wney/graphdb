# Faults Before the Tenant Registry: Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Repair the test tool, the CI package list, the backup and the tenant status faults, so that the tenant registry can build on them.

**Architecture:** Three independent pull requests from `origin/main`. PR A changes only test code and the `Makefile`. PR B changes how a backup opens its files. PR C changes the tenant store and two routes. The plan for the registry itself (PR 4 and PR 5 of the design) follows after PR A, because its tests use the interface of Task 2 and Task 3.

**Tech Stack:** Go 1.27, standard library only.

**Spec:** `docs/superpowers/specs/2026-12-30-tenant-registry-persistence-design.md`

## Global Constraints

- Each new test must fail against code without the part that it checks. The pull request text quotes that failure.
- Existing tests in `pkg/wal`, `pkg/storage` and `pkg/vfs` stay unchanged. The loss of directory entries is an option.
- No change of the archive format, of `manifest_version` or of an on-disk format.
- `gofmt -s -l ./pkg ./cmd` is empty, `go vet ./...` and `golangci-lint` pass.
- `//nolint` needs the name of the linter and a reason.
- A REST answer changes only where this plan names it.

## Review Focus

1. A file that is opened again after an unsynced write: the second open must not make the data safe (Task 1).
2. A rename whose target was never opened through the simulated disk: the old content must come back (Task 2).
3. A backup of a store with no WAL directory, no snapshot or an empty WAL file: it must work as today (Task 5).
4. A backup while clients write without a pause: the archive must open, with every write that was confirmed before the backup began (Task 5).
5. An administrator who sets a policy for a tenant ID with a typing error: it must stay 403 and must not store a policy (Task 7).

---

## PR A: `test/crash-disk-directories`

### Task 1: The data of a file belongs to the file, not to one handle

**Files:**
- Modify: `pkg/vfs/vfstest/crash.go`
- Test: `pkg/vfs/vfstest/crash_dir_test.go` (new)

**Interfaces:**
- Produces: no new exported name. `NewCrash`, `CrashAt`, `Crashed`, `Ops`, `SetPolicy` and `Crash() (int, error)` keep their signatures.

- [ ] **Step 1: Write the failing tests**
  - `TestCrashFS_SyncsADirectory`: `vfs.SyncParentDir(c, path)` returns nil, and `c.Ops()` grows by 2 (open and sync).
  - `TestCrashFS_RenameWithoutFileSyncLosesTheData`: policy `LoseUnsynced`, write "new" to `f.new`, close without `Sync`, rename to `f`, `Crash()`. The content of `f` is empty, and `Crash()` returns 1.
  - `TestCrashFS_ReopenDoesNotCommit`: write "x" without `Sync`, close, open the same path again, `Crash()`. The content is empty.
  - `TestCrashFS_AppendKeepsTheDurablePrefix`: a file on the base holds "OLD". Open with `O_APPEND`, write "new", policy `LosePartial`, 40 seeds. The content always starts with "OLD".
  - `TestCrashFS_OpensAWriteOnlyFile`: `O_WRONLY|O_CREATE|O_TRUNC` opens, and a synced write survives `Crash()`.
- [ ] **Step 2: Run them.** `go test ./pkg/vfs/vfstest/ -run TestCrashFS_ -count=1`. Expected: these five fail, the present ones pass.
- [ ] **Step 3: Implement.** Split the record of a file (`crashNode`: current path, durable bytes, unsynced segments) from the handle (`crashFile`). `CrashFS` maps a path to its node. A second open uses the same node. `Rename` moves the node to the new path. `Sync` replays the segments into the durable bytes. The offset of a write comes from the handle: `Seek(0, io.SeekEnd)` for `O_APPEND`, else `Seek(0, io.SeekCurrent)`. `O_TRUNC` and `Truncate` are durable at once, as today for `O_TRUNC`. A directory opens as its own handle type, with a counted `Sync`.
- [ ] **Step 4: Run** `go test ./pkg/vfs/... ./pkg/wal/ -count=1` and `go test ./pkg/storage/ -run 'Uniqueness|KeyCheck|Seal' -count=1`. Expected: PASS. A failure in `pkg/wal` can be a true missing fsync: read it before you change the tool.
- [ ] **Step 5: Commit.** `test(vfs): track unsynced data for each file across rename and reopen`

### Task 2: An unsynced directory change can be undone

**Files:**
- Create: `pkg/vfs/vfstest/crash_dir.go`
- Modify: `pkg/vfs/vfstest/crash.go`
- Test: `pkg/vfs/vfstest/crash_dir_test.go`

**Interfaces:**
- Consumes: `crashNode` from Task 1.
- Produces: `func LoseDirEntries(c *CrashFS)`. It has the shape of an option, so that Task 3 can pass it to `SweepCrash`.

Rules, with the option on:
- `Rename`, `Remove` and `MkdirAll` are counted operations. A cut before one of them stops it.
- One ordered journal holds each create, rename, remove and new directory. An entry is safe after a successful `Sync` of each parent directory that it changed. Nothing else makes it safe.
- `Crash()` first applies the policy to the data, then undoes journal entries, the newest first. `LoseUnsynced` undoes all of them. The two random policies keep a random first part of the journal.
- The undo of a rename or a remove puts the old target back with its durable bytes. If the simulated disk never opened that file, the bytes come from the base at the time of the rename.
- The undo of a new directory removes its complete content. A sync of the child does not make the child safe in its parent.
- The rename of a directory returns an error, because this model does not cover it.

- [ ] **Step 1: Write the failing tests**
  - `TestCrashFS_DirEntryLoss`, a table with create, rename to a new name, rename over an old file that was opened, rename over an old file that was never opened, remove, `MkdirAll` of two levels with a synced file inside. For each: without a directory sync, the state before the change is back. With a sync of the correct directory, the change stays.
  - `TestCrashFS_OnlyTheDirectorySyncCommits`: none of these keeps a rename: a sync of the file, a sync of a different directory, an open of the directory without a sync, a cut at the open, a cut at the sync, a sync that the base refuses (`NewFaults` as the base, `FailSync(Always)`).
  - `TestCrashFS_DirEntriesSurviveByDefault`: without the option, a rename survives. This pins the present behaviour.
- [ ] **Step 2: Run them.** Expected: the first two fail.
- [ ] **Step 3: Implement** the journal in `crash_dir.go`.
- [ ] **Step 4: Run** the commands of Task 1, Step 4. Expected: PASS.
- [ ] **Step 5: Commit.** `test(vfs): let a power cut undo an unsynced directory change`

### Task 3: The sweep proves itself

**Files:**
- Modify: `pkg/vfs/vfstest/sweep.go`
- Test: `pkg/vfs/vfstest/crash_protocol_test.go` (new)

**Interfaces:**
- Produces: `func SweepCrash(t *testing.T, maxOps, repeats int, policy CrashPolicy, run func(fs vfs.FileSystem) error, check func(t *testing.T, n, repeat int, runErr error), opts ...func(*CrashFS))`.
- The run without a cut must return nil. If it does not, the sweep fails with "the run without a cut failed, so the sweep confirmed nothing".

- [ ] **Step 1: Write the failing tests.** The scenario replaces "old" with "new" through five steps: write `f.new`, sync, close, rename, sync the directory. The check: after a confirmed run the content is "new", else it is "old" or "new".
  - `TestSweepCrash_AcceptsTheSafeReplace`: all three policies pass.
  - `TestSweepCrash_FindsEachBrokenReplace`: four broken variants (no file sync, no directory sync, write in place, error of the directory sync ignored with a cut at it). The sweep must find each one. Use a function that returns the first violation, so that the test does not need a failing `testing.T`.
- [ ] **Step 2: Run them.** Expected: the signature does not compile, then "no directory sync" is not found without the option.
- [ ] **Step 3: Implement.** Move the loop into an unexported function that returns the violation, and let `SweepCrash` report it.
- [ ] **Step 4: Run** `go test ./pkg/vfs/... ./pkg/wal/ -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `test(vfs): refuse a crash sweep that confirmed nothing`

### Task 4: CI runs every package

**Files:**
- Modify: `Makefile` (`TEST_PKGS`, `RACE_PKGS` and their comments)

- [ ] **Step 1: Record the fault.** `comm -23` of the packages with tests and `go list $(TEST_PKGS)` gives 43 names, and `pkg/vector` has one smoke test only.
- [ ] **Step 2: Change.** `TEST_PKGS := ./pkg/... ./cmd/...`. `RACE_PKGS` becomes the list of all packages without `pkg/api`, `pkg/security`, `pkg/auth` (the package itself, not `pkg/auth/oidc`) and `pkg/tls`. The comment gives the reason: password hashes and keys make them slow under the race detector (`pkg/auth` 138 s, `pkg/tls` 44 s, `pkg/security` more than 170 s on the development machine). It is not a race.
- [ ] **Step 3: Verify.** The same `comm` gives no name. `make -n test-race` shows a list without the four packages.
- [ ] **Step 4: Commit.** `ci: run the tests of every package`
- [ ] **Step 5: Pull request.** Compare the time of the CI job with the last run on `main`, and read the log for one of the new packages.

---

## PR B: `fix/backup-consistent-files`

### Task 5: A backup reads one consistent set of files

**Files:**
- Modify: `pkg/storage/compact_wal.go`, `pkg/backup/archive.go`, `pkg/api/backup_archive.go`, `pkg/api/handlers_backup.go`, `CHANGELOG.md`
- Test: `pkg/backup/consistent_test.go` (new)

**Interfaces:**
- Produces: `func (gs *GraphStorage) HoldWALCompaction(fn func() error) error` in `pkg/storage`. It runs `fn` with `compactMu` held and returns its error.
- Produces: `func OpenSource(fsys vfs.FileSystem, dataDir string) (*Source, error)`, `func (s *Source) WriteTo(w io.Writer, version string) error`, `func (s *Source) Close() error` in `pkg/backup`. `OpenSource` lists the files and opens all of them. `WriteArchive` and `WriteArchiveWithFS` keep their signatures and use `Source`.
- The order of the entries in the archive stays as it is.

- [ ] **Step 1: Write the failing tests**
  - `TestBackup_TenantDeleteDuringTheCopy`, for mmap and JSON: node "before", `Snapshot`, open the source under `HoldWALCompaction`, then node "middle", `CompactWAL`, node "late" and an edge between the last two, then `WriteTo`. After the restore: "before" exists, `storage.CheckInvariants` reports nothing, and each edge has both nodes. In the first version of the test, use `WriteArchiveWithFS` with a driver that does the changes when the WAL is opened. It must fail on `main` with the absent node 2.
  - `TestBackup_SnapshotReplacedAfterOpen`: replace a snapshot of 500 nodes with one of 50 nodes directly after the open. The restored store opens and has 500 nodes. On `main`, the open is refused.
  - `TestBackup_WhileClientsWrite`: a writer creates nodes and compacts the WAL without a pause during 20 backups. Each archive restores, and it contains each node that was confirmed before that backup began.
  - `TestBackup_AbsentParts`: a directory with no `wal`, and one with no snapshot, give the same entries as today.
  - `TestHoldWALCompaction_Blocks`: `CompactWAL` waits until `fn` returns, and it runs after an error of `fn`.
- [ ] **Step 2: Run them.** `go test ./pkg/backup/ -count=1`. Expected: the first two fail as the design describes.
- [ ] **Step 3: Implement.** Take the size with `Seek(0, io.SeekEnd)` on the open file, then go back to 0. The handler takes the snapshot, opens the source under `HoldWALCompaction`, releases the lock and then streams. A failure of the open gives 500, because no byte went out before. Close all files on each path.
- [ ] **Step 4: Run** `go test ./pkg/backup/ ./cmd/graphdb-admin/ -count=1`, `go test -race ./pkg/backup/ -count=3` and `go test ./pkg/api/ -run Backup -count=1`. Expected: PASS.
- [ ] **Step 5: Changelog.** Say that a backup made while a tenant was deleted can lack confirmed changes, and that operators must make a new backup.
- [ ] **Step 6: Commit.** `fix(backup): archive the snapshot and the WAL from one moment`

---

## PR C: `fix/tenant-status-rules`

### Task 6: A delete is final, and nobody changes a shared record

**Files:**
- Modify: `pkg/tenant/store.go`, `pkg/api/handlers_tenant.go`
- Test: `pkg/tenant/store_test.go`, `pkg/api/handlers_tenant_status_test.go` (new)

**Interfaces:**
- Produces: `Update`, `Suspend` and `Activate` return `ErrTenantDeleted` for a deleted tenant. Each change stores a new record, so a pointer from `Get` or `List` never changes.

- [ ] **Step 1: Write the failing tests**
  - `TestTenantStore_DeleteIsFinal`: after `Delete`, the three functions return `ErrTenantDeleted` (`errors.Is`), and `GetActive` still refuses.
  - `TestTenantStore_ChangesDoNotTouchAHeldRecord`: a record from `Get` keeps its name and status after `Update` and `Suspend`.
  - `TestTenantHandlers_DeletedTenant409`: PUT, suspend and activate answer 409. A second DELETE answers 200, as today.
  - `TestTenantHandlers_UpdateBesideList`: PUT and list at the same time, with `-race`. On `main` it reports a race.
- [ ] **Step 2: Run them** with `-race`. Expected: FAIL.
- [ ] **Step 3: Implement.** The handler changes a copy of the record. Replace the tests of error text (`strings.Contains`) in these handlers with `errors.Is`.
- [ ] **Step 4: Run** `go test -race ./pkg/tenant/ -count=1` and `go test ./pkg/api/ -run Tenant -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(tenant): keep a deleted tenant deleted`

### Task 7: An administrator can always manage tenants and policies

**Files:**
- Modify: `pkg/api/middleware_tenant.go`, `pkg/api/server.go`, `pkg/api/handlers_compliance.go`, `pkg/api/handlers_tenant.go`, `CHANGELOG.md`, `docs/COMPLIANCE.md`
- Test: `pkg/api/handlers_tenant_status_test.go`

**Interfaces:**
- Produces: `func (s *Server) withTenantForAdmin(next http.HandlerFunc) http.HandlerFunc`. For `claims.Role == auth.RoleAdmin` it resolves the tenant and does not check the status. For all others it is `withTenant`.
- Produces: `TenantCreateRequest.Status string` with the JSON name `status,omitempty`. Permitted: empty, `active`, `suspended`. Others: 400.

- [ ] **Step 1: Write the failing tests**
  - `TestAdminCanActivateASuspendedDefaultTenant`: suspend, then `GET /nodes` answers 403, then activate answers 200, then `GET /nodes` answers 200.
  - `TestAdminSetsAPolicyOnASuspendedTenant`: create with `"status":"suspended"`, set the policy with `X-Tenant-ID`, activate, then a query of a tenant user is masked.
  - `TestPolicyForAnUnknownTenantIsRefused`: 403 as today, and `GET` of that policy answers 404. For a deleted tenant: 409.
  - `TestNonAdminKeepsTheStatusCheck`: a user of a suspended tenant gets 403 on `/api/v1/tenants/{own}`, on `/v1/compliance/masking-policy/{own}` and on `/nodes`. A user of an active tenant cannot read `default`.
- [ ] **Step 2: Run them.** Expected: the first two fail with 403.
- [ ] **Step 3: Implement.** Use `withTenantForAdmin` on `/api/v1/tenants/` and on the two masking policy routes only. The policy handler checks that the target tenant exists.
- [ ] **Step 4: Run** `go test ./pkg/api/ -count=1 -timeout 600s`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(api): let an administrator manage a suspended tenant`

## After these pull requests

Write the plan for the safe document in `pkg/storage` and for the registry (PR 4 and PR 5 of the design).
