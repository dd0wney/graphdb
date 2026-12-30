# Design: a tenant registry that survives a restart

**Date**: 2026-12-30
**Status**: approved on 2026-12-30. The repairs before it are #813, #814, #815 and the backup repair. The file and the registry are not merged yet.
**Coord task**: `graphdb:v1.4-tenant-registry-persistence`
**Read at revision**: `88ce0c5`. Line numbers below are from this revision.

## Why

The server holds its tenant list and its masking policies in memory only. A restart loses both.
A probe closed and reopened a real store and showed the result:

| Before the restart | After the restart |
|---|---|
| Queries of the default tenant are masked | The same query returns the value of `ssn` in clear text |
| The default tenant is suspended (403) | The default tenant is active |
| Tenant `acme` works, with a quota and a policy | `acme` gets 403. An administrator creates it again, and it has no quota and no policy |

`docs/COMPLIANCE.md` 6.1 documents the loss of the policies as a limit of the first version. The loss
of the tenants is not documented.

## Goals

1. Each change that the server confirmed is there after a restart, a crash or a power cut.
2. A restart never makes data more visible than before. This covers policies, suspended tenants and deleted tenants.
3. The server refuses to start when it cannot trust the file. It does not start with an empty list.
4. An encrypted store encrypts this file too. A key change and a backup include it.

## Not in this work

- Quota enforcement and usage numbers. The file stores the quota limits only. The separate task is `v1.4-tenant-quota-enforcement`.
- Definitions of search indexes. The format can take them later.
- `users.json` and `apikeys.json`.
- More than one server on one data directory. The `LOCK` file refuses this today.
- Protection against a person who can write to the data directory. Such a person can delete the files.

**This work fails** in two cases. A restart shows data in clear text that was masked before. An administrator gets "saved" for a change that is not on the disk.

## Approaches

| | A. One file `tenants.json` | B. Two files | C. Nodes in the graph |
|---|---|---|---|
| Tenant and policy change together | Yes, in one write | No. A crash can keep one and lose the other | Yes |
| Encryption, backup, key change | Same method as `rules.json` | Same, but two times | No extra work |
| Main cost | Each change writes the full file | One more file for each key change | User queries, counts and deletes can reach the records |

**Chosen: A.** The full rewrite is cheap. Measured on the encrypted ext4 disk of the development machine, with all four steps (40 runs each):

| Tenants | File size | Median | Slowest |
|---|---|---|---|
| 100 | 33 kB | 13 ms | 14 ms |
| 1,000 | 332 kB | 15 ms | 19 ms |
| 10,000 | 3.3 MB | 34 ms | 42 ms |

A file written like `users.json` was rejected, because that write is not crash-safe and not encrypted.

## The design

### Two parts

1. **Storage keeps one document safe** (`pkg/storage`). It owns the path, the envelope, the encryption, the safe write, the size limit, the marker, the fsync at the start and the key change. It does not know what a tenant is.
   `ReadTenantDocument() (content []byte, found bool, err error)` and `WriteTenantDocument(content []byte) error`.
   Named errors: result not known, file lost, damaged, too large, store closed.
2. **The registry knows tenants and policies** (`pkg/tenant`). It reaches storage through a small interface with these two methods. With no storage behind it, it works in memory only, which the unit tests use.

`pkg/storage` must not import `pkg/tenant` or `pkg/masking`, because `pkg/masking` imports `pkg/storage`.

`masking.PolicyStore` goes away, and the registry takes its functions. The Go packages have no stability promise, and a search found no user of these two packages in the consumer repositories on this machine.

### The file

`tenants.json` is in the data directory of the graph, beside `rules.json`, with mode 0600.

```json
{"version": 1,
 "sha256": "<hash of content>",
 "content": {
   "tenants": [
     {"id": "acme", "name": "Acme Corp", "status": "active",
      "quota": {"max_nodes": 1000, "max_edges": -1, "max_storage_bytes": -1},
      "metadata": {"region": "au"}, "created_at": 1798602457384, "updated_at": 1798602457384}],
   "masking_policies": {
     "acme": {"properties": {"ssn": "full"}, "auto_detect": false, "updated_at": "2026-12-30T03:47:37Z"}}}}
```

- An encrypted store writes `{"version": 2, "sealed": "<base64>"}`. The sealed text is the complete version 1 document.
- When a key is configured, each write is encrypted. This differs from `rules.json`, which can stay plain for one run after encryption goes on.
- The hash covers the content in compact form. A changed letter in a property name is still correct JSON, and it would switch off the masking of that property with no message. The hash finds accidental damage only. It does not stop an edit or an old copy.
- Policies are a separate section, because a policy can exist for a tenant with no record.
- The limit is 16 MiB for the content. The server refuses a change that goes above it, with 413. The limit for the file on the disk is 24 MiB, because the encrypted form is about one third larger.
- The reader refuses an unknown version and an unknown field. An older server would otherwise drop a new field, and its next write would remove it.

### A change

1. Take the write lock of the registry. Make a new copy of the state with the change.
2. Write a **new** temporary file in the same directory, fsync it and close it.
3. Rename it over `tenants.json`, then fsync the directory.
4. Make the new copy the current state. Release the lock. Answer the request.

One lock covers all four steps, so two changes at the same time cannot lose one of them.

**Readers never wait for the disk.** Each request reads the tenant list, so a lock during the fsync would stop the server for that time. Readers use the last complete state, which never changes in place. This also removes a data race of today: a `PUT` of a tenant beside a list request gave 16 race reports.

**One request uses one state.** `withTenant` takes the state one time and puts it in the request. The status check and the masking use the same state, so a delete in the middle cannot remove the mask from a running query. Only "this tenant has no policy" means no masking. Each other error fails the request.

**When a step fails**, memory keeps the old state, and the temporary file goes away. The answer is 500 in both cases, but the text differs:

| Failure | What is true | Text of the answer |
|---|---|---|
| Before the rename | Nothing changed | "The change was not saved." |
| At the rename or after it | The new content can appear after a restart | "The result is not known. Send the request again." |

The next change writes the complete state from memory, so it also ends an unknown result. An fsync that failed is never repeated on the same file, because Linux can then report success for lost data. The texts are fixed. Today some handlers send the raw error, which can contain the path of the data directory.

One limit stays: the server can stop after step 3 and before the answer. A repeated request is therefore harmless: a second policy or update gives the same state, and a second create gives 409.

### The delete of a tenant

Today the graph data goes first and the record last. If the last save failed, the answer would be "not saved", but the data would be gone. New order:

1. Save the status "suspended". New requests for this tenant now get 403, and the policy stays.
2. Delete the graph data and the search indexes, and compact the WAL, as today.
3. Save the final record: status "deleted", no policy, no name, no description, no metadata, no quota.

A failure in step 2 or 3 leaves a suspended tenant. The answer says that the delete is not complete, and a repeated delete completes it. The ID stays reserved. Old backups keep the deleted data, and `COMPLIANCE.md` must say so.

### The start

| State on the disk | Result |
|---|---|
| No `tenants.json`, no `tenants.marker` | A new store, or the first start after the upgrade. The server writes both files with the default tenant |
| `tenants.json` is there and correct | Normal start. The server fsyncs the file and the directory before the first answer, and writes the marker if it is absent |
| `tenants.marker` is there, `tenants.json` is not | **The start stops.** The text says: restore the file from a backup, or delete the marker to start with an empty list and set each policy again |
| `tenants.json` is damaged, too large, or has an unknown version | **The start stops** and names the file |
| Plain file, and encryption is on now | The server writes it again encrypted |
| Encrypted file, and no key | **The start stops** |

- **Why the marker:** without it, a lost file looks the same as the first start after an upgrade, and all policies go away with no message. The marker is an empty file, written after `tenants.json`.
- **Why the fsync at the start:** the last run can stop between the rename and the fsync of the directory. The new content is then visible but not safe. A power cut after the start would bring the old content back.
- On the first start, the server also fsyncs the parent of the data directory. The data directory can be new too.
- Each start removes an old temporary file and adds the default tenant if it is absent. It also logs each tenant that has data and no record.
- Only the API server creates these files. A program that uses only `pkg/storage` gets no new file.

**`TENANT_ENABLED=false`.** No document names this setting. Today it switches off each tenant check, so it would open a suspended tenant after a restart. New rule: a tenant with no record is accepted, as today. A tenant that is suspended or deleted in the file gets 403.

### Locks, key change, backup and close

- The lock order is: registry, `rulesMu`, tenant document, `gs.mu`.
- `SetEncryption` writes the file again with the new key. It holds the document lock until the new key is active. After an **error**, it puts the old bytes of all three files back, as today for two files.
- A **crash** in the middle of `SetEncryption` can lock out both keys. This is so today with two files, and a test showed it. No server code calls this function, only library users can. The repair is separate work.
- `Close` takes the document lock before it releases `LOCK`, and a later write gives an error.
- `pkg/backup` adds the marker as the first entry of the archive, and `tenants.json`. A restore that stops halfway then refuses to start. The archive format and its version do not change.

### Audit

New audit events:

- a save that failed, and a result that is not known
- a delete that is not complete, and a policy that a delete removed
- a start with a new empty registry
- the first encryption of the file

A refused start goes to the log only, because no server runs.

## Five faults of today that must go first

A restart hides the first four today. With a file, they become permanent.

1. **An administrator can lock themselves out.** After a suspend of the default tenant, the administrator gets 403 when they try to activate it. The reason is that `/api/v1/tenants/{id}` first checks the tenant of the caller (`server.go:152`). Repair: on these paths and on the masking policy paths, an administrator does not need an active tenant. Other users keep the check.
2. **A deleted tenant can come back.** Suspend and then activate makes it active again. Repair: delete is final. Suspend, activate and update of a deleted tenant answer 409.
3. **A delete keeps the masking policy** and the text of the record. The new delete order repairs both.
4. **A new tenant is open before it has a policy.** Create makes it active at once. Repair: create accepts an optional `"status": "suspended"`. The administrator sets the policy and then activates the tenant.
5. **A backup during a change can be wrong and still pass the verification.** Two tests forced the moment:
   - **A tenant delete while the backup copies the snapshot.** The delete compacts the WAL, so the archive gets the old snapshot and the new WAL. The restored store opened without an error, a confirmed node was absent, and an edge pointed to it. This window lasts as long as the copy of the snapshot.
   - **A new snapshot between "open the file" and "read its size by its path"** (`archive.go:222`, `:242`). The archive holds a cut file with a correct hash, and the restored store refuses to open. This window is very short.

   Repair: open the WAL and the snapshot under the lock of `CompactWAL`, and then stream from the open files, with the size of the open file.

## What a client sees

- New: 500 when a save fails, 413 above the limit, 409 for a change of a deleted tenant, and the optional `status` in a create.
- A `GET` of a deleted tenant shows an empty name. Today it shows the name until the restart, and then 404.
- No other request or answer changes. This fits a minor release.
- **After the upgrade, an administrator must set tenants and policies one last time.** The old server had them in memory only, so no old state exists. Until then, the default tenant has no mask, as after each restart today. The release notes must say at the top: keep clients away until the policies are set.
- A downgrade ignores `tenants.json`, so the server works as it does today. After a new upgrade, the file has the state from before the downgrade. A tenant that was deleted in between is active again, without its data.

## Tests

Each test must fail against code without the part that it checks.

1. **Restart**: the probe from the start of this document becomes a permanent test. It copies the directory **before** `Close`, so code that saves only at `Close` fails.
2. **Power cut at each file operation**, for the first start, create, update, suspend, delete and set policy. The test holds its own list of confirmed changes outside the simulated disk. After the cut, each confirmed change must be there. The one change in progress can be there or not. A control run without a cut must confirm every change.
3. **Stop between the rename and the fsync**, start again on the same simulated disk, read the state, then cut the power. The state must be the same as the one that was read.
4. **Each file operation fails one time**, the rename included (`RoleFS` can do this, `FaultFS` cannot). The answer must fit the table, and the path must not be in it. Then the next change succeeds, the power is cut, and the file must have the state of that next change.
5. **A real server process**, stopped with `kill -9` during changes. This does not test the fsync, because the operating system keeps the data.
6. **Readers during a slow write** must not wait, tested at the file sync and at the directory sync. **Two writers at once** must keep both changes. **Update beside list** must have no data race.
7. **One test for each row**: the start table, the failure table, the five faults, the limit in both directions, the log line, the audit events, and `Close` during a write.
8. **Backup and restore** into an empty directory. **Key change** with an error at each write, and a check of the bytes on the disk before the restart.

The sweep opens the store on the real file system and then switches to the simulated disk. The target is less than one minute for all sweeps.

**The test tool needs a repair first** (`pkg/vfs/vfstest/crash.go`). Measured today:

- It refuses each fsync of a directory. A sweep could therefore pass although it never confirmed one change.
- It never loses data when the code forgets the fsync before the rename (0 of 100 seeds).
- It never undoes a create, a rename or a remove (0 of 200 seeds for each).

The repair: directories can be opened and synced, the data follows a file through a rename, and each directory keeps an ordered list of changes that are not safe yet. A power cut undoes the data first and then the directory changes, the newest first. The undo is an option, so the present tests stay as they are. The tool gets tests for its own mistakes.

**CI does not run the tests of 44 packages** (one of them, `pkg/vector`, had a single test in a different job). `TEST_PKGS` in the `Makefile` omits them. Examples are `pkg/tenant`, `pkg/masking`, `pkg/backup`, `pkg/auth` and `pkg/encryption`. The log of the last green run on `main` (52668360487) shows tests of 15 packages only. All omitted packages pass on the development machine, in 24 seconds together. The first pull request replaces the list with `./pkg/... ./cmd/...`, so a new package cannot be forgotten.

## Order of the work

This is a project, not a small change. Five pull requests, in this order:

1. The simulated disk, and the 43 packages that CI omits.
2. The backup fault (fault 5).
3. The administrator lockout, the final delete and the status in a create (faults 1, 2 and 4).
4. The safe document in `pkg/storage`, with key change, close and backup.
5. The registry, the API, the delete order, the audit events and the documents (`COMPLIANCE.md` 6.1, `CLAUDE.md`, the stability policy, a short ADR 0004).

Pull requests 1 to 3 are correct on their own and can go into a patch release, except the new `status` field, which needs a minor release.

## Decided here, open to correction

- The marker file, and a refusal when `tenants.json` is lost.
- `TENANT_ENABLED=false` still refuses a suspended or deleted tenant.
- A deleted tenant keeps its ID, status and times only. A change of it answers 409.
- The delete order: suspend, delete the data, then the final record.
- The limits of 16 MiB and 24 MiB.
- After the upgrade, a tenant with data and no record gets 403, as today. The server does not activate it by itself.

## Left to the builder

Names of types and functions, the split into files, the exact text of messages, and the way to publish the current state to readers.

## Found on the way, separate work

- **Repaired in #814.** An older snapshot could replace a newer one after `CompactWAL` or `Close` had shortened the WAL. A snapshot after `Close` could empty an mmap store. A snapshot could empty a WAL that held one write more than the snapshot. Each of the three lost confirmed data with no message, and a test showed each of them.
- `rules.json` has no hash, no marker and no fsync at the start, and it accepts a write after `Close`.
- A crash during `SetEncryption` can lock out both keys. Only library users can reach this.
- A new WAL file gets no fsync of its directory (`wal.go:58`). By the POSIX rules, the first confirmed writes of a new store can go away after a power cut. Not measured.

## Origin

The Goo session attacked the first version of the write rule. Four reviewers then read the first draft: a builder check, an architect, a security reviewer and a tester. Each claim about the present code that changed this document was tested or read in the code.
