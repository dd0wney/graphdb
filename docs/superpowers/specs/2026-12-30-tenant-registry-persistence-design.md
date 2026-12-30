# Design: a tenant registry that survives a restart

**Date**: 2026-12-30
**Status**: draft, waits for approval. Approach A was chosen on 2026-12-30.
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

**This work fails if** a restart shows data in clear text that was masked before, or if an administrator gets "saved" for a change that is not on the disk.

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

1. **Storage keeps one document safe** (`pkg/storage`). It knows the path, the envelope, the encryption, the safe write, the size limit and the key change. It does not know what a tenant is.
   `ReadTenantDocument() (content []byte, found bool, err error)` and `WriteTenantDocument(content []byte) error`.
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

- An encrypted store writes `{"version": 2, "sealed": "<base64>"}`. The sealed text is the complete version 1 document. `rules.json` uses the same pattern.
- The hash covers the content in compact form. A changed letter in a property name is still correct JSON, and it would switch off the masking of that property with no message.
- Policies are a separate section, because a server with `TENANT_ENABLED=false` has policies and no tenant records.
- The limit is 16 MiB. The server refuses a change that goes above it, with 413. It refuses a larger file at the start.
- The reader refuses an unknown version and an unknown field. An older server would otherwise drop a new field, and its next write would remove it.

### A change

1. Take the write lock. Make a new copy of the state with the change.
2. Write a temporary file in the same directory, fsync it and close it.
3. Rename it over `tenants.json`, then fsync the directory.
4. Make the new copy the current state. Release the lock. Answer the request.

**Readers never wait for the disk.** Each request reads the tenant list, so a lock during the fsync would stop the server for that time. Readers use the last complete state, which never changes in place. This also removes a data race of today: a `PUT` of a tenant beside a list request gave 16 race reports.

**When a step fails**, memory keeps the old state, and the temporary file goes away. The answer is 500 in both cases, but the text differs:

| Failure | What is true | Text of the answer |
|---|---|---|
| Before the rename | Nothing changed | "The change was not saved." |
| At the rename or after it | The new content can appear after a restart | "The result is not known. Send the request again." |

The next change writes the complete state from memory, so it also ends an unknown result. An fsync that failed is never repeated on the same file. The answer and the log do not show the path of the data directory to the client.

One limit stays: the server can stop after step 3 and before the answer. A repeated request is therefore harmless: a second policy or update gives the same state, and a second create gives 409.

### The start

| State on the disk | Result |
|---|---|
| No `tenants.json`, no `tenants.marker` | A new store, or the first start after the upgrade. The server writes both files with the default tenant. The log names each tenant that has data and no record |
| `tenants.json` is there and correct | Normal start. The server fsyncs the file and the directory before the first answer, and writes the marker if it is absent |
| `tenants.marker` is there, `tenants.json` is not | **The start stops.** The text says: restore the file from a backup, or delete the marker to start with an empty list and set each policy again |
| `tenants.json` is damaged, too large, or has an unknown version | **The start stops** and names the file |
| Plain file, and encryption is on now | The server writes it again encrypted |
| Encrypted file, and no key | **The start stops** |

- **Why the marker:** without it, a lost file looks the same as the first start after an upgrade, and all policies go away with no message. The marker is an empty file. The server writes it after `tenants.json`. A backup does not contain it, because a restored store starts from what the archive holds.
- **Why the fsync at the start:** the last run can stop between the rename and the fsync of the directory. The new content is then visible but not safe. A power cut after the start would bring the old content back.
- On the first start, the server also fsyncs the parent of the data directory, because the server can have created the data directory itself.
- Only the API server creates these files. A program that uses `pkg/storage` as a library gets no new file.

### Key change, backup and close

- `SetEncryption` writes the file again with the new key, in the same all-or-nothing procedure as `rules.json` and `keycheck.json`.
- `pkg/backup` adds `tenants.json` to its list. The archive format and its version do not change.
- `Close` waits for a write in progress before it releases `LOCK`. A write after `Close` gives an error.

### Four faults that must go first

A restart hides these faults today. With a file, they become permanent.

1. **An administrator can lock themselves out.** After a suspend of the default tenant, the server answers 403 to the administrator who wants to activate it, because `/api/v1/tenants/{id}` first checks the tenant of the caller (`server.go:152`). Repair: an administrator on these paths does not need an active tenant.
2. **A deleted tenant can come back.** Suspend and then activate makes it active again. Repair: delete is final. Suspend, activate and update of a deleted tenant answer 409.
3. **A delete keeps the masking policy.** Repair: the delete removes the policy in the same write.
4. **A delete keeps the text of the tenant record.** In memory this ends at the restart. In a file it stays. Repair: keep the ID, the status and the times only. The ID stays reserved.

### What a client sees

- New: 500 when a save fails, 413 above the limit, 409 for a change of a deleted tenant.
- A `GET` of a deleted tenant shows an empty name. Today it shows the name until the restart, and then 404.
- No other request or answer changes. This fits a minor release.
- **After the upgrade, an administrator must set tenants and policies one last time.** The old server had them in memory only, so there is nothing to read. The release notes must say this at the top.
- A downgrade ignores `tenants.json`, so the server works as it does today.

## Tests

Each test must fail against code without the part that it checks.

1. **Restart**: the probe from the start of this document becomes a permanent test.
2. **Power cut at each file operation**, for the first start, create, update, suspend, delete, set policy and key change. The test holds its own list of confirmed changes outside the simulated disk. After the cut, each confirmed change must be there. The one change in progress can be there or not.
3. **Stop between the rename and the fsync**, start again, read the state, then cut the power. The state must be the same as the one that was read.
4. **Each file operation fails one time.** The answer must fit the table above, and the next change must succeed.
5. **A real server process**, stopped with `kill -9` during changes.
6. **Readers during a slow fsync** must not wait. **Update beside list** must have no data race.
7. **The four faults**, the start table, a backup and restore, and a key change.

**The test tool needs a repair first.** The simulated disk (`pkg/vfs/vfstest/crash.go`) never undoes a create, a rename or a remove after a power cut: 0 of 200 seeds for each. A missing fsync of the directory is therefore invisible to it. The repair is an option that the new tests switch on. The present tests stay as they are, because the option can show faults in other files that belong to separate work.

## Order of the work

This is a project, not a small change. Four pull requests, in this order:

1. The option in the simulated disk.
2. The faults 1 and 2 above. They are correct on their own.
3. The safe document in `pkg/storage`, with key change and backup.
4. The registry, the API, the faults 3 and 4, and the documents (`COMPLIANCE.md` 6.1, `CLAUDE.md`, the stability policy, a short ADR 0004).

## Decided here, open to correction

- The marker file, and a refusal when `tenants.json` is lost.
- Suspend, activate and update of a deleted tenant give 409.
- A deleted tenant keeps its ID, status and times only.
- The limit of 16 MiB.
- After the upgrade, a tenant with data and no record gets 403, as today. The server does not activate it by itself.

## Left to the builder

Names of types and functions, the split into files, the exact text of messages, and the way to publish the current state to readers.

## Found on the way, separate work

- `rules.json` has no hash, no marker and no fsync at the start.
- A new WAL file gets no fsync of its directory (`wal.go:58`). By the POSIX rules, the first confirmed writes of a new store can go away after a power cut. Not measured.

## Origin

The Goo session attacked the first version of the write rule. The marker, the fsync at the start, the unknown result, the hash and the wider gap in the simulated disk come from its answer or from the checks that followed.
