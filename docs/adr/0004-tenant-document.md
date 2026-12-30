# 4. Tenants and masking policies in one document

Date: 2026-12-30
Status: accepted

## Context

The server held its tenant list and its masking policies in memory only. A
restart lost both: a masked value was then returned in clear text, and a
suspended default tenant was active again. A masking policy hides secret values,
so a lost policy is a disclosure.

The full design is in
`docs/superpowers/specs/2026-12-30-tenant-registry-persistence-design.md`.

## Decision

- `tenants.json` in the data directory holds the tenants and the policies
  together. It carries its own `version` and a hash of its content. An encrypted
  store seals it with the key of the store.
- `pkg/storage` keeps the document safe and does not know its content.
  `pkg/tenant` holds one immutable state, and it shows a change only after the
  save. Readers do not wait for the disk.
- One request reads one state, for the status check and for the masking.
- `tenants.marker` shows that the document existed. The server does not start
  when it cannot trust the document: lost, damaged, too large, an unknown
  version, an unknown field, or an unknown masking strategy.
- A tenant delete saves "suspended", then deletes the data, then saves the final
  record and removes the policy.

## Alternatives considered

- **Two files, one for tenants and one for policies.** A crash could keep one
  change and lose the other, and each key change would have one more file.
- **Records as nodes in the graph.** This needs no new file, but user queries,
  counts and deletes could reach the records.

## Consequences

- Each change writes the complete document. On the encrypted ext4 disk of the
  development machine, 10,000 tenants took a median of 34 ms.
- The content has a limit of 16 MiB. A change above it gets 413.
- A change of the JSON fields needs a new `version`. An older server refuses a
  newer document, so that its next write cannot drop a field.
- The hash finds accidental damage only. A person who can write to the data
  directory can edit, replace or delete the files.
- An older server ignores the document.
