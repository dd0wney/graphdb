# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

> **Release signing.** From v0.8.0, release artifacts are GPG-signed; see
> [`docs/RELEASE_SIGNING.md`](docs/RELEASE_SIGNING.md) to verify a download.

## [Unreleased]

### Read this before you upgrade

**After the upgrade, set your tenants and masking policies one last time, and keep clients away until
you have done it.** The old server kept them in memory only, so there is no old state to read. Until you
set a policy again, the `default` tenant has no mask, as after each restart before. A tenant that has data
and no record gets 403, and the start logs its ID.

### Added

- **Tenants and masking policies survive a restart, a crash and a power cut.** The server saves them in
  `tenants.json` in the data directory before it confirms a change. An encrypted store encrypts the file,
  a key change writes it again, and a backup includes it. See
  [`docs/adr/0004-tenant-document.md`](docs/adr/0004-tenant-document.md).
  - The server does not start, and exits with a non-zero code, when it cannot trust the file. Examples:
    the file is damaged, it has an unknown version or masking strategy, or it is absent although
    `tenants.marker` shows that it existed.
  - For a program that uses graphdb as a library: `ReadTenantDocument` and `WriteTenantDocument` keep the
    file, and `tenant.Registry` replaces `tenant.TenantStore` and `masking.PolicyStore`.
- **Audit events** for a save that failed or whose result is not known, a delete that is not complete, a
  masking policy that a delete removed, a start with a new empty tenant list, and a start that encrypts a
  plain `tenants.json`.

### Changed

- **A change of a tenant or a policy can fail.** The answer is 500 with "The change was not saved." or
  "The result is not known. Send the request again.", and 413 when the tenant list and the policies would
  go above 16 MiB.
- **A tenant delete suspends the tenant first.** It then deletes the data, and removes the masking policy
  last. If a step after the suspend fails, the answer is 500 with "The delete is not complete. Send the
  request again.", and the tenant stays suspended with its policy. An activate while the delete runs gets
  409. The start logs the ID of a deleted tenant that still has data.
- **A deleted tenant keeps its ID, status and times only.** A `GET` shows an empty name.
- **`TENANT_ENABLED=false` no longer opens a suspended or deleted tenant.** Such a tenant gets 403. A
  tenant with no record is accepted, as before.
- An older server ignores `tenants.json`. After a downgrade and a new upgrade, the file has the state from
  before the downgrade, so a tenant that was deleted in between is active again, without its data.

### Fixed

- **Breaking: full-text search split a word at every character outside ASCII.** `bó`, `bé` and `bí` were
  all the term `b`, so a search for one of them found all three, and a word in Cyrillic or Chinese
  script was not in the index at all. A word is now a run of letters, digits and combining marks of any
  script. `POST /search`, the GraphQL search fields, and the full-text part of hybrid search and
  retrieval had the fault. ASCII text gives the same terms as before.
  - One letter can be stored as one code point (`ḃ`) or as a base letter and a combining mark. The two
    forms are now equal in the full-text index and in its queries (Unicode NFC). Stored text does not
    change, and the full-text index is in memory only, so there is no migration. The LSA index still
    tells the two forms apart.
  - Accents still count: `fear` does not find `féar`. A search for an ASCII piece of a word, for example
    `caf` for `café`, no longer finds it.
  - A boolean search in GraphQL no longer changes its terms to upper case and back, which turned `ſ` into
    `s` and `ς` into `σ`. Its operators still match in any case.
  - The edit distance of a fuzzy search now counts characters and not bytes, so `bo` is one edit from
    `bó`.
  - A run of text without spaces, as in Chinese or Japanese, is one word: there is no word segmentation.
- **Breaking: `POST /query` returned the links of a variable-length pattern in the internal form.**
  `MATCH (a)-[r:NEXT*1..3]->(b) RETURN r` gave each link with keys such as `FromNodeID` and
  `TenantID`, and its properties as `{"Type": 0, "Data": "<base64>"}`. Each link in the list, also inside
  `COLLECT(r)`, now has the same form as a link that is returned alone: `id`, `from_node_id`,
  `to_node_id`, `type`, `properties`, `weight`. With zero hops (`*0..2`) `r` is now `[]` and not `null`.
  **The masking policy of a tenant now applies to these links.** Before, the list contained the value
  that the policy masks. A client that decoded the internal form must read the new one.
- **Breaking: a Cypher path whose first node has no variable matched nothing.**
  `MATCH ()-[r]->() RETURN count(r)` answered 0, and `MATCH (:Person)-[:KNOWS]->(b) RETURN b` gave no
  row, with no error. An unnamed node at any other place in the path worked. `MATCH`, `OPTIONAL MATCH`
  and `MERGE` had the fault, in the Go library and in `POST /query`.
  - **`MERGE` wrote a duplicate on every run.** `MERGE (:Team {name: 'a'})-[:PLAYS_IN]->(:League {name: 'b'})`
    never found its own path, so each run created the two nodes and the relationship again. The upgrade
    does not remove them. To find them, count the nodes for each key you merged on:
    `MATCH (t:Team) RETURN t.name, count(t) AS copies`.
  - **Check your writes before you upgrade.** A `CREATE`, `SET`, `REMOVE` or `DELETE` after such a
    `MATCH` did nothing, and now runs for each row. A `MERGE` that finds its path now applies
    `ON MATCH SET` and not `ON CREATE SET`, and gives one row for each path it finds, so a clause after
    it can run more than one time.
- **`POST /query` refused correct text inside a string literal.** A literal with `file:`, `data:`,
  `javascript:`, `onload`, `<script` or a similar text got a 400 answer (`query contains forbidden
  pattern`), so `CREATE (:Note {body: 'see file: a.txt'})` failed. The same text as a parameter was
  always accepted, so the refusal protected nothing. The filter no longer reads the content of a literal.
  It still refuses these patterns outside a literal, and a null byte everywhere. **A client that shows
  stored text in a web page must escape it**, as before.
- **A deleted tenant could become active again.** `PUT /api/v1/tenants/{id}` and `POST .../suspend`
  accepted a deleted tenant, and an `activate` after a `suspend` then succeeded. A delete is now final:
  `PUT`, `suspend` and `activate` on a deleted tenant answer 409 (before: 200, or 400 for `activate`). A
  second `DELETE` still answers 200. In the Go library, `Update`, `Suspend` and `Activate` of the tenant registry
  return `ErrTenantDeleted`, and `Update` with an empty `Status` keeps the stored status.
- **`PUT /api/v1/tenants/{id}` raced with every request that read the tenant.** It wrote to the stored
  record in place. Each change now stores a new record, so a tenant record that a Go caller holds
  does not change after the call.
- **An administrator could not reactivate the `default` tenant.** After a suspend, every request of an
  administrator without another tenant answered 403, `activate` too. On `/api/v1/tenants/{id}` and the two
  masking-policy routes, an administrator now passes without the status check of their own tenant. All other
  routes, and all other users, have the same check as before.
  - A policy can now be set on a suspended tenant (before: 403). A policy for a tenant that does not exist
    is still refused with 403, and for a deleted tenant the answer is 409 (before: 403).
  - `POST /api/v1/tenants` accepts `"status": "suspended"`, so that a tenant can get its masking policy
    before it accepts data. Any value other than `active` or `suspended` answers 400 (before: the field was
    ignored).

## [1.16.2] - 2026-12-30

**Upgrade if you manage users through the API, or if you make backups.** Up to v1.16.1, a user could keep
access that an administrator removed, and a backup during a tenant delete could lack confirmed changes. This
release corrects these faults and a loss of confirmed writes when two snapshots run at the same time. It
contains nothing else. The server now refuses to start on a damaged `auth/users.json` or
`auth/apikeys.json`, and a user change that cannot be saved answers 500.

### Security

- **User management did not remove access.** These faults are in the releases from v0.2.0 to v1.16.1.
  - `PUT /api/users/{id}/password` answered 200 and changed nothing. The old password stayed valid.
  - The server saved its users only when an API key was created or revoked. After a restart, a new user was
    gone, and a deleted user could log in again. A role change and a token revocation were lost too.
  - `/api/users`, `/auth/register` and `/auth/me` accepted the access token of an administrator who was
    deleted, demoted or revoked, until the token expired (15 minutes). In that time the token could create a
    new administrator.
  - A refresh token stayed valid for up to 7 days after a password change or a revocation, and it gave new
    access tokens.
  - `DELETE /api/users/{id}/password` deleted the user. An unknown path below a user now answers 404.

  **After the upgrade:** examine the list of users (`GET /api/users`), and delete each user that must not be
  there. Then repeat each password change, role change and token revocation of the past. Also examine the
  API keys of each user whose access you removed: a password change and a token revocation do not end a key.
- **A user change is now saved before it takes effect.** If the save fails, the answer is 500, and the change
  has no effect in the running server. Send the request again until it succeeds: if the disk failed at the
  last step, a restart can show the change. A failed save of an API key revocation also answers 500 now.
- **An OIDC user is the same user after a restart.** Before, the next login could make a second account. The
  last change of the role counts: a lower role at the identity provider now applies at the next login, and a
  login no longer takes back the role that an administrator set here.
- **The server does not start when it cannot read `auth/users.json` or `auth/apikeys.json`.** Before, it
  started with an empty list, and the next save wrote over the file.
- **`graphdb-admin mint-token` has a new flag, `--data`.** It reads the ID and the token generation of the
  user from the data directory. A token without the ID of a real user no longer works on `/api/users`.

### Fixed

- **Two snapshots at the same time could lose confirmed writes.** A snapshot captures the state first and
  writes the file later. An older one could therefore replace the file of a newer one, after the WAL was
  shortened for the newer one. Each write between the two was then in neither file, and the next open gave
  no error.
  - On the server, a backup (`POST /admin/backup`) while a tenant was deleted could cause it, if the
    process then stopped before the next snapshot. A backup that still wrote its snapshot during a normal
    shutdown could cause it too.
  - Snapshots are now published in the order in which they captured the state.
  - A snapshot also emptied the WAL when an fsync of the WAL failed after the capture. A write from just
    before the failure could be lost. The store now writes a second snapshot first.
- **`Snapshot()` or `CompactWAL()` on a closed store could empty the store.** With the default mmap format
  the call replaced the snapshot with one that held almost nothing. Both now return `ErrStorageClosed`.
  Only a program that uses graphdb as a library could reach this.
- **A backup could copy the snapshot and the WAL from two different moments.** `POST /admin/backup` copied
  the snapshot first and the WAL later.
  - A tenant delete during the copy shortened the WAL between the two. The archive then lacked confirmed
    changes, also changes of other tenants, and it could hold a relationship without one of its nodes. The
    restore gave no error. **If you made a backup while a tenant was deleted, make a new backup.**
  - A new snapshot during the copy, from a tenant delete or from a second backup, could give an archive
    that passed verification and whose restored store refused to open. A restore test shows if an archive
    has this fault.
  - The server now opens all files of a backup at one moment, and a tenant delete waits for that step only.
    If a file cannot be opened, the request now answers 500. Before, it answered 200 with a truncated
    archive.
- **A crash while the server saved its users or its API keys could leave a file that is not complete.** Both
  files are now replaced in one step.

## [1.16.1] - 2026-12-30

**Upgrade if a tenant has a masking policy.** Up to v1.16.0, a policy covered whole nodes and relationships
in REST, and whole nodes in GraphQL. A query that returned a single property, the text of a search, and the
properties of a GraphQL edge gave the stored value (advisory GHSA-p4rc-4hq9-4662). This release corrects
that, and a crash of the strategy `tokenize`. It contains nothing else, and nothing changes for a tenant with no policy. A masked value in
these places is now text, so a client that read a number there gets a string. A policy is not access
control: see `docs/COMPLIANCE.md` 4.3 and 4.4.

### Security

- **A masking policy did not cover a property value that `POST /query` returned outside its node.** The
  policy masked `RETURN p`, but `RETURN p.ssn`, an alias, `COLLECT(p.ssn)`, `properties(p)` and a calculated
  value such as `toUpper(p.ssn)` gave the stored value. A column that is a property now has the masked
  value that the node has. A value calculated from a masked property, `SUM` and `AVG` included, is now
  `[REDACTED]`, unless it is empty or `null`. So is `n.similarity_score` when the policy masks the vector.
  The rows that a query finds, their order and their groups do not change, and a tenant without a policy
  sees no difference. With `auto_detect`, a calculation on a property with a detected name is redacted too,
  also when the property holds a number. A policy does not stop a user who can send queries or filters and wants to find a value:
  `docs/COMPLIANCE.md` 4.4 lists the ways that remain.
- **A masking policy did not cover the text of a search or the properties of a relationship in GraphQL.**
  The `snippet` of `POST /search` and `POST /hybrid-search`, and the `page_content` of `POST /v1/retrieve`,
  gave the stored text of each indexed property. GraphQL gave the stored `properties` of an edge, also in
  the answer of `createEdge` and `updateEdge`. All of them now follow the policy. A search still finds a node
  by its stored text.
- **A masking policy did not cover the links of a variable-length pattern.** `MATCH (a)-[r:NEXT*1..3]->(b)
  RETURN r` gave the stored value of each property in base64. The value is now masked. The form of the list
  does not change in this release: each value is still `{"Type": <n>, "Data": "<base64>"}`, and a masked
  value has type 0, which is text. The next minor release gives these links the form of a single link.
- **The masking strategy `tokenize` could stop the server.** All requests wrote to one map without a lock, so
  requests at the same time could end the process with `concurrent map writes`. The map also kept each masked
  value in memory. It is gone, and the tokens are the same as before.

## [1.16.0] - 2026-12-24

**Upgrade if you write through REST, or if one node or edge can grow to tens of megabytes.** Up to
v1.15.0 the server answered with success and then lost data in two cases: REST cut a string property at
10,000 bytes, and after a crash a node or an edge above about 48 MiB was lost together with every later
write. The upgrade does not repair a value that was cut; the entry below says how to find one. Two
entries are Breaking. A write that leaves a node or an edge above the limit is now refused. And
`POST /query` now runs the clauses after a `//` comment, which it ignored before: **check such queries
before you upgrade**, because a `DELETE` or a `SET` behind a comment now takes effect. No snapshot or
WAL format change.

### Fixed

- **Breaking: a node or an edge above about 48 MiB is refused. It was accepted, and after a crash it
  and every later write were lost.** The write-ahead log (WAL) wrote a record above 64 MiB with
  success, but replay refuses such a record and stops there. A crash before the next snapshot then
  lost that write and all the writes after it, of every tenant. A clean close writes a snapshot and
  lost nothing. Property bytes take a third more in a record, and an edge write or any delete records
  the whole entity, so a node that grew through small updates could reach the limit at its delete.
  - A write that would leave a larger node or edge is refused before it changes stored data, with
    `storage.ErrRecordTooLarge`. REST and `POST /query` answer 413, and a batch reports the item. The
    sum of all properties counts. The limit is the same for a store with a compressed WAL or with no
    WAL, which could hold more before.
  - The WAL itself refuses such a record with `wal.ErrRecordTooLarge` before it writes, and the other
    writes of the same flush succeed.
  - An entity above the limit from an earlier version stays readable and in the snapshot. **Before you
    delete it, remove its large properties in one request**, so that the rest is below the limit: a
    request that leaves it too large is refused. A direct delete applies, but it is durable only after the
    next snapshot, and the answer says so (202, `durable: false`).
- **A REST write cut a string property at 10,000 bytes and answered with success.** `POST` and `PUT`
  on `/nodes` and `/edges`, the batch routes and the upsert stored the first 10,000 bytes, also for
  a string inside a list or a map, and could end inside a character. They now store the full string.
  The limits are the request body, 10 MiB as before, and the size of the node or edge, see above.
  The Go constant `storage.MaxPropertyValueLength` is removed with the cut.
  GraphQL and a Cypher parameter never cut a value.
  **A value that was cut stays cut**: write it again from its source. To find cut strings, run
  `MATCH (n:Doc) WHERE size(n.body) = 10000 RETURN n` for each label and property that can hold long
  text, and `MATCH (a)-[r:REL]->(b) WHERE size(r.body) = 10000 RETURN r` for each edge type. Neither
  finds a string inside a list or a map: check those against the source. Name both nodes in the
  second query, because a pattern that starts with an unnamed node finds nothing today.
  **An upsert whose key is longer than 10,000 bytes creates a second node**, because the stored key is
  the cut one and no longer matches. Correct the stored key first.
- **Breaking: `POST /query` changed the white space of the query text.** Every run of spaces, tabs
  and newlines became one space before the parse, with three effects, the first two with no error:
  - A string literal lost its white space: `CREATE (:Note {body: 'a  b'})` stored `a b`. It now
    stores the text as written. A value stored before does not change, and the same literal no
    longer finds it.
  - A `//` comment took the rest of the query, not the rest of its line. The clauses after it were
    ignored: a `WHERE` or a `LIMIT` had no effect, and a query that starts with a comment did
    nothing and answered `affected: 1`. A comment now ends at its line. **Check any query that has a
    comment before its last line, because its later clauses now run**, a `DELETE` or a `SET`
    included. A query with a syntax error in those clauses is now refused.
  - A syntax error always said line 1. It now names the line and the column, counted from the first
    character of the query that is not white space. The column counts bytes.

  Every client of `POST /query` had this fault, the Go client included. The CLI, the TUI and a Go
  program that embeds the engine did not, and neither did a parameter.

## [1.15.0] - 2026-12-24

A Cypher string literal keeps its text: up to v1.14.0, a literal with a character outside ASCII was
stored corrupted. **Upgrade if a query of yours writes such text in a literal**, and read the entry
below for how to repair stored values, because the upgrade does not change them. A Cypher aggregate
now takes any expression as its argument, where it dropped most of them with no error. Two entries
are Breaking: a literal no longer finds the text that it corrupted before, and a fault inside an
aggregate argument now fails the query. No snapshot or WAL format change.

### Fixed

- **Breaking: a Cypher string literal corrupted every character outside ASCII.** The lexer read a
  literal byte by byte, so `CREATE (:City {name: 'Zürich'})` stored `ZÃ¼rich`, and
  `WHERE c.name = 'Zürich'` did not find a name that REST, GraphQL or a parameter had stored
  correctly. Literals in every clause had the fault, since the first release. They now keep their
  text. The fault did not affect parameters, REST or GraphQL. **Stored values do not change on
  upgrade.** A value that a literal wrote before is still corrupted, and the same literal no longer
  finds it, so a `MERGE` on it creates a second node. To repair a property, read it, convert it, and
  write it back with a parameter. In Python the conversion is
  `value.encode("latin-1").decode("utf-8")`; when that raises `UnicodeError` or returns the same
  text, the value was not corrupted. Check the result before the write, because a correct text that
  really contains `Ã¼` converts too.
- **A long string literal took quadratic time.** The lexer copied the value again for each byte, so
  a literal of 9 KB cost 13 ms and 43 MB, and one of 400 KB cost 15 s in the CLI or in a Go program
  (HTTP refuses a query above 10,000 bytes). The cost is now linear: 0.01 ms and 1 ms.
- **A Cypher aggregate dropped an argument that was not a property or a variable.** The parser kept
  only those two forms, so over three rows `sum(1)` was 0, `collect(1)` was `[]`, `count(null)` was
  3, and `sum(size(p.name))` and `sum(CASE WHEN ... THEN 1 ELSE 0 END)` were 0, all with no error.
  They now give 3, `[1, 1, 1]`, 0 and the real sums. An operator in the argument, for example
  `sum(p.v * 2)` or `count(p.v > 10)`, was a syntax error and now works. `WITH` refused every such
  argument and now takes it. `count(*)` and `count(DISTINCT x)` are still syntax errors.
- **`sum(m.key)` over a map was 0**, where `RETURN m.key` gives the value. Every aggregate had this
  fault for a map that a `WITH` or an `UNWIND` bound.

### Changed

- **Breaking: a fault inside an aggregate argument now fails the query.** An undefined variable, an
  unknown function, a missing parameter or a nested aggregate there, for example
  `count(nosuchfn(p.v))` or `sum(count(p))`, gave an answer, because no check saw the argument. The
  same fault outside an aggregate was already refused.
- **The column of an aggregate with no alias shows its argument.** `RETURN sum(1), count(1)` gave
  the columns `SUM(*)` and `COUNT(*)`, and now gives `SUM(1)` and `COUNT(1)`. The columns of
  `count(p)` and `sum(p.v)` do not change, and an alias (`AS n`) is the stable way to name one.
- **A Cypher string literal that is not valid UTF-8 is a syntax error.** It has no correct reading.
  A JSON request cannot carry such text, so this concerns only the CLI and Go programs.

## [1.14.0] - 2026-12-15

Cypher follows openCypher in four more places: `RETURN ... LIMIT 0` keeps no row, a repeated `SKIP`
or `LIMIT` and `SKIP` after `LIMIT` are refused, a `MERGE` with a null property value is refused,
and a `CREATE` with a null property value stores no property. Three of these are Breaking: a query
that ran before can now fail, or store a node with one key less. A `vector.similarity` query now
fails on an unreadable record, where it dropped the row. Go programs that set or read
`query.Query.Limit` must change, because it is now `*int`. No snapshot or WAL format change.

### Fixed

- **A Cypher `vector.similarity` query skipped an unreadable record with no error.** When the
  vector index returned a node whose snapshot record does not decode, the vector step dropped the
  row and answered with the rest, one row short with no sign of it. The query now fails with
  `ErrRecordUnreadable`, as `GetNode` and `StreamNodes` do (CC11); over HTTP that is a 500. A node
  that is not found, deleted since the search or of another tenant, is still skipped.
- **Cypher `RETURN ... LIMIT 0` kept every row, where openCypher keeps none.** `Query.Limit` was an
  `int` whose zero also meant "no `LIMIT`", so the plan read `LIMIT 0` as absent. A query with
  `RETURN` and no grouping key but with an aggregate, for example `RETURN count(p) LIMIT 0` or
  `RETURN count(p) SKIP 1`, also ignored `SKIP` and `LIMIT`, and always gave its one row. Both
  now give no rows. A query with no `LIMIT` still gives every row. `WITH ... LIMIT 0` already
  kept none since #773.

### Changed

- **Breaking: a Cypher `CREATE` with a null property value now stores no property, as openCypher
  does.** `CREATE (n:L {a: null, b: 1})`, `CREATE (n:L {a: $p})` with a null `$p`, and a row
  expression that is null, stored `a` as a JSON null from #637. They now store no `a`, for nodes and
  for relationships. `n.a` and `n.a IS NULL` give the same answer as before; `keys(n)`,
  `properties(n)` and a REST read of the node no longer show `a`. A property already stored as null
  stays as it is. REST `POST /nodes` still stores a JSON null (CC24), and `SET n.a = null` still
  removes the property.
- **Breaking: a `MERGE` whose property value is a literal null or a null parameter is now refused,
  with no write.** `MERGE (n:L {id: null})` and `MERGE (n:L {id: $p})` with a null `$p` created a
  node with a null key on every run, because a null key never matches. The error is the one a null
  row expression already gave: `MERGE: Cannot merge node using null property value for id` (or
  `relationship`).
- **Breaking: a repeated `SKIP` or `LIMIT` after `RETURN`, and `SKIP` written after `LIMIT`, are
  now refused.** `RETURN x SKIP 1 SKIP 2` and `RETURN x LIMIT 1 LIMIT 2` parsed, and the last value
  replaced the first with no error; the error now says `repeated SKIP` or `repeated LIMIT`. graphdb
  applies `SKIP` before `LIMIT` whatever the text order, so `RETURN x LIMIT 2 SKIP 1` gave the rows
  of `SKIP 1 LIMIT 2`. openCypher allows `SKIP` only before `LIMIT`, and the parser now refuses the
  other order with a message that says to write `SKIP` first. The same forms after `WITH` were
  already refused.
- **`query.Query.Limit` is now `*int`, `nil` when the query has no `LIMIT`**, the same as
  `WithClause.Limit`. Go code that sets or reads the field must change; code that only parses and
  runs query text needs no change. EXPLAIN shows `limit=none` for a query with no `LIMIT`, where it
  showed `limit=0`.

## [1.13.1] - 2026-12-15

A security patch with one fix: a Cypher `vector.similarity` query from one tenant read the
nodes of the default tenant (advisory GHSA-73jr-qf3w-93fx). The release is v1.13.0 plus #783;
the other commits since v1.13.0 change only documentation and release pointers. No snapshot or WAL
format change. Go programs that call `Executor.SetVectorSearch` directly must pass functions
that take the tenant (see below).

### Security

- **Cypher `vector.similarity` read another tenant's nodes.** When a `WHERE` held
  `vector.similarity(n.prop, $q) > t` and the default tenant had a vector index on `prop`,
  `/query` searched the default tenant's index and fetched its nodes for every caller. A query
  from another tenant returned the default tenant's nodes and missed its own. The vector step now
  searches and fetches as the caller's tenant, and the optimiser reads the caller's index and
  metric. A tenant with no index on the property gets the scan and the function, as before.
  Plain `MATCH`, the REST vector routes and GraphQL were not affected.
  **Breaking (Go API):** `query.VectorSearchFunc`, `HasVectorIndexFunc` and `GetNodeFunc` take a
  tenant ID as their first argument, so a direct caller of `Executor.SetVectorSearch` must pass
  tenant-aware functions. `queryutil.WireCapabilities` does this already.

## [1.13.0] - 2026-11-30

A minor release. Most of it is Cypher correctness: graphdb now follows the openCypher rules for
null, three-valued logic, `ORDER BY`, `UNWIND` and `WITH ... SKIP/LIMIT`, and it refuses a query
it cannot answer correctly instead of returning a wrong result. **Two changes are marked
Breaking**: graphdb refuses clauses that it would run in a different order from the text, where it
used to run them and give a wrong answer. Several other queries that gave null or a wrong value
now fail with HTTP 400; each is listed under Changed. An encrypted store now refuses a wrong key
at open through a new `keycheck.json` file (Security). The release also carries the two fixes
that v1.12.1 backported to `release/v1.12.x` (the property-index `WHERE` and the parameter value
in each query segment, advisory GHSA-fjm7-wf5c-2jhh). No snapshot or WAL format change.

### Added
- **`UNWIND` takes any expression, not only a property reference (#765).** `UNWIND $xs AS x`,
  `UNWIND [1, 2, 3] AS x` and `UNWIND $items AS item RETURN item.id` now work, so a client can send
  a list in one request instead of one request per item. A stored array (`StringArrayValue`,
  `IntArrayValue`) and a typed-slice parameter from a Go caller now unwind one row per element; they
  gave one row that held the whole list. `UNWIND` uses the list rule that `=` and `IN` already use:
  every list except bytes.
- **A pattern property map takes an expression that reads a row variable (#765).** A batch upsert
  now runs in one request: `UNWIND $items AS item WITH item MERGE (n:L {id: item.id}) SET n.text =
  item.text RETURN n.id`. The map `{id: item.id}` is calculated for each row in `CREATE`, `MERGE`
  (the node, the relationship, `ON CREATE` and `ON MATCH`), `MATCH` and `OPTIONAL MATCH`. A second
  run with the same items adds no node. A `MERGE` whose key is null for any row is refused before
  that `MERGE` writes, as openCypher refuses it; a clause earlier in the query keeps its writes,
  because Cypher writes in graphdb are not transactional (coord
  `graphdb:v1.4-cypher-no-rollback-after-refusal`). A pattern map with a row value does not use a
  property index: each row scans the tenant's nodes, so 500 items took about 0.7 s against 4,000
  nodes in a probe. `MERGE` directly after `UNWIND` in the same
  segment, without `WITH`, is still refused: graphdb runs `MERGE` before `UNWIND` in a segment, so
  the `MERGE` would run once with no item. The `WITH item` starts a new segment, and the `MERGE`
  then runs once for each row. A negative number in a map, such as `{id: -1}`, parses now; it was
  a syntax error (coord `graphdb:v1.4-cypher-negative-literal-in-map`).

- **`range(start, end[, step])`.** It returns the integers from `start` to `end`, both included,
  as openCypher does: `step` is 1 when absent, a negative `step` counts down, and a range that
  cannot reach `end` is the empty list. A `step` of 0, an argument that is not an integer, and a
  list of more than 1,000,000 elements are errors. A literal fault is refused before the query
  runs. A fault that is known only at run time, such as a parameter `$step` of 0, still gives null,
  because the evaluator discards a function's error; that is a wider change, not made here.
- **Context-aware algorithm variants, for library callers.** Each is the existing function with a
  leading `context.Context`; the old function is unchanged and calls it with `context.Background()`.
  In `pkg/algorithms`: `PageRankForTenantContext`, `ShortestPathForTenantContext`,
  `KHopNeighboursForTenantContext`, `NodeSimilarityPairForTenantContext`,
  `PredictLinkScoreForTenantContext`, `DetectCyclesForTenantContext`. In `pkg/vector`:
  `(*Emeans).TrainContext`. Each returns an error that wraps `ctx.Err()` and no partial result.

### Changed
- **Breaking: clauses that graphdb runs in a different order from the text around `UNWIND` are now
  refused.** In one query segment graphdb runs `MATCH`, `OPTIONAL MATCH` and `MERGE` before
  `UNWIND`, and `CREATE`, `SET`, `REMOVE`, `DELETE` and `DETACH DELETE` after it. The parser now
  refuses both of these classes, with a message that names the `WITH` split:
  - `MATCH`, `OPTIONAL MATCH` or `MERGE` written after `UNWIND` in the same segment, for example
    `MATCH (a) UNWIND a.tags AS t MERGE (n:T)`;
  - `UNWIND` written after `CREATE`, `SET`, `REMOVE`, `DELETE` or `DETACH DELETE` in the same
    segment, for example `MATCH (a) SET a.n = a.n + 1 UNWIND a.tags AS t` or `CREATE (n:L {tags:
    $tags}) UNWIND n.tags AS t`.

  Forms in both classes parsed in earlier releases, with `UNWIND` of a property reference, and ran
  in plan order, not text order. A write before `UNWIND` ran once per element, or not at all for an
  empty list: `SET a.n = a.n + 1` added the list length, and `CREATE (n:L {tags: $tags}) UNWIND
  n.tags` made no node. A `MERGE` after `UNWIND` ran once, before the list was read, so it ran for
  an empty list too and could not use the element. With list literals and parameters now allowed,
  the same order would also make `UNWIND [] AS x MERGE (n:L)` create a node. Split such a query
  with `WITH`, which gives the openCypher result: `MATCH (a) UNWIND a.tags AS t WITH a, t MERGE
  (n:T)`, or `MATCH (a) SET a.n = a.n + 1 WITH a UNWIND a.tags AS t`.
- **Breaking: more clauses that graphdb runs in a different order from the text are now refused.**
  In one query segment graphdb runs `MATCH`, `WHERE`, `OPTIONAL MATCH`, `CALL`, `MERGE`, `UNWIND`,
  `CREATE`, `SET`, `REMOVE`, `DELETE` and `RETURN` in that order, whatever the text order. The
  parser now refuses three more classes, with a message that names the `WITH` split (or, for the
  last class, `RETURN`):
  - `OPTIONAL MATCH` written after `CREATE`, `MERGE`, `SET`, `REMOVE` or `DELETE`, for example
    `CREATE (n:L {k: 1}) OPTIONAL MATCH (m:L) RETURN m.k`, which gave `null` for `m.k`;
  - `CREATE`, `SET` or `REMOVE` written after a clause that the plan runs later: `SET` or `REMOVE` or
    `DELETE` before `CREATE`, `REMOVE` or `DELETE` before `SET`, and `DELETE` before `REMOVE`
    (`DETACH DELETE` counts as `DELETE`), for example `MATCH (a:A) REMOVE a.id SET a.id = 5 RETURN
    a.id`, which left `id` null because `SET` ran first;
  - `MERGE` written after `CREATE`, `SET`, `REMOVE` or `DELETE` when an earlier `MERGE` hid the write
    from the old check, for example `MERGE (x:L {k: 1}) SET x.k = 2 MERGE (y:L {k: 2})`, which made
    two `L {k: 2}` nodes because both `MERGE`s ran before the `SET`;
  - any clause written after `RETURN`, except `ORDER BY`, `SKIP`, `LIMIT` and `UNION`, for example
    `UNWIND [1] AS x RETURN x CREATE (n:Z)`, which created the node although `RETURN` ends a query
    part in openCypher. Put the clause before `RETURN`.

  The first three classes parsed in earlier releases and gave the plan-order result with no error.
  Split them with `WITH`, which gives the openCypher result: `CREATE (n:L {k: 1}) WITH n OPTIONAL
  MATCH (m:L) RETURN m.k`, or `MATCH (a:A) REMOVE a.id WITH a SET a.id = 5 RETURN a.id`. In the last
  class, a write, `MATCH`, `OPTIONAL MATCH` or `UNWIND` after `RETURN` parsed before and ran as if
  written before it. `WITH` after `RETURN` also parsed, and the query then dropped the `RETURN`.
  `WHERE` after `RETURN` was already refused; only its message changes.

- **The column name of a bare variable has no trailing dot.** A result column that names a
  variable with no property was `n.`, with a dot after the variable. It is now the variable
  alone, in `columns` and as the key of each row, in `POST /query` and in the Go API.
  `MATCH (n) RETURN n` named its column `n.` and now names it `n`.
  `MATCH (p:Person) WITH p.age AS age RETURN age` named its column `age.` and now names it `age`.
  `MATCH (n) RETURN count(n)` named its column `COUNT(n.)` and now names it `COUNT(n)`.
  The old name is not kept beside the new one. A client that reads a row by the old key, for
  example `row["n."]`, must change to the new key, `row["n"]`. A column with a property
  (`n.name`, `COUNT(n.age)`) and a column with an alias (`AS x`) keep their names.
- **A non-boolean operand of `NOT`, `AND`, `OR` or `WHERE` is now an error, where it was coerced.**
  `WHERE NOT n.s` with a string or number property used to read a non-empty string, a non-zero
  number, a list or a node as true. It now stops the query with HTTP 400 and
  `a boolean is necessary here, but the value is a string` (or integer, float, list, map, node).
  null stays unknown, so a row with no value is dropped, not refused. `CASE WHEN` follows the
  same rule. These forms selected rows before and now answer 400, because the value is not a
  boolean: `WHERE search(p.name, 'alice')` (the function returns a float score, so write
  `WHERE search(p.name, 'alice') > 0.5`), `WHERE size(p.name)`, `WHERE length(...)`,
  `WHERE id(p)`, `WHERE abs(...)`, `WHERE keys(p)`, `WHERE labels(p)`, `WHERE toString(p.b)`,
  `WHERE p.n + 0`, `WHERE -p.n`, `WHERE $x` with a string parameter, and
  `WITH count(p) AS c WHERE c`. `CASE WHEN <condition>` selects the `ELSE` branch when the
  condition is null, and the condition of a function that fails reads as null, so
  `CASE WHEN toBoolean(p.tags) THEN 'y' ELSE 'n' END` with a list property gives 'n' where it gave null.
- **`=` and `<>` with a null operand now give null, and `WHERE` removes the row.** A null operand
  is a null literal, a property the node does not have, a null parameter, a null variable from
  `OPTIONAL MATCH`, or an operand that is itself unknown. `null = null` and `null <> null` are null.
  `WHERE p.x = null` returned the nodes that have no `x` before and returns no rows now. It was
  never the correct form: write `WHERE p.x IS NULL`. `WHERE p.x <> 1` no longer returns a node
  that has no `x`. Two non-null values of different types are still not equal, so `'a' = 1` is
  false and `'a' <> 1` is true. `RETURN` shows null in place of true or false for these forms.
  The simple `CASE p.x WHEN ...` form already matched no branch for a null operand and is unchanged.

  | Query | Before | Now |
  |---|---|---|
  | `WHERE p.nosuch <> 1` | every node | no rows |
  | `WHERE p.a <> 1` (a is 1, 2, none) | the nodes with a=2 and with no `a` | the node with a=2 |
  | `WHERE p.nosuch = null` | every node | no rows |
  | `WHERE p.a = null` | the nodes with no `a` | no rows |
  | `WHERE p.a = $v`, `v` null | the nodes with no `a` | no rows |
  | `WHERE NOT (p.nosuch = 1)` | every node | no rows |
  | `WHERE p.s <> 1`, `s` a string | every node | the nodes that have an `s` |
  | `RETURN null = null` | true | null |
  | `RETURN 1 = null` | false | null |
  | `RETURN p.nosuch <> 1` | true | null |
  | `RETURN 'a' = 1` | false | false |
  | `SET n.x = (p.a = p.nosuch)` | stores false | removes `x` |

  `IN`, and `=` and `<>` of lists and maps, follow the same null rule. A null inside a list or a
  map makes the comparison null, unless a different length, a different key set or another element
  already makes it false. `x IN list` is true if one element equals `x`, null if none does and one
  comparison is null, and false otherwise. `x IN null` is null, and `x IN []` is false, also for a
  null `x`. `WHERE x IN $list` returns the same rows as before, because null and false both remove
  a row. `WHERE NOT (x IN $list)` now returns no row for a `$list` that holds a null and does not
  hold `x`. The simple `CASE` form matches a `WHEN` branch only when the equality is true. The
  pattern property match (`MATCH (n {tags: $v})`), `MERGE` and uniqueness rules still compare a
  stored value with a pattern, and are not changed. A stored float32 vector compares with a
  JSON number at float32 precision, so `WHERE p.embedding = $vec` still finds the node. The reference is the openCypher TCK:
  `Comparison1.feature` scenarios 6 and 7, `List3.feature` and `List5.feature` scenarios 20 to 41.

  | Query | Before | Now |
  |---|---|---|
  | `RETURN null IN [1]` | false | null |
  | `RETURN 1 IN [null]` | false | null |
  | `RETURN 1 IN [1, null]` | true | true |
  | `RETURN 4 IN [1, null, 3]` | false | null |
  | `RETURN null IN []` | false | false |
  | `RETURN [1, null] = [1, null]` | true | null |
  | `RETURN [null] = [1]` | false | null |
  | `RETURN [1] = [1, null]` | false | false |
  | `RETURN [1, 2] <> [1, null]` | true | null |
  | `WHERE NOT (p.a IN [2, null])`, `a` is 1 | the node | no rows |
- **An arithmetic error now stops the query with HTTP 400, where it returned null.**
  `RETURN 1 / 0`, `RETURN 1 % 0`, `RETURN 'a' + 1` and `RETURN -'a'` returned a null column; the
  same holds for `p.name + 1` over a string property and for `10 / p.zero`. They now fail with
  `Query error: division by zero`, `modulo by zero` or `cannot apply + to string and integer`.
  The refusal applies in `RETURN`, `WITH`, `WHERE`, `SET`, function arguments and `CALL`
  arguments. A `WHERE`, `WITH ... WHERE` or `OPTIONAL MATCH ... WHERE` filter used to drop the row
  of such an error, so `WHERE p.age / 0 > 1` returned no rows; it now stops the query. `SET n.x =
  n.i / 0` already failed and now answers 400, not 500, and `SET n.x = 100 / n.age + 1` or
  `SET n.x = toString(1 / n.age)` no longer removes `x` where `age` is 0.
  The message names the operator and the Cypher types (integer, float, string, boolean, list,
  map) and never a value. `[1] + [2]` is valid openCypher that this executor does not support; it
  is refused with `list concatenation with + is not supported`. A null operand is still null
  (`1 + null`, `null / 0`), and a `CASE` branch or the right side of `AND` or `OR` that is not
  evaluated cannot refuse. Every Go number kind computes as `int64` or `float64`, so a
  procedure column such as `count` and a library caller's `int` parameter work in arithmetic.
  Integer overflow and the errors of functions and `CASE` keep their behaviour.
  Float division by zero (`1.0 / 0`, `0.0 / 0.0`) is refused too. openCypher gives infinity or NaN
  there; this server refuses on purpose, because a JSON response cannot carry either value.
  **A query that writes and then refuses keeps its writes.** The executor has no rollback, so
  `CREATE (n:New {v: 1}) RETURN n.v / 0` leaves the node, and `MATCH (n:Person) SET n.y = 1 RETURN
  n.name + 1` writes `y` on every node, and both answer 400. A client must not send such a query
  again without a check of the store.
- **`ORDER BY`, `MIN` and `MAX` use one total order of values.** A null sorts last for `ASC` and
  first for `DESC`, where its place depended on the input order before. The old comparison
  reported "equal" for a null against any value, and for two values of different types, so
  `[2, null, 1]` sorted differently for different input orders. `MIN` and `MAX` gave the same
  fault: `['a', 1]` gave `'a'` as the minimum and the maximum, and `[1, 'a']` gave `1` for both.
  The order of types, ascending, is: map, node, relationship, list, string, boolean, number, NaN,
  null. `DESC` reverses all of it. Inside one type: numbers by value across integer and float,
  false before true, strings by bytes, lists element by element with a shorter prefix first,
  nodes and relationships by id. Two maps compare by their sorted keys and then their values in
  key order, which the openCypher TCK does not fix. The reference is the openCypher TCK, features
  `ReturnOrderBy1` and `Aggregation2`. `MIN` and `MAX` still skip null, and now also take a list
  or a map: `MIN` of a list property over mixed values returns the list, as `Aggregation2` [12]
  requires, where the list was skipped before. The comparison operators (`<`, `>`, `<=`, `>=`,
  `=`, `<>`) are not changed, and a comparison of values with no common order still gives null.
- **A query that names a variable no clause defines is now an error, where it gave null.**
  `MATCH (p:Person) RETURN q.name` returned a column of nulls, `MATCH (p) SET q.x = 1` wrote
  nothing, and `CALL algo.labelPropagation(nosuch)` ran with its default values. The executor now
  reads the parsed query before any step runs and refuses with `undefined variable: q (in RETURN)`.
  The check covers the whole `WITH` chain and both sides of a `UNION`, so an earlier segment that
  writes does not run. The refusal does not depend on the data: a `MATCH` that finds no rows is
  refused too. After a `WITH`, only the names it binds are in scope. A `CALL` with no `YIELD`
  disables the check for the names after it, because its columns are known only when it runs.
- **A call to a function that is not registered is now an error, where it gave null.**
  `RETURN nosuchfn(1)` returned null; it now fails with `unknown function: nosuchfn()`, in any
  clause, before any step runs. Function names are case-sensitive, as they were at evaluation:
  `toupper` is not `toUpper`. `vector.similarity` is unknown until `SetVectorSearch` wires the
  executor. An aggregate inside an expression, such as `size(collect(n.x))`, is refused the same
  way; an aggregate works only as a whole `RETURN` or `WITH` item.
- **`POST /query` answers 400 with the message for a refused query, where it answered 500.** An
  undefined variable, an unknown function, an unknown procedure, a `YIELD` column the procedure
  does not return, and the `WITH` refusals now give `Query error: <message>`. Every other executor
  error keeps the 500 and the hidden text.
- **A comparison with no order is null, and `NOT`, `AND` and `OR` follow three-valued logic.** An
  ordering comparison (`>`, `<`, `>=`, `<=`) with a null, or between types with no common order, is
  now null and `WHERE` removes the row; before, `>=` and `<=` passed it. `NOT`, `AND` and `OR`
  follow the Kleene rules over such a comparison, and `NOT` of a null value is null, so
  `WHERE NOT n.flag` no longer returns a node that has no `flag` property. Use
  `n.flag IS NULL OR NOT n.flag` for the old result. `WHERE n.b AND n.c` and `WHERE n.b OR n.c` over
  boolean properties now work; before, a bare property in `AND` or `OR` was an error and dropped every row.
- **`RETURN` of an unordered comparison gives null, where it gave false.** `SET n.x = <comparison>`
  removes the property `x` when the comparison is null, as `SET n.x = null` does; before, it stored
  `true` or `false`.

### Fixed
- **The server wrote no snapshot when SIGTERM or SIGINT stopped it.** The signal handler closed
  graph storage and called `os.Exit`, while `main`, which `Shutdown` had let return, ran a deferred
  `Close` of its own. The two raced, and the process exited before the snapshot was written: in 10 of
  10 SIGTERM runs of v1.12.1-era code there was no `snapshot.mmap`, once a 0-byte
  `snapshot.mmap.tmp`. No acknowledged write was lost, because the WAL was never truncated and each
  restart replayed it (5 of 5 nodes back in every run). The cost is that a server always stopped by
  a signal never takes a snapshot: its WAL grows on every restart and every start replays all of it.
  From v1.4.0 the losing `Close` also logged a false `graph storage did not close cleanly ... storage
  already closed` error. The code is the same from v1.0.0. Shutdown now has one owner, which drains
  HTTP, then closes storage once and exits only after `Close` returns. The first stop after the
  upgrade writes the snapshot and truncates the WAL.
- **`WITH ... SKIP` and `WITH ... LIMIT` were ignored, and a write after them changed more rows than
  the query named.** `MATCH (a) WITH a SKIP 1 DETACH DELETE a` deleted every node. openCypher deletes
  all but one. `MATCH (p:Person) WITH p LIMIT 1 MATCH (q:Person) RETURN q.id` gave 1 row, and
  openCypher gives one row for each `Person` (6 in the test store). The parser read `SKIP` and
  `LIMIT` after a `WITH` as the first token of the next query part, and only `RETURN` reads them.
  Each release from v0.4.0, where the parser first read `WITH`, has the defect. `SKIP`, then `LIMIT`, now apply
  to the rows that the `WITH` projects, after aggregation. The same defect had a second form: a
  `SKIP` or `LIMIT` written before `RETURN`, or in a query part with no `RETURN`, limited nothing,
  so `MATCH (p:Person) LIMIT 1 DETACH DELETE p` deleted every node. openCypher does not accept that
  query. A `SKIP` or `LIMIT` that does not follow `RETURN` is now refused, because only `RETURN` or
  the `WITH` before it can own one. A `WITH` that has
  `SKIP` or `LIMIT` and also a `WHERE` is refused: "WHERE with SKIP or LIMIT after WITH is not
  supported yet: split the query with a second WITH". openCypher writes `WHERE` after `SKIP` and
  `LIMIT`, and the order in which they filter is not yet confirmed from a local source, so a
  refusal is safer than a guess. The value of `SKIP` and `LIMIT` after `WITH` is a number, and `LIMIT 0` keeps no rows. (Under `RETURN`, `LIMIT 0` still keeps every row; coord `graphdb:v1.4-cypher-return-limit-zero`.)
  A user who ran `SKIP` or `LIMIT` before a write, after `WITH` or not, must check what that write
  changed. `ORDER BY` after `WITH` is still refused
  (coord `graphdb:v1.4-cypher-with-order-by`).
- **The `linux/arm64` Docker image held `amd64` binaries.** Both image workflows build
  `linux/amd64` and `linux/arm64`, but each `go build` in the `Dockerfile` set `GOARCH=amd64`, so the
  arm64 image put amd64 binaries on an arm64 base. Nobody ran the published arm64 image to confirm
  the failure; the `Dockerfile` decides it. The builder stage now runs on the build host
  (`--platform=$BUILDPLATFORM`) and compiles for `$TARGETOS`/`$TARGETARCH`.
- **A write query that used a property index ignored every other condition of its `WHERE`.**
  With an index on `pid`, `MATCH (p:T) WHERE p.pid = 1 AND p.k > 5 DELETE p` deleted a node whose
  `k` is 1, although the `WHERE` is false for it. The index took the row, the `DELETE` ran on it,
  and the `WHERE` ran after the `DELETE`. `SET`, `REMOVE`, `DETACH DELETE`, `CREATE` and `MERGE`
  after such a `MATCH` wrote in the same way. A write that changed the property that the `WHERE`
  reads, for example `SET p.k = 9` with `p.k = 1`, answered `affected` 0 for a row that it changed.
  With no index on the property, each of these queries was correct. A read query returned the right
  rows. The cause is in the shape of `applyFilterPushdown`, which put the filter after the first
  `MatchStep` and, once the index had replaced that step, at the end of the plan. That code is the
  same in each release from v1.0.0 to v1.12.0, so each of them has the defect.
  The filter now stays directly after the step that reads the nodes, and `Optimize` checks this on
  every plan and runs the unoptimised plan if a pass breaks it. A user who ran such queries must
  check each `SET`, `REMOVE`, `DELETE`, `CREATE` or `MERGE` query that has a `WHERE` with an equality
  on an indexed property and one more condition. Look for nodes that were deleted or changed, and
  for nodes or relationships that were created, when the other condition was false.

  The same index path had a second defect. With a property index, a `MATCH` after a `WITH` lost
  the rows of the `WITH`, and a parameter in another condition of the `WHERE` read as null. A write
  therefore ran when the first part of the query matched nothing, and a read returned no rows.
  For example, `MATCH (a:Nope) WITH a MATCH (p:T) WHERE p.pid = 1 DELETE p` deleted every node
  with `pid` 1 although no `:Nope` node exists, and `MATCH (p:T) WHERE p.pid = 1 AND p.k > $one
  SET p.x = 1` wrote nothing and `... RETURN p.pid` returned no rows, although the node matched.
  A variable that the `WITH` had bound was also not kept to the same node. With no index, both
  queries were correct. The same releases, v1.0.0 to v1.12.0, have this defect. The index now only
  supplies the candidate nodes, and the code of `MatchStep` binds them to each input row. A user
  must also check each query that has an indexed equality and follows a `WITH`, or has a `$name`
  parameter in the same `WHERE`, whether it reads or writes.
- **A bare boolean in a predicate position now works.** `WHERE p.b`, `WITH p.b AS b WHERE b`,
  `OPTIONAL MATCH ... WHERE q.b` and `CASE WHEN p.b THEN ...` returned no rows (or null) because
  `Eval` of a property was always an error and the lenient filter dropped each row. One function,
  `evalPredicate`, now decides each of these places, and only true selects.
- **`NOT` of a function or `CASE` that gives null is now null.** `WHERE NOT toBoolean(p.s)` kept
  the row where `toBoolean` gave null, because the operand fell through to a two-valued `Eval`.
  The row is now removed, as openCypher requires.
- **An `ORDER BY` expression is now evaluated and sorts, where it was ignored.** `ORDER BY
  p.age + 1`, `-p.age`, `toUpper(p.name)` and `CASE ... END` returned the rows in match order with
  no error, and `ORDER BY p.age / 0` did not refuse. The expression is now evaluated once for each
  row, over the variables of the row and the aliases of `RETURN` (an alias wins over a variable of
  the same name), and it sorts with `ASC`, `DESC` and further sort items. The value never reaches
  the result. An arithmetic or type error in the expression stops the query with a 400. Two forms
  cannot sort and are refused as not supported: an `ORDER BY` expression after an aggregate, and an
  `ORDER BY` expression with `RETURN DISTINCT`. Order by a returned column or alias in those
  queries. `WITH ... ORDER BY` is not valid syntax here, as before.

- **A response that JSON cannot encode answers 500, not 200.** A value such as an infinite float
  made the encoder fail after the status line went out, so the client got status 200 with an empty
  or cut body. The server now encodes first and answers 500 with a JSON message that tells the
  client to read the state before it retries.
- **The answer of a query no longer depends on an index or on the order of the operands of `AND` and `OR`.**
  Take `MATCH (p:T) WHERE p.q AND p.id = 1 RETURN p.id AS id`, where node 2 holds a string in `q`.
  With an index on `id` the query returned node 1, and with no index it was refused, because the scan read
  node 2 and `p.q` is not a boolean; `WHERE p.id = 1 AND p.q` was not refused on the scan either. An error
  in one operand of `AND` or `OR` is now discarded when the other operand decides the result (`false AND
  error` is false, `true OR error` is true), and a `WHERE` or `CASE WHEN` condition that has a conjunct
  which is false or unknown excludes the row whatever error another conjunct gives. An error on a row
  that no conjunct excludes is still refused, with and without an index.
- **A numeric property in a pattern map matches across integer and float.** `MATCH (p {id: $v})` and
  `MERGE (p:M {id: $v})` now find a stored integer 7 when `/query` delivers the JSON number 7 as the float
  `7.0`, by the rule `WHERE p.id = $v` uses; before, the match failed and each `MERGE` created another node.
- **A parameter in a pattern property map is resolved in each clause and each query segment.**
  `OPTIONAL MATCH (p {id: $v})`, a `MATCH` or `OPTIONAL MATCH` after `WITH`, and each later part of a `UNION`
  kept the unresolved `$v`, which equals no stored value, so the query bound null or returned no rows with no
  error. A parameter that the caller did not supply now fails with `missing parameter: $v` in each of these
  places, and `Execute` (no parameters at all) refuses the same query instead of returning no rows. A parsed
  query that runs twice with different parameters now uses the second values; before, the first run's values
  stayed in the query. A parameter in `WHERE`, `RETURN`, `SET`, an `ORDER BY` expression or a `CALL` argument after a `WITH`, in
  `WITH ... WHERE`, or in a later part of a `UNION` read as null before, so the query returned no rows or
  partial rows with no error; it now has its value. A parameter that the caller did not supply is a refusal
  that names it, in every expression and every segment, through every entry point: `Execute`,
  `ExecuteWithContext`, `ExecuteWithOptions` and `ExecuteWithText` returned no rows, or a null row, and
  `POST /query` with no `parameters` field did the same. `POST /query` answers 400 for it where it answered
  500 for `WHERE` and `SET`. A run reads only the parameters that its own entry point set: a nested call
  with the context of an outer run no longer sees the outer values. A parameter inside a list literal
  (`RETURN [1, $v]`, `WHERE p.id IN [$v, 2]`, `SET p.tags = [$a, 'x']`) is resolved; before, the response
  held an internal object (`[1,{"Name":"v"}]`) and the `IN` test lost the row. `EXPLAIN` returns its plan
  through every entry point, with or without parameter values; `ExecuteWithText` used to run an `EXPLAIN`
  query. `PROFILE` of a query with `WITH`, or of a `UNION`, ran the first segment only and answered
  `affected=N` (and skipped a write after the `WITH`); it now returns the rows of the query without
  `PROFILE`, and its profile covers every segment. One parsed query can run from more than one goroutine:
  the executor no longer writes the bindings of the next `WITH` segment into the query.
- **Booleans order, and every Go number kind compares by value.** `false` sorts before `true`, and
  `=`, `!=`, `IN`, `ORDER BY`, `MIN` and `MAX` compare `int`, `int64`, the other integer kinds and
  floats by value; before, a Go `int` never differed from an `int64` and a string compared equal to
  a number in `CASE`.
- **A `CALL` stops at the query timeout.** `algo.pageRank`, `algo.kHop`, `algo.shortestPath`,
  `algo.nodeSimilarity`, `algo.linkPrediction` and `algo.detectCycles` discarded the context of the
  query, so a `CALL` ran to its end after the timeout passed or the client left. A `CALL` now stops
  at the query timeout: `POST /query` answers 408, and a `CALL` returns no rows. `algo.eMeans` also
  stops inside its training loop. The check costs one counter and one compare per node visited,
  with a context call once every 1024 nodes. `algo.pageRank` has no cap on `maxIterations`, by a
  decision of the owner, and the query timeout is the control.
  A cancelled `(*vector.Emeans).TrainContext` leaves the model as it was before the call.

### Security
- **An encrypted store refuses a wrong key at open, and a backup carries the check.** A new file,
  `keycheck.json`, holds a random value sealed under the store's engine. An open checks it after
  the data-directory lock and before any WAL or edge-store file is created. A key that does not
  decrypt it fails with `ErrEncryptionKeyMismatch`. A file that cannot be parsed fails with
  `ErrKeyCheckDamaged`, and an open never rewrites a damaged file. A directory with
  `keycheck.json` opened with no engine fails with `ErrEncryptionRequired`. The file is written
  after `rules.json` is sealed, as the last step of an open that can fail. `SetEncryption` keeps
  it in step, and restores the original `keycheck.json` and `rules.json` if either write fails,
  and `graphdb-admin backup` includes it. Residual risk: a directory last written by an older
  binary that holds no ciphertext accepts the first key it is given, because nothing on disk
  records the earlier key.
- **The development `docker-compose.yml` no longer publishes its ports to the network.** The server
  (8080), the license server (8082) and Postgres (5432) were published on every network interface.
  That file sets a public default `JWT_SECRET`, with which anyone who could reach the server could sign
  their own tokens, and a fixed Postgres password. The ports are now published on `127.0.0.1` only. Set
  `GRAPHDB_BIND=0.0.0.0` to reach them from other machines on purpose. `docker-compose.prod.yml` and
  the deployment scripts, which write their own compose file, are unchanged.

## [1.12.1] - 2026-11-14

A patch release from the branch `release/v1.12.x`, which starts at `v1.12.0`. It is not an ancestor
of `main`. It contains only corrections for Cypher queries that deleted or changed data that the
query did not select, in each release from v1.0.0 to v1.12.0. See the advisory
[GHSA-fjm7-wf5c-2jhh](https://github.com/dd0wney/graphdb/security/advisories/GHSA-fjm7-wf5c-2jhh)
and the [release notes](https://github.com/dd0wney/graphdb/releases/tag/v1.12.1) for the affected
queries and for what a user must check.

### Fixed
- **A write query that used a property index ignored every other condition of its `WHERE`, and an
  index lookup lost the rows that entered it.** This is the backport of #752. `main` has the same
  correction under `[Unreleased]`.
- **A `$name` parameter read as null after a `WITH`, in a later `UNION` branch, in an
  `OPTIONAL MATCH` pattern map and in a list literal, and a parameter that was missing from the
  parameter map was not refused in many places.** The release branch has a narrow correction
  (#758). `main` has the full correction (#741, #754), which also refuses a query that names a
  parameter and has no parameter map, and which gives `PROFILE` its parameters. v1.12.1 does not
  correct those two cases.

## [1.12.0] - 2026-11-07

A minor release. An encrypted store now seals the uniqueness-rule registry (`rules.json`), which
was the last plaintext file in its data directory, and `Storage.SetEncryption` returns `error` so
that a failed rewrite of that file reaches the caller. It also fixes a lock-order deadlock in
`lsm.LSMStorage.GetStats`. No REST, GraphQL, CLI or snapshot-format change; `rules.json` gains a
version 2 that only an encrypted store writes. Within the 1.x promise in
`docs/STABILITY_POLICY.md`, which does not cover the Go packages.

### Security
- **An encrypted store seals `rules.json`.** The uniqueness-rule registry was written in plaintext,
  so rule names, labels and property keys were readable on disk and in a backup. An encrypted
  store now writes version 2, `{"version":2,"sealed":"<base64>"}`, the version 1 document sealed
  under the store's engine; an unencrypted store still writes version 1 byte for byte. A version 1
  file is sealed only by an open that proves the key by decrypting a snapshot, a WAL entry or a
  version 2 file, so a wrong key cannot seal it. A binary that includes ADR 0001 but not this
  change refuses version 2 rather than opening with no rules (#721).

### Changed
- **`Storage.SetEncryption` returns `error`.** It now rewrites `rules.json` under the new engine
  (version 1 for a nil engine) before it swaps the engine, and returns the write error with nothing
  changed. Library code that implements `Storage` must add the return value; a caller that ignores
  it still compiles. Go packages are outside `docs/STABILITY_POLICY.md` (#721).

### Fixed
- **`lsm.LSMStorage.GetStats` no longer deadlocks against a flush.** It took `lsm.stats.mu` and
  then `lsm.mu`, while `flush` and `compact` take them in the opposite order, so a `GetStats`
  that ran during a flush could block both for ever. Only callers of the public `GetStats` (and
  `PrintStats`) could reach it; the server does not call it (#726).

## [1.11.1] - 2026-11-07

A patch release. `DeleteAllNodes` now leaves a store that is the same as an empty one: it used to
keep the node and edge counts, the per-tenant ID sets and every vector, so `GetStatistics`
reported the deleted graph and `VectorSearch` returned the IDs of deleted nodes. Two write-path
changes cut memory on a large bulk create into a store with no WAL: a consumer measured peak RSS
on one 882k-node, 889k-edge batch fall from 2,569 MB on v1.11.0 to 1,713 MB on this tag (-33%,
one run each; two runs of the base differed by 35 MB). On a corpus of small files peak RSS did
not move beyond noise; only the GC cycle count fell. No API changes; within the 1.x promise in
`docs/STABILITY_POLICY.md`.

### Fixed
- **`DeleteAllNodes` resets the counters, the tenant ID sets and the vector index.** After a
  clear, `GetStatistics` reported the deleted graph's counts, a repopulate added to them, and
  `VectorSearch` returned deleted node IDs. Each vector index keeps its definition and loses its
  vectors, so a reload finds its indexes still there and searchable; the definition also
  survives a restart. Property index definitions are still dropped, as before (#714).

### Changed
- **A store with no WAL sink no longer encodes a WAL record.** `writeToWALWithError` and
  `enqueueWAL` marshalled and sealed every record, then dropped it. On an `Ephemeral` store that
  was 0.66 GB of garbage on one 882k-node bulk create. The only payload `json.Marshal` refuses is
  a non-finite edge weight, which `validateEdgeWeight` already refuses ahead of the WAL, so no
  error is hidden (#715).
- **`CreateNodesWithTenant` and `CreateEdgesWithTenant` clone an entity only when an observer
  needs it.** The bulk creates return IDs, but cloned every entity, and the node batch held the
  clones until its notify loop: 0.56 GB on the same batch. Nodes are now cloned under the lock
  only when an observer is registered, and edges, which have no observers, are not cloned. An
  observer registered between a batch's unlock and its notify loop no longer receives that
  batch; observers are registered at startup (#716).

## [1.11.0] - 2026-11-06

This release adds `StorageConfig.Ephemeral`, for a scratch store that nothing reopens: no WAL,
no snapshot at `Close`, and an open that refuses any directory that is not empty. It also stops
the uniqueness-rule registry from accepting a second rule on a key another rule covers, and makes
`POST /admin/uniqueness-rules` answer 500, not 400, when the registry cannot write. The second
rule used to be accepted and then made every later create on its label fail, so the refusal moves
the error to the call that caused it. Within the 1.x promise in `docs/STABILITY_POLICY.md`.

### Added
- **`StorageConfig.Ephemeral`, for a scratch store that nothing reopens.** It opens no WAL,
  `Close` writes no snapshot but still releases every resource, and `Snapshot` refuses with
  `ErrEphemeralStore`. A consumer measured the snapshot inside `Close` raising RSS from 827 MiB
  to 1707 MiB after its work had finished, and the default per-write fsync costing about 18
  minutes for one 80k-node load on an ext4 SSD. The open refuses unless the data directory is
  absent or empty apart from `LOCK`, so the flag cannot be pointed at a durable store. Default
  false: existing configs are unchanged (#712).

### Changed
- **`RegisterUniquenessRule` refuses a second rule on a key another rule already covers**, with
  `ErrUniquenessRuleKeyTaken`; `POST /admin/uniqueness-rules` answers 409. The second rule
  protected nothing and made every create on the label fail with `ErrMultipleUniquenessRules`.
  Re-registering the same rule is still an upsert, and a `rules.json` that already holds such a
  pair still loads, so a store never fails to open over it. ADR 0001 records the amendment (#703).

### Fixed
- **`POST /admin/uniqueness-rules` answers 500, not 400, when the registry cannot write
  `rules.json`**, and the body no longer carries the storage error, which named the data
  directory. Only the caller's faults stay 4xx: a malformed rule and the rule cap (400, now
  `ErrInvalidUniquenessRule` and `ErrUniquenessRuleLimit`) and a held key (409). Any other error
  is logged and answered with a generic 500 (#706).

## [1.10.0] - 2026-10-22

This release locks a data directory against a second open, closes the last node write paths that
skipped the uniqueness rules (the storage `Batch` and `Transaction`), and adds `-host` to
`graphdb-server`. Three changes refuse what used to pass silently: a second open of a held
directory (two stores on one directory lost acknowledged writes), a `Batch` or `Transaction` write
of a key another node holds, and a `StreamNodes` read of a damaged record. Each replaced a silent
wrong result, as in v1.8.0 and v1.9.0. Within the 1.x promise in `docs/STABILITY_POLICY.md`.

### Added
- **`graphdb-server -host` binds one address** (`GRAPHDB_HOST` when the flag is unset;
  `Server.SetHost` in `pkg/api`). The default stays every interface. `-host 127.0.0.1` keeps the
  server off the network; on macOS it also stops a wildcard bind sharing a port with a program
  already listening on `127.0.0.1`, so a loopback client cannot reach the other program. Not `HOST`:
  zsh sets that to the machine name (#701, asked by Ulysses).
- **`vfs.Locker`**, an optional filesystem capability beside `vfs.Mapper`, and `vfs.LockFile`
  (#695).

### Fixed
- **`StreamingQuery.StreamNodes` streams every live node, and stops on a damaged record.** It
  scanned IDs `1..NodeCount`, so after a delete the nodes above the live count were missing; it
  now enumerates the live IDs, in ascending order. It also skipped every read error, so a record
  that did not decode gave a short result with no error; the stream now ends with that error
  (`ErrRecordUnreadable`). `ResultStream.Next` reports a normal end as `(nil, nil)`; it could
  return `context.Canceled` instead, so a caller could not tell an end from a failure (#697).
- **A `Transaction` update no longer conflicts with its own node** when two uniqueness rules cover
  the same label and property. The commit was refused although `PatchNode` accepted the same
  write, and a real conflict named the node being written instead of the other holder (#698).
- **Two stores can no longer open one data directory.** Each appended to the same WAL and wrote
  the snapshot on Close, so the second Close replaced the first's snapshot and its WAL truncate
  emptied the log: acknowledged writes were lost with no error. `NewGraphStorageWithConfig` now
  takes `flock(LOCK_EX|LOCK_NB)` on `<DataDir>/LOCK` and holds it until Close; a second open, from
  another process or the same one, fails with `*DataDirLockedError` (`errors.Is` `ErrDataDirLocked`)
  naming the directory. The kernel drops the lock when the holder dies, so a crashed process never
  leaves the directory locked. An embedder that opened one directory twice now gets this error. The
  lock is unix-only; the file `LOCK` stays in the data directory and is not part of a backup
  (#694 design, #695).

### Changed
- **The storage `Batch` and `Transaction.Commit` enforce the uniqueness rules** (ADR 0001), the
  last node write paths that did not. An embedded caller used to store a duplicate of a registered
  key with no error; it now gets the error a direct create or update gives (`*UniqueConstraintError`,
  `ErrUniquenessRulePropertyMissing`, `*RequiredRuleMissingError`, `ErrMultipleUniquenessRules`).
  A `Batch` checks each operation in order and keeps the operations before a refusal, as it does
  for every error. A `Transaction` checks the state the whole commit leaves, so a refused commit
  applies nothing and a swap of two keys commits (#692).

## [1.9.0] - 2026-10-21

This release adds a node upsert and closes every REST, GraphQL and Cypher path that skipped the
uniqueness rules (ADR 0001). `POST /nodes?on_conflict=merge`, the Go client `Nodes.Upsert` and the
storage `UpsertNodeForTenant` create a node or merge into the node that holds its key, and
concurrent calls for one key make one node. The batch create, Cypher `CREATE`, `MERGE` and `SET`,
and `PUT /nodes/{id}` used to store a duplicate key without an error; they now refuse it. A client
that relied on those duplicates gets a `409` or a batch item error instead. A registered rule
promised that key was unique, so a stored duplicate was a defect, as in v1.8.0's aggregate refusals.
The storage `Batch` and `Transaction.Commit` still skip the registry
(`v1.4-tx-batch-uniqueness-rules`). Within the 1.x promise in `docs/STABILITY_POLICY.md`.

### Added
- **Storage `UpsertNodeForTenant` and `UpsertNodeWithUniquenessRulesForTenant`** find the node that
  holds a registered key and merge the given properties into it, or create the node, in one hold of
  the store lock. A key with no registered rule, more than one holder, or a label the stored node
  lacks is a typed error. A merge that changes nothing writes nothing (#677).
- **`POST /nodes?on_conflict=merge` and `POST /nodes/batch?on_conflict=merge` upsert a node.** The key is the uniqueness rule registered for the labels. The call creates the node (201) or merges the request properties into the node that holds the key (200). The body carries `created`, and the batch response adds `matched`. Concurrent calls for one key make one node. A missing rule is a 400. More than one node holding the key, or a label the stored node lacks, is a 409. Without the parameter, both routes behave as before. Any value other than `error` or `merge` is a 400 (#683, consumer contracts CC27–CC31).
- **The `409` from `POST /nodes` on a uniqueness conflict carries `conflicting_node_id`**, the ID
  of the node that holds the key, beside the unchanged `error`, `message` and `code`. The Go client
  exposes it as `Error.ConflictingNodeID`. A client no longer parses the message or looks the node
  up (#675, consumer contract CC26).
- **Go client `Nodes.Upsert` and `Nodes.BatchUpsert`** over the REST upsert, returning the node and
  a `created` flag; a `409` `*Error` also carries `ConflictingNodeIDs` and `MissingLabels` (#684).

### Changed
- **`POST /nodes/batch` enforces the uniqueness rules** (ADR 0001) as `POST /nodes` and GraphQL
  do. It used to store a duplicate for every item that repeated a registered key and count it as
  created; such an item is now a batch item error, and the other items still apply. No item error
  names a rule (#674).
- **Cypher `CREATE` and `MERGE` enforce the uniqueness rules.** A `/query` write of a registered
  key that another node holds used to succeed (200) and store a duplicate; it now stops the query
  with a `409` whose fixed text names no rule. Writes the same query made before the refusal stay,
  because Cypher writes are not transactional. A `MERGE` whose create loses a race to a concurrent
  `MERGE` matches once more and binds the winner, so two concurrent `MERGE`s of one key make one
  node (#680).
- **A node property update enforces the uniqueness rules.** `PUT /nodes/{id}`, Cypher `SET` and the
  GraphQL update could set a key value another node holds; such an update is now refused and
  writes nothing, and `PUT` answers `409` with `conflicting_node_id` where it used to answer `500`
  (#685). The storage `Batch` and `Transaction.Commit` still skip the registry
  (`v1.4-tx-batch-uniqueness-rules`).
- **A batched WAL with a `FlushInterval` of zero or less, or a negative `BatchSize`, is refused at
  open** with a `*wal.BatchConfigError` naming the field. The zero interval used to panic in the
  WAL's flusher goroutine and kill the process (#670).

### Fixed
- **A streaming query no longer drops buffered nodes or panics on `Close`.** `ResultStream.Close`
  cancelled the context and closed the channel together, so `Next` could report the cancel while
  nodes were still buffered, and a consumer that closed early could make the producer send on a
  closed channel, a panic no caller could recover (#688).
- **`ClusteringCoefficient` gives the same answer on every call.** It checked each neighbour pair
  in one direction, in map order, so a directed triangle scored 1.0 or 0 at random. A pair now
  connects in either direction, and an edge-read error is returned instead of read as no
  neighbours (#682).
- **`TelemetryReporter.Stop` waits for its report loop**, so no report reaches the server after
  `Stop` returns (#671).
- **A panic while a snapshot holds the store's read lock releases the lock.** It used to leave the
  lock held, so every later write and `Close` waited forever; the mmap path could reach this
  through a damaged record (#672).

## [1.8.0] - 2026-10-21

This release fixes two defects a user could hit with no error. Cypher aggregates now group as
openCypher specifies, where `RETURN n.city, count(n)` used to answer one row per node with
`count = null`. And a panic inside a storage critical section no longer leaves its lock held, which
used to stop every later call that needed the lock, `Close` included, while the server kept
running. Queries that used to return wrong aggregate rows now return the right rows or an error.
Within the 1.x promise in `docs/STABILITY_POLICY.md`.

### Changed
- **Cypher refuses aggregate forms it cannot answer correctly.** An `ORDER BY` expression that is
  neither a result column nor a grouping key, after aggregation, is a parse error; it used to be
  ignored. `sum`, `avg`, `min` and `max` of a node or relationship are an error; they used to give
  0, null or an arbitrary entity. `count` and `collect` of an entity work (#664).
- **An unaliased aggregate written in lower case gets an upper-case column name.** `count(n.age)`
  answers in the column `COUNT(n.age)`. The column used to be `count(n.age)`, and its value was
  always null, because only upper-case aggregate names were recognised (#664).

### Fixed
- **Cypher aggregates group implicitly.** Every non-aggregate `RETURN` item is a grouping key, as
  in openCypher; only the graphdb `GROUP BY` keyword used to group, and it still works. Aggregate
  names are case-insensitive. Grouping keys follow openCypher equivalence: numbers compare as
  numbers, lists and maps element by element, entities by ID, and null is one group. Keys keep
  their type (they used to come back as strings, so `1` and `"1"` were one group) and groups keep
  first-seen order. `count`, `sum` and `collect` over relationships work, where they used to give
  0, and `collect(n)` collects the entity, not the number 1 (#664). Aggregates inside `WITH` are
  not yet computed.
- **A panic under a storage lock no longer hangs the store.** The Cypher executor and `net/http`
  recover panics, so a panic in a critical section that unlocked by hand left the lock held and
  the process running. 37 critical sections in `pkg/storage` now release their lock with `defer`.
  The snapshot read lock in `snapshotWithBoundary` still releases by hand (#665).
- **A transaction update of a node created with nil properties no longer panics.**
  `Transaction.Commit` wrote into a nil property map while holding `gs.mu` and the shard lock
  (#665).
- **A panic in the transaction WAL append no longer hangs `Close`.** It left `txWALBarrier` held,
  so the next snapshot waited on the barrier while holding `gs.mu` (#665).

## [1.7.0] - 2026-10-08

This release finishes the Cypher correctness work v1.6.0 started: patterns in a `MATCH` now join,
a repeated clause is kept or refused instead of silently replacing the first, and `CREATE` and
`MERGE` act once per row, reuse nodes the query already bound and honour relationship direction.
It also deprecates a plain `DELETE` of a node that still has relationships, ahead of a v2.0
refusal. Each change makes a query do what openCypher specifies; queries that used to lose a
clause or write the wrong data now get a parse or execution error. Within the 1.x promise in
`docs/STABILITY_POLICY.md`.

### Deprecated
- **A plain Cypher `DELETE` of a node that still has relationships.** graphdb removes the
  relationships with the node, where openCypher refuses the delete unless the query says
  `DETACH DELETE`. The 1.x behaviour stays, as `docs/STABILITY_POLICY.md` requires, and v2.0 will
  refuse such a delete. A query that relies on it now gets a `query.Notice` with code
  `plain-delete-detach` in `ResultSet.Notices`, and REST `/query` answers with the response header
  `X-Cypher-Deprecation: plain-delete-detach` (absent otherwise); the server logs the tenant. Write
  `DETACH DELETE` to keep the current result in v2.0.

### Added
- **`query.ResultSet.Notices`** and the REST `/query` header `X-Cypher-Deprecation`, for a query
  that used a deprecated form and still succeeded.

### Changed
- **Cypher refuses clauses it cannot keep, where it used to drop one.** The parser kept one slot per
  clause, so a second `MATCH`, `WHERE`, `SET`, `REMOVE`, `DELETE` or `MERGE` silently replaced the
  first. Consecutive `MATCH` clauses now join (their `WHERE` conditions are ANDed), a repeated
  `SET`, `REMOVE` or `DELETE` applies in text order, and repeated `MERGE` clauses run in text order.
  A repeated `CREATE`, `RETURN`, `CALL` or `UNWIND`, a `WHERE` that does not follow `MATCH`, a
  `MATCH` after `OPTIONAL MATCH` or after a write, a `MERGE` after a write, and `DELETE` mixed with
  `DETACH DELETE` now fail to parse, because the fixed plan order would run them wrongly (#657).
- **Cypher `CREATE` refuses what it cannot write as written.** Labels or properties on a variable
  the query already bound, a relationship variable the row already binds, a null endpoint, and a
  relationship without a direction are refused before anything is created (#659).

### Fixed
- **Patterns in one `MATCH`, and several `MATCH` clauses, join.** `MATCH (p:Person), (c:Company)`
  returned rows binding only `p` and rows binding only `c`; every row now binds every pattern. A
  path, relationship or variable-length pattern no longer overwrites a variable an earlier pattern
  bound, and a variable bound to null matches nothing (#657).
- **Cypher `CREATE` acts once per row and reuses bound nodes.** `MATCH (a:P {name:'x'}) CREATE
  (a)-[:R]->(b:Q)` used to create a new unlabeled node and use it as `a`; with two matching rows it
  created one `Q` and one edge; it created even when no row matched; and it never bound the
  relationship variable. Each row now creates its own pattern from its own bindings (#659).
- **Cypher `CREATE` honours relationship direction.** `CREATE (a)<-[:R]-(b)` created `a -> b`,
  which `MATCH` reads the other way, so `MERGE` with `<-` added a new edge on every run (#659).
- **Cypher `MERGE` decides per row.** It used to match with an empty binding, ignoring the row's
  variables, and decide for all rows at once, dropping rows that had no match. Each row now matches
  or creates from its own bindings, in row order; a pattern that uses none of the row's variables is
  decided once, keeping `ON CREATE` for the first row and `ON MATCH` after (#659).

## [1.6.0] - 2026-10-08

This release fixes Cypher writes and reads that answered success while doing something else, two
storage defects that lost or resurrected data in bulk import mode, a snapshot format limit that
lost a record with a very long key or label after the next reopen, and a readiness probe that
reported ready over a poisoned WAL. A property index no longer
changes what a Cypher query returns; `DELETE`, `SET` and `REMOVE` act on relationships instead of
reporting rows affected and changing nothing; and a `BulkImportMode` open refuses a data directory
whose WAL it cannot replay. Each Cypher change makes a query do what openCypher specifies, and none
changes the result of a request that already behaved as specified, so the release stays within the
1.x promise in `docs/STABILITY_POLICY.md`. Queries that relied on a silent no-op now get an error:
an undefined variable in `DELETE`, `SET` or `REMOVE`, and a variable-length relationship in any of
them.

### Added
- **`storage.PropertyIndexType(key)`** reports the value type of the property index on a key and
  whether one exists (#641).
- **`GraphStorage.Health()`** returns `ErrStorageClosed` for a closed store and an error wrapping
  `wal.ErrWALPoisoned` for a poisoned WAL, the two conditions that last until restart (#647).

### Changed
- **Writes refuse a record the mmap snapshot cannot store.** A property key, label, tenant ID or
  edge type longer than 65,535 bytes, more than 65,535 properties or labels, or a label or edge
  type that with its tenant ID exceeds the 65,535-byte membership key, now fails with
  `ErrRecordTooWide`, in either snapshot mode and on every create and update path. Such a record
  used to be accepted and then lost (#650).
- **Cypher `DELETE`, `SET` and `REMOVE` refuse what they cannot write.** A variable the query does
  not define, a variable-length relationship, or any other value that is not a node or a
  relationship now fails the query. Each used to be skipped while the query still reported its rows
  as affected. A `null` from `OPTIONAL MATCH` stays a no-op, as openCypher specifies (#644, #646).
- **A `BulkImportMode` open refuses a WAL it cannot replay.** Bulk mode opens no WAL, so it cannot
  replay one. When a WAL file holds entries past the snapshot boundary, the open now fails with
  `ErrBulkImportUnreplayedWAL`, naming the file and both LSNs; when the WAL is behind the snapshot,
  it fails with `ErrWALBehindSnapshot`, as a normal open does. Open the directory once without bulk
  mode and close it, then reopen in bulk mode (#645).

### Fixed
- **A record too wide for the mmap snapshot is no longer lost.** The snapshot wrote its lengths
  and counts as `uint16` and wrapped a larger value with no error, so the record did not decode
  after the next reopen. The snapshot writer now refuses it, keeping the WAL, as well as every
  write path (#650).
- **Decoding a damaged value no longer panics.** `Value.AsInt`, `AsFloat`, `AsBool` and
  `AsTimestamp` indexed past a short `Data` slice and now return an error for any width other
  than the one their encoder writes; `AsStringArray` no longer sizes an allocation of up to
  64 GiB from four untrusted bytes (#649).
- **`/health/ready` reports a closed store or a poisoned WAL.** Its storage check called
  `GetStatistics` and returned success, so a server whose WAL a failed `fsync` had poisoned kept
  reporting ready while every write reached memory and not the disk. The check now calls the new
  `GraphStorage.Health()` and answers 503 for either condition. A single failed append that did not
  poison the WAL leaves the server ready (#647).
- **A property index no longer changes Cypher results.** With an index on a property, a `MATCH`
  with a relationship, a second pattern or an inline property map, filtered by an equality on that
  property, dropped everything but the first node: `MATCH (a:P)-[:R]->(b:Q) WHERE a.pid = 1`
  returned `b = null`, including for a node with no such edge. A `WHERE` value of a type other than
  the index's failed with an error. The index is now used only for a single-node pattern whose value
  has the index's type (#641).
- **Cypher `DELETE r` deletes the relationship.** It used to answer `affected=1` and leave the edge
  in storage. `DELETE r, a` and a `DELETE` of a node bound in several rows no longer fail with
  "node not found" after the delete has happened (#644).
- **Cypher `SET` and `REMOVE` write relationship properties.** `SET r.w = 5`, `SET r.w = null` and
  `REMOVE r.w` used to answer `affected=1` and change nothing (#646).
- **Patching a node or edge created with nil properties no longer panics.** `PatchNodeForTenant`
  and `PatchEdgeForTenant` (#646), and the `UpsertEdge` update branch and `Batch.UpdateNode`
  (#650), wrote into a nil map ("assignment to entry in nil map"). The node and batch paths did so
  while holding a lock, so a recovered panic left the store hung.
- **Bulk import mode no longer loses or resurrects data.** A bulk open ignored WAL entries from a
  session that never closed, handed their node IDs out again, and published a snapshot without
  them, with no error and a clean `CheckInvariants`. A bulk `Close` also recorded WAL boundary 0,
  so the next normal open re-applied entries the snapshot already covered, bringing back a node the
  bulk session had deleted (#645).

## [1.5.0] - 2026-10-07

This release ships the roadmap's v1.4 milestone work: GraphQL index paging, first-party SDK
parity, and the WAL durability arc (write errors reach the caller, the snapshot records its WAL
boundary, a failed `fsync` poisons the WAL, a backend switch or a WAL behind its snapshot refuses
the open, and a removed property survives a crash). It also fixes Cypher's conversion of `null`,
lists and maps, and registers Ulysses as a consumer (CC17–CC25). Server changes stay within the
1.x promise in `docs/STABILITY_POLICY.md`: the PUT `null` removal is opt-in through the
`application/merge-patch+json` media type, and a write whose WAL append failed now answers 202
(applied, not durable) where it answered a 500 that was false, because the write had been
applied. The TypeScript client is versioned separately and is v2.0.0, with breaking changes
listed below.

### Added
- **The Python client surfaces a 202 applied-not-durable write.** `clients/python` adds the
  exported `NotDurable` and `DeleteResult` types. Node create and update, edge create and
  update, and vector index create now resolve normally on a 202 and carry a typed
  `not_durable` report holding the server's `applied`, `durable`, `retry`, `error` and
  `message` fields, plus the entity id where the server sends one. Detection is by the 202
  status alone, never by the body text. A caller that ignores the report keeps the behaviour
  it had before. A caller that reads it must not retry: the server applied the write once
  already, and POST is not idempotent. The async client carries the same report.
- **The Go client surfaces a 202 applied-not-durable write.** `clients/go` adds `ErrNotDurable`
  and `NotDurableError`. Every write that can receive a 202 Accepted — `Nodes.Create/Update/
  Delete`, `Edges.Create/Update/Delete`, and `Search.CreateIndex/DeleteIndex` — now returns its
  normal result alongside this error when the server applied the write but its WAL append
  failed. A caller that ignores the error keeps the pre-202 behaviour.
- **The TypeScript client surfaces a 202 applied-not-durable write.**
  `workers/graphdb-client` adds the exported types `NotDurable` and `DeleteResult`. Every
  write that can receive a 202 Accepted resolves normally and carries a typed `notDurable`
  report holding the server's `applied`, `durable`, `retry`, `error` and `message` fields
  plus the entity id. Detection is by status alone. A TypeScript Promise cannot return a
  value and an ignorable error together, as Go does, so the report rides the resolved value
  instead. This keeps the Go contract's property that a caller who ignores the signal sees
  the pre-202 behaviour, and it avoids a rejection that a normal catch block would answer by
  retrying a POST the server had already applied.
- **GraphQL list fields accept an `after: ID` cursor and page at the index level.** Each per-label
  plural field and `edges` takes an `after` argument that holds the `id` of the last item the
  caller received, the same contract as the REST `X-Next-Cursor` header, and a page shorter than
  `limit` is the last page. A query with none of `offset`, `orderBy` and `where` now makes one
  call to a storage page method and clones only the page, where the resolvers cloned the full
  tenant set on each page and cut it at the offset. A `where` filter with `after` materialises the
  set as `offset` does and finds the cursor with a binary search. `after` refuses `orderBy`, a
  non-zero `offset` and a cursor that is not an ID with an error, and never falls back to the
  offset path. `offset` keeps its meaning. A page that meets a damaged record refuses, because a
  GraphQL field cannot hold a partial list together with an error; the schema has no equivalent of
  the REST `X-Enumeration-Incomplete` header yet (ADR 0003). The legacy schemas in
  `edges_schema.go` and `filtering_schema.go` are not installed in production and stay
  offset-only.
- **The Python client adds `edges.list()` and its async twin.** `clients/python` pages `GET
  /edges` with `limit`, `cursor` and an `edge_type` keyword, follows `X-Next-Cursor`, and stops on
  an absent or non-advancing cursor, as `nodes.list()` does. The `graphql()` docstring and the
  README now show the `after` argument. The package version moves from 0.1.0 to 0.2.0.
- **The Go client adds a `Compliance` facet, `Edges.List` and `Search.DeleteIndex`.**
  `client.Compliance` has `AuditLog` (`GET /v1/compliance/audit-log`), `GetMaskingPolicy` and
  `SetMaskingPolicy`, with 403 and 404 mapped to the existing sentinel errors. `Edges.List` (an
  `iter.Seq2`) and `Edges.ListAll` follow `X-Next-Cursor`, as `Nodes.List` does.
  `Search.DeleteIndex` calls `DELETE /vector-indexes/{property}`. The `Client.GraphQL` doc comment
  now describes the `after` argument.
- **`POST /algorithms` serves tenant-scoped `label_propagation` and `connected_components`, and
  six more consumer contracts (CC17 to CC22) register the Ulysses desktop app.**
  `LabelPropagationForTenant` and `ConnectedComponentsForTenant` in
  `pkg/algorithms/community_tenant.go` run over the tenant view, so the nodes of another tenant
  never join a community. Ties go to the lowest label, so the result is deterministic. The answer
  is `{"communities": [{"id", "nodes", "size"}], "count"}` with lowercase keys, unlike the `scc`
  route, which sends `"ID"` and `"Nodes"` because `Community` has no JSON tags. `max_iterations`
  defaults to 20 and must be from 1 to 1000; a bad value answers 400 and names the parameter.
  There is no `modularity` value, because `CalculateModularity` reads the whole store and not the
  tenant view. CC17 to CC22 pin the `parameters` binding, the `GET /edges` filters, `PUT
  /edges/{id}` keeping unset properties, the batch endpoint shapes, the two community routes, and
  the `/traverse` truncation header. `scripts/contract-guard.sh` now fails on a registry row that
  has a CC id and no `Test` name in its guards column; before, a misplaced `\|` moved a test name
  into the wrong column and the guard still printed "all pinned".

### Changed
- **A `PUT /nodes/{id}` or `PUT /edges/{id}` sent as `Content-Type: application/merge-patch+json`
  applies JSON Merge Patch (RFC 7396) to the `properties` object: a `null` as the value of a key
  directly inside `properties` removes that property.** The body keeps its `properties` wrapper;
  the patch is not applied to the whole body. Before, no REST
  request could remove a property, and edges had no removal path at all. The rule is opt-in by
  media type: plain `application/json` still stores a `null` as a value, exactly as v1.4.0 did,
  because `docs/STABILITY_POLICY.md` makes a new result for an unchanged request a breaking
  change. Consumer contracts CC23 (merge-patch removes), CC24 (`POST` stores `null`) and CC25
  (plain-JSON `PUT` stores `null`) pin the three rules. The set and the removal land as one
  write with one WAL record, so a crash cannot apply half of a PUT. A `null` nested deeper, inside
  a property's object or array value, stays part of that value. Library callers get `PatchNodeForTenant` and
  `PatchEdgeForTenant`; `UpdateNode` and `RemoveNodeProperties` are now thin wrappers over the
  same path. A node update refused for a bad vector (a wrong dimension, say) now changes
  nothing; before, the vector check ran after the in-memory change, so a refused update kept its
  other properties in memory with no WAL record behind them. GraphQL updates do not follow the
  merge-patch rule and still store a `null` value.
- **The Python client's deletes return `DeleteResult`, not `None`.** Node, edge and vector
  index deletes return an object so a delete can carry its own `not_durable` report. It is
  empty on the ordinary 204. This breaks code that asserts `delete(...) is None`.
- **The TypeScript client's deletes resolve with `DeleteResult`, not `void`.**
  `deleteNode`, `deleteEdge` and `deleteVectorIndex` in `workers/graphdb-client` resolve with
  an object so a delete can carry its own `notDurable` report; it is empty on the ordinary
  204. A caller written against `void` ignores the value and is unaffected. The client's
  README also claimed the client retries every 5xx; it has retried idempotent methods only
  since M-11, and the document is now corrected.
- **A WAL sync failure now poisons the WAL.** After `fsync` fails, every later append on that
  WAL is refused with `wal.ErrWALPoisoned` (wrapping the original sync error) until the process
  restarts, on all three backends. A failed `fsync` leaves the on-disk state of the flushed
  bytes unknown, so a retry after it is not safe. `Snapshot()` now also truncates an already
  poisoned WAL after it writes the snapshot, the way `Close` does, so the recorded WAL boundary
  LSN can no longer run ahead of a WAL file that a crash leaves short. Before this change such a
  store refused its next open with `ErrWALBehindSnapshot`. Storage keeps its existing contract:
  the refused write is already applied in memory, surfaces as `ErrWALWriteFailed`, and the REST
  API still answers 202.
- **The Go client no longer retries a POST or a PATCH on a 5xx (M-11 parity).** `clients/go`'s
  retry policy now checks the method as well as the status: only GET, HEAD, PUT, DELETE, and
  OPTIONS retry on 429 or 5xx, matching the TypeScript and Python clients. A retried POST could
  duplicate a write; a retried PATCH could reapply a partial update.
- **The TypeScript client is v2.0.0, and it breaks callers of 1.x: several methods change their
  contract and two are removed.** `workers/graphdb-client` did not match the server. `updateNode`
  sent PATCH where the route accepts PUT, and sends PUT now. `queryNodes` read a `cursor` field
  from the JSON body; it now returns `{ nodes, cursor }` with the cursor from the `X-Next-Cursor`
  header, and its options narrow to `label`, `limit` and `cursor`. `traverse` built a GraphQL
  query on a field that no resolver defines, and calls `POST /traverse` now. `CreateNodeInput` and
  `CreateEdgeInput` carry the server's field names (`labels`, `from_node_id` and `to_node_id`) in
  place of `type`, `source` and `target`, and IDs are numeric. `getTrustScore` and `findFraudRing`
  queried GraphQL fields that do not exist, and are removed with their example worker and cache
  helpers. The client adds `getEdge`, `updateEdge`, `deleteEdge`, `getAuditLog`,
  `getMaskingPolicy`, `setMaskingPolicy`, and the four vector index methods `listVectorIndexes`,
  `createVectorIndex`, `getVectorIndex` and `deleteVectorIndex`. `healthCheck()` and
  `getMetrics()` were not audited: `GET /metrics` serves Prometheus text, and the JSON metrics
  route is the admin-only `GET /api/metrics`.
- **A write whose WAL append failed now answers 202 applied-not-durable and says not to retry;
  before, REST answered a generic 500 and GraphQL a plain error.** Since the `ErrWALWriteFailed`
  change, a single-operation write can apply in memory and fail to reach the WAL. REST answered
  500 and dropped the entity, and the Go client then retried the 5xx, so a `POST /nodes` could
  create a second node. REST now answers `202 Accepted` with `applied: true`, `durable: false`,
  `retry: false`, a fixed `message` and the entity. For `createNode` and `createEdge` the body is
  a superset of the 201 body, so a client that treats any 2xx as success still assembles the
  entity. The update, delete, `delete-all`, `delete-tenant` and vector index handlers carry the id
  when there is one. GraphQL returns an error whose `extensions` hold `code: WAL_WRITE_FAILED`,
  `applied`, `durable`, `retry` and `id`, and `pkg/graphql/http.go` forwards them. Neither surface
  puts the wrapped disk error in the response; both log it on the server. A caller must not retry
  a 202, because the server applied the write once already.
- **A single-operation write whose WAL append failed now returns `ErrWALWriteFailed` to the
  caller; before, it returned success.** The failure put one line on stderr and the caller saw
  success, although the change was in memory and not in the WAL. The error wraps
  `ErrWALWriteFailed` and the cause. The change stays applied and observers are told. The caller
  also gets the new node or edge with the error, so it has the id. A retry is not safe, because it
  applies the change a second time. The change becomes durable at the next `Snapshot` or `Close`.
  `Transaction.Commit` already had this contract. `writeToWAL`, the fail-soft wrapper, is removed
  and the six index definition sites use `writeToWALWithError`. These paths no longer write to
  stderr. `Snapshot()` and `CompactWAL` are unchanged.
- **`Close` no longer rewrites the snapshot when the session wrote nothing.**
  `Close` wrote the full `snapshot.mmap` on each exit. On the 2.0M-node ICIJ corpus a read-only
  consumer paid 8.3 s and 7.9 GB of peak memory on each exit, and two such consumers that stopped
  together wrote the same bytes at the same time. `Close` now skips the write when four things all
  show nothing: the shard overlay, the tombstone sets, any WAL LSN movement since open, and any
  change in the metadata tail (index definitions, sticky keys, counters, tenant stats; three
  telemetry fields and map-order slices are normalised first). It also needs the snapshot to be on
  disk. The same session now closes in 9 ms with 1.0 GB peak memory, and the file's mtime does not
  move. An explicit `Snapshot` and `CompactWAL` write as before. JSON mode does the same since
  #602: `Close` skips the `snapshot.json` rewrite when the WAL boundary LSN and the encryption
  engine both equal those recorded at the last moment the file matched memory. On the same corpus
  a read-only JSON session paid 25 s and 17.5 GB per exit. A store with no WAL
  (`BulkImportMode`, in-memory) still writes on each `Close`.

### Fixed
- **A Cypher write no longer stores `null`, lists and maps as Go `%v` text.** `SET` and `CREATE`
  converted any value other than a string, an int, a float or a bool with `fmt.Sprintf("%v")`, so
  a `null` became the string `"<nil>"`, a list `"[a b]"` and a map `"map[k:1]"`, with a 200 and
  no error. They now convert through `storage.ValueFromJSON`, the converter REST and GraphQL
  already share, so a bound list or map is stored as REST stores the same JSON; the scalar
  conversions are unchanged (a whole float such as `2.0` stays a float), and a numeric list
  literal in the query text keeps its literal element types (`[1, 2]` is an int array, where the
  same JSON over REST is a float array). **`SET n.x = null` now removes the property**, as Cypher
  specifies and as `PUT` does since CC23; an expression that evaluates to null, such as a missing
  property, removes it too. A `SET` whose value fails to evaluate now refuses the query and
  changes nothing: a missing parameter or a division by zero used to become null silently, and
  with null removing the property that would have deleted data. `CREATE` with a `null` stores a
  JSON null, as `POST` does (CC24). The read side had the matching gap: Cypher returned `null`
  for every stored list, map or byte value, including ones a REST write stored correctly. The
  package's two read converters are now one, and lists and maps read back. Comparing a list or
  a map in `WHERE n.x = $v`, `IN`, or an inline pattern compares by value; `==` on two such
  values had panicked, which the executor reported as a 500, and `IN` had matched a list or a
  string against a number. `MIN` and `MAX` skip lists and maps, and `AVG` divides by the numeric
  values only. An edge timestamp read through Cypher now returns Unix seconds, as a node
  timestamp always has; it returned `null`. Values already stored as `"<nil>"` or `"[a b]"` stay
  strings: this fix does not rewrite stored data.
- **A property removed after the last snapshot no longer comes back after a crash.**
  `RemoveNodeProperties` (Cypher `REMOVE n.prop`) logged `OpUpdateNode` carrying the properties
  that remained, and replay merges an `OpUpdateNode` into the snapshot copy of the node, so the
  removed key reappeared on recovery with no error, in both the JSON and the mmap snapshot modes.
  A removed vector-indexed property also became searchable again, because the index is rebuilt
  from the recovered nodes. The record now carries the removed keys in a new `Removed` field and
  replay deletes them, property-index entries included. The field is additive and `omitempty`,
  so an update with no removal encodes byte for byte as before. **Downgrade limit:** a binary
  from before this fix ignores `Removed`, so a removal still in the WAL when you downgrade comes
  back on that binary's next open, as it did before the fix. Close cleanly before a downgrade so
  the snapshot carries the removal.
- **A WAL backend switch no longer drops acknowledged writes in silence.** The plain and batched
  backends write `wal.log`; the compressed backend writes `wal_compressed.log`, both under
  `<dataDir>/wal`. Flipping `StorageConfig.EnableCompression` reads a different file rather than
  the previous one, and nothing merges the two. On a first switch the newly selected file does
  not exist, so its recovered LSN is 0 and the `ErrWALBehindSnapshot` guard returned early on
  that zero while the previous backend's file still held writes no snapshot covered. A probe
  confirmed two acknowledged writes lost that way. The open now refuses with the new
  `ErrWALBackendSwitched` when the other backend's file still holds bytes, naming the file, its
  size and the backend selected. A clean `Close` truncates that file to empty, so an ordinary
  switch after a clean shutdown still opens. The refusal is deliberately coarse: it also fires
  on the rare non-empty file whose entries the snapshot already covers, because a needless
  refusal costs one inspection and the opposite mistake costs data. The doc comment and error
  text of `ErrWALBehindSnapshot` claimed to cover a backend switch; they never did, and both are
  corrected.
- **A delete or an index drop no longer comes back after a failed WAL append.** `WAL.Truncate`
  flushed its buffer before it truncated. After an append that did not land, the buffer held the
  tail of that entry and a permanent `bufio` error, so the flush refused the truncate and the WAL
  kept its earlier create entries. The next open replayed them on top of a snapshot that held the
  delete, and a deleted node, a deleted edge, a dropped property index and a dropped vector index
  returned. The plain WAL now resets the buffer instead of flushing it, as the other two backends
  did. The defect was older than the `ErrWALWriteFailed` change and stayed invisible because no
  test asserted a delete after a reopen.
- **A snapshot records the WAL boundary LSN, and replay skips the entries it covers, so a failed
  truncate no longer resurrects deleted data.** `Close` writes the snapshot and then truncates the
  WAL. When the truncate did not land, the next open replayed entries that the snapshot already
  held, and a removed node came back. Each snapshot now records `WALBoundaryLSN`, in
  `snapshot.json` and in the mmap metadata blob, and `replayEntry` skips WAL entries at or below
  it before it decrypts the payload. The field is additive and a missing field reads as 0, which
  skips nothing, so no format version changes. This works only because the WAL LSN is now
  monotonic for the life of the data directory: `Truncate` keeps the counter on every backend, and
  the constructor raises it to the boundary with `RaiseLSNTo` before replay. A binary from before
  this change resets the LSN to 0 on truncate; see the downgrade refusal below.
- **The open refuses with `ErrWALBehindSnapshot` when the WAL's recovered LSN is above 0 and below
  the snapshot boundary.** A binary from before the boundary change resets the LSN on each
  truncate, so it can write one entry at LSN 1 under a snapshot whose boundary is 3, and the newer
  binary would then skip that entry as covered. The refusal names both numbers and the data
  directory, and lists three causes: a previous binary wrote after the snapshot (a downgrade),
  damaged entries in the WAL, or a change of WAL backend through `EnableCompression`. A recovered
  LSN of 0, equal to the boundary or above it opens as before. A torn tail that reads low also
  refuses, by policy, and a refusal removes nothing from disk. The work also repaired two LSN
  counter defects. A failed flush now sets the counter back in `WAL.Append`,
  `WAL.AppendBatchAtomic` and `CompressedWAL.Append`; before, the recorded boundary could run one
  ahead of the durable WAL and the guard would refuse a reopen. `BatchedWAL` subtracted the whole
  batch length after a write failed at entry i, and now restores the pre-batch value. A failed
  sync still does not set the counter back, because the bytes are in the file by then, so the
  recorded boundary can exceed the durable LSN by the number of sync errors and a later open can
  refuse. That cost remains.

## [1.4.0] - 2026-09-08

This release consolidates the work merged since v1.0.0 under the untagged v1.1–v1.3
milestones (mmap by default, Helm and Terraform, the Go client) and the August–September
durability programme (I/O fault injection, crash simulation, nightly fuzzing, invariant
checks in production code). Several entries relate to the EXPERIMENTAL, not-wired
clustering/replication path — see `pkg/cluster/doc.go`. The roadmap milestone named
"v1.4.0 — Finish the API surface" is NOT this release; it ships under a later minor.

### Added
- **Uniqueness-rules registry (ADR 0001, #578).** A deployment can declare a per-tenant
  uniqueness rule `(name, label, propertyKey)` through three admin routes
  (`POST`/`GET /admin/uniqueness-rules`, `DELETE /admin/uniqueness-rules/{name}`), persisted
  in `rules.json` in the data directory with its own version field (no snapshot format
  change). Both the REST and the GraphQL node-create paths enforce from one lookup. A
  required-rule list, `GRAPHDB_REQUIRED_UNIQUENESS_RULES=name=Label[,...]`, empty by default,
  makes the daemon refuse a covered write with `503` until the rule is registered. Backup
  archives carry `rules.json`. See the deployment note under **Changed**.
- **Helm chart and Terraform module (#450).** Single-node StatefulSet+PVC chart under
  `deployments/helm/graphdb` with a `replicaCount>1` fail-guard, non-root uid 10001,
  read-only rootfs, an auto-generated `JWT_SECRET` persisted across upgrades, and a thin
  provider-agnostic Terraform `helm_release` wrapper. The chart's `appVersion` is `1.4.0`.
- **First-party Go client (#458).** `clients/go`, its own module: retry/backoff transport
  with coalesced 401 refresh, token/API-key/login auth, cursor pagination via `iter.Seq2`,
  Traverse/Query/GraphQL/Embeddings helpers, a `Raw` escape hatch, sentinel errors.
- **`CheckInvariants` in production code (#468, #474, #569, #577).** The strongest
  correctness statement graphdb owns is callable from a staging build for both the JSON and
  the mmap representation: membership, adjacency, the vector index, the property indexes,
  the count chains and the sticky label/type keys, each with a teeth test.
- **Durability test regime (#466, #479, #481, #483, #507).** `pkg/vfs` puts every file
  operation of `pkg/storage` and the three WAL flavours behind a driver; `vfstest` injects
  I/O faults, crashes with lost, partial and reordered writes, and out-of-memory on the
  snapshot read path; the 16 fuzz targets run nightly (#467); a coverage floor is enforced
  per package (#469). `docs/internals/design/SQLITE_TESTING_SCORECARD.md` tracks it.
- **OpenTelemetry tracing (#442).** Env-configurable provider, off by default, with an HTTP
  root-span middleware; `docs/OBSERVABILITY.md` carries the SLO/SLI guidance.
- **Opt-in variable-length traversal policy: `Executor.ExecuteWithOptions` and `query.PathOptions`.**
  Two capabilities for consumers that import graphdb as a Go library.
  `PathOptions{Semantics: DistinctNodes}` admits each node at most once per start node, so a
  node reachable by twenty routes produces one row instead of twenty, and cost grows with the
  reachable subgraph (`O(N+E)`) instead of with the number of routes (`O(b^d)`); the
  relationship variable binds the BFS discovery path, which is *a* shortest path in edge count
  (ties are unspecified — do not depend on which one comes back). `PathOptions.Expand` is a Go
  predicate that runs at expansion time, so a rejected node is never queued and its neighbours
  are never read from storage. The two are orthogonal, and `DistinctNodes` refuses `MinHops >= 2`
  with `query.ErrDistinctNodesMinHops` rather than silently dropping rows it cannot find.
  **The zero `PathOptions` is today's behaviour exactly**, on the plain, `PROFILE`, `WITH`-chain
  and `OPTIONAL MATCH` surfaces alike. `ExecuteWithText` has no options parameter and always runs
  the default — a caller who wants the options parses first and gives up the plan cache.
  A wrong `PathSemantics` value is refused with `query.ErrUnknownPathSemantics`, and both
  refusals happen before the query reads any data, so a start label that matches nothing cannot
  turn a refusal into an empty success. The filter reaches variable-length patterns only —
  a single hop, `[:T*1..1]` included, takes the fixed path.
  No REST or GraphQL surface: a Go closure cannot cross HTTP, and `pkg/api` shares one executor
  across every request.
- Multi-node/replication groundwork: node listing on replicas (`/nodes` GET), datacenter-link parsing in ZMQ/NNG primaries, snapshot-transfer handling, and primary-mode transition with `PromotionCallback` for HA failover
- Generic OIDC authentication support for enterprise identity providers
- Modularity calculation for community detection (ConnectedComponents, LabelPropagation)
- Query optimizer property-index usage for WHERE equality conditions (O(n) → O(1))
- EdgeDeletionRate from temporal edge tombstones (valid_to timestamps)
- Automatic version detection from Go module build info in the licensing client
- Plugin config loading from environment variables (`PLUGIN_<NAME>_<KEY>=<VALUE>`)
- License key checksum validation (SHA256-based, backward compatible)

### Security
- Closed four reachable `govulncheck` dependency advisories: `github.com/jackc/pgx/v5` v5.7.6 → v5.9.2 (GO-2026-5004, SQL injection via placeholder confusion), `go.opentelemetry.io/otel` v1.43.0 → v1.44.0 (GO-2026-5158, unbounded baggage-header parsing), `google.golang.org/grpc` v1.80.0 → v1.82.1 (GO-2026-6061, xDS RBAC and HTTP/2 transport issues, indirect via the OTLP gRPC exporter), and `golang.org/x/text` v0.35.0 → v0.39.0 (GO-2026-5970, infinite loop on invalid input, indirect).

### Changed
- **The `:Claim`/`for_task` uniqueness rule is no longer hardcoded (#578).** graphdb ships no
  coord vocabulary; graphdb-coord declares the rule. **Deployment note for the coord
  daemon**: with an empty required-rule list, this build accepts duplicate claims silently.
  Start the daemon with `GRAPHDB_REQUIRED_UNIQUENESS_RULES=claim_for_task=Claim` and register
  the rule in the bootstrap before it takes this release.
- **List and page reads report an unreadable record instead of skipping it (#531, ADR 0003).**
  On the Go library surface, which the stability policy does not version, the seven
  enumeration methods of `pkg/storage` gained an error return.
- **mmap-backed lazy reopen is now the DEFAULT snapshot mode** (v1.2). Reopen after a
  restart is near-instant (~6 ms at ~1M nodes vs ~8 s for the JSON path), byte-identical
  (property-based JSON↔mmap oracle). Backward-compatible: existing `snapshot.json` stores
  load via the JSON path and migrate to `snapshot.mmap` on their next snapshot; encrypted
  and disk-backed-edge stores transparently keep using JSON. Opt out with
  `GRAPHDB_STORAGE_MODE=json` (server) or `StorageConfig.UseMmapSnapshot=false` (library).
  Backup archives are mode-specific — restore under the mode matching the archive.

### Performance
- Zero-allocation `Contains()` for compressed edge lists (sequential scan with early termination)

### Fixed
- **A snapshot on a reopened mmap store hid a node's base edges from adjacency reads (#575).**
  The default configuration turns on both mmap snapshots and edge compression. A
  `Snapshot()` or `CompactWAL()` on a store reopened from `snapshot.mmap` compressed the
  post-open overlay and the read path then returned the compressed entry without the mmap
  base, so a node written since open lost its older edges from every adjacency read until
  the next reopen. The disk stayed correct; `CheckInvariants` reported the drift. An
  mmap-backed store no longer compresses its overlay, and `CompressEdgeLists` refuses on
  such a store instead of silently doing nothing.
- A `MERGE` whose match half stopped at an engine limit reported a complete answer.
  `MergeStep.Execute` built its sub-context as a struct literal and discarded
  `matchCtx.truncation`, so `ErrTraversalTruncated` from the match pattern never reached the
  caller. Nested steps now derive their context through `ExecutionContext.subContext`, which
  carries the traversal policy and lets the truncation signal back out.
- A cancelled variable-length traversal, a `PROFILE` query, and the first
  segment of a `WITH` chain each reported a complete answer that was not
  true. `traverseVariablePath` checked for cancellation but always returned
  a nil error; it now returns the wrapped context error from
  `ctx.CheckCancellation()` (`context.Canceled` or
  `context.DeadlineExceeded`) beside its partial results.
  `executeWithProfiling` never read the execution context's recorded
  truncation, so a `PROFILE` query that hit the depth cap reported success;
  it now returns that truncation, wrapping `ErrTraversalTruncated`, beside
  the profiled results. `executeWithChain` discarded the first segment's
  execution context — and the truncation recorded on it — before running
  the next segment; it now joins that truncation with the next segment's
  own error via `errors.Join`, so a `WITH` chain whose first segment
  truncated now returns `ErrTraversalTruncated` beside the final rows.
  **Behaviour change**: a `PROFILE` query and a `WITH` chain that used to
  return a nil error alongside a truncated answer can now return
  `ErrTraversalTruncated` beside the same rows. A caller whose query is
  cancelled mid-traversal now sees the cancellation error surface from the
  traversal Step itself, rather than only from the executor's next
  step-boundary check.
- An inline relationship property filter (`[r:KNOWS {since: 2020}]`) in a
  `MATCH` pattern now filters edges by that property, instead of matching
  every edge of the given type regardless of the property. The fix also
  covers a pattern with properties and no type (`[{since: 2020}]`), and the
  variable-length traversal path (`[:KNOWS*1..2 {since: 2020}]`).
  **Behaviour change**: this is visible through the REST API's raw-Cypher
  endpoints. A query with an inline relationship property filter now
  returns fewer rows than before, because the filter now works.
- A bare-star variable-length relationship pattern (`[:TYPE*]`, with no hop
  count) now traverses one or more hops, matching Cypher semantics, instead
  of silently traversing exactly one hop. `*1..N`, `*N..M`, and `*N..` forms
  were already correct; only the bare star was wrong.
  **Behaviour change**: this is visible through the REST API's raw-Cypher
  endpoints (`docs/STABILITY_POLICY.md`). A query using `[:TYPE*]` now
  returns up to `MaxAllowedTraversalDepth` hops of results instead of one,
  and, since the unbounded-traversal-honesty fix, can return a non-nil error
  wrapping `ErrTraversalTruncated` alongside its results if it reaches that
  cap — an endpoint that never returned an error for this pattern before can
  now return one.
- `POST /query` no longer answers `500` and discards the rows when a
  traversal stops at the engine's depth or result cap. `ErrTraversalTruncated`
  travels beside the results, never instead of them, and the handler treated
  every non-nil execution error as a failure — so a query that legitimately
  hit `MaxAllowedTraversalDepth` lost both the rows it had already found and
  the reason. The endpoint now answers `200` with those rows and sets
  `X-Traversal-Truncated: true`.
  **Behaviour change** (`docs/STABILITY_POLICY.md` covers the REST API): this
  changes the status code from `500` to `200` for a query that stops at an
  engine traversal limit. A caller that treated that `500` as a hard failure
  must now check the new header instead.
- A single-record read no longer reports a damaged record as a missing node.
  A record that exists on disk but fails to decode (bit rot, a partial write, a
  truncated copy) previously read as `ErrNodeNotFound`, because the mmap
  snapshot's CRC covers the header, the directories and the metadata blob, not
  record bodies. `GetNode`, `GetNodeForTenant`, `GetEdge`, `GetEdgeForTenant`,
  the verify path behind edge creation (`verifyNodeExistsForTenant`), and
  `CheckInvariants` now return or report `ErrRecordUnreadable` instead.
  **Behaviour change**: a deployment already serving a damaged snapshot will
  see these reads start failing where they previously returned a silent "not
  found". Multi-record reads (list and page endpoints), the delete cascade,
  and the batch executor are unaffected and still skip an unreadable record;
  that is a follow-up change.
- Goroutine leaks in OIDC StateStore and server metrics subsystems
- Memory leak in JWKS client key cache (unbounded growth on key rotation)
- Goroutine leaks in crash-simulation tests (LSM worker cleanup)
- `go vet` errors in benchmark and example code

## [1.0.0] - 2026-06-23

**General Availability.** GraphDB 1.0 is a production-hardened, **single-node**
graph database. As of this release the REST/GraphQL APIs and the on-disk
snapshot/WAL/backup formats are covered by a written compatibility promise — see
[`docs/STABILITY_POLICY.md`](docs/STABILITY_POLICY.md). Breaking changes to a
covered surface now require a major version bump.

This GA consolidates the production-hardening (0.7.0) and operability (0.8.0)
work shipped since 0.6.0; it adds no new engine features beyond the stability
commitment itself.

### Added
- Written API & on-disk format **stability policy** ([`docs/STABILITY_POLICY.md`](docs/STABILITY_POLICY.md)), effective at 1.0. (#434)
- **Getting Started** onboarding guide ([`docs/GETTING_STARTED.md`](docs/GETTING_STARTED.md)). (#435)
- GPG-signed releases with a published signing key (`KEYS`, keys.openpgp.org). (#430–#432)

### Changed
- Declared **single-node** scope for 1.0; clustering (`pkg/cluster`) remains EXPERIMENTAL and not wired in.
- Backfilled the CHANGELOG (0.4.0–0.8.0) and corrected README quickstart accuracy (`JWT_SECRET` is required). (#433, #435)

## [0.8.0] - 2026-06-22

**Operability — hot backup, verifiable restore, signed releases.** ROADMAP
blocker **B4**. (B5a — the versioned JSON snapshot envelope — was already shipped
in 0.5.0 as M-14.)

### Added
- `POST /admin/backup` (admin-only) streams a snapshot-consistent `.tar.gz` (snapshot + `wal/` + `auth/` + `lsa/` (+ `edgestore/`) + manifest) without stopping the server. (#429)
- Per-file backup integrity: a versioned manifest envelope recording `manifest_version` + `{path, size_bytes, sha256}` per file, emitted as a trailer so each hash describes exactly the archived bytes. (#429)
- `pkg/backup` leaf package + `graphdb-admin backup verify <archive>` (offline integrity check) and `graphdb-admin backup restore --into <dir> [--dry-run] [--force]` (verifies integrity and snapshot-mode compatibility before extracting; zip-slip guarded). (#429)
- Backup observability metrics: `graphdb_backup_total{result}`, `graphdb_backup_duration_seconds`, `graphdb_backup_size_bytes`. (#429)
- GPG-signed releases: artifacts carry detached `.asc` signatures; the public key is published in `KEYS`, `docs/RELEASE_SIGNING.md`, as a release asset, and on keys.openpgp.org. (#430, #431, #432)
- Admin-UI backups page wired to the real `/admin/backup` endpoint (replaced the previously mocked page) + offline-restore instructions. (#429)

### Fixed
- Release workflow signing repaired: removed a malformed `gpg --quick-add-uid` call that failed the release job even with a valid key, and guarded the signing steps on the key being configured. (#430)
- `pkg/backup` archive reads bounded with `io.CopyN` (gosec G110 — decompression-bomb hardening). (#429)

## [0.7.0] - 2026-06-19

**Production hardening.** ROADMAP blockers B1/B2/B3/B6. Shipped to `main`
(#427/#428); rolled into the v0.8.0 release tag rather than tagged standalone.

### Security
- **B1** — tenant-safe delete: added `DeleteAllNodesForTenant`; `DELETE /nodes` now clears only the caller's tenant via the per-node cascade instead of every tenant's data. (#427)

### Changed
- **B2** — graceful shutdown now drains: `http.Server.Shutdown(ctx)` then `graph.Close()`, stopping the listener and exiting as soon as in-flight requests finish (no more fixed 30s sleep). (#427)
- **B3** — WAL durability default decided by measurement: batched WAL benchmarked ~13× slower than per-write `fsync` on NVMe, so per-write fsync stays the default (batching remains opt-in for slow/networked disks), now documented. (#427)
- **B6** — clustering scoped out of 1.0: `pkg/cluster` marked EXPERIMENTAL / NOT WIRED, single-node stated in README + CAPABILITIES, with an import-guard test preventing `cmd/server`/`pkg/api` from importing it. (#427)
- Defined the path to GA in `docs/ROADMAP_v1.md`. (#426)
- Split oversized source files into focused same-package siblings. (#424)

### Fixed
- `DeleteAllNodes` drops the mmap base so a delete-all is real in memory and across reopen (mmap mode). (#423)
- Dropped Windows from the goreleaser build matrix (mmap uses Unix-only syscalls). (#421)

## [0.6.0] - 2026-06-17

graphdb ask #1 — **cheap reopen of a large persisted store**. A flag-gated,
mmap-backed lazy-reopen storage mode (`GRAPHDB_STORAGE_MODE=mmap` /
`StorageConfig.UseMmapSnapshot`, **off by default**; the JSON path is unchanged)
takes reopen of a ~937k-node / 1.3M-edge store from ~14.4s to near-instant.

### Added
- mmap-backed lazy-reopen storage mode: binary `snapshot.mmap` format (magic `GMNP`, version 4) mapped at open with nodes/edges/indexes served lazily. Reopen ~14.4s → ~7ms; membership-index first-enumeration ~2s → ~11ms; full-graph first enumeration 1.165s → 479ms. Off by default; plaintext-only and in-memory-adjacency-only (encrypted stores and disk-backed edges fall back to the JSON path). (#408–#410, #412–#414)
- Persisted CSR adjacency + per-tenant membership inverted indexes in the mmap format, served via copy-on-read accessors merging the immutable base with the post-open overlay minus tombstones.
- Standing JSON↔mmap public-interface equivalence oracle (`fingerprintTenant`): an mmap-reopened store must enumerate byte-identically to the same store via JSON, across reopen / writes / batch / WAL-replay / second-reopen, with a randomized-fixture parity test. (#417)

### Fixed
- mmap membership writer double-counted a node with duplicate labels (e.g. `["Person","Person"]`) — its ID was written into a label run once per occurrence, while the in-memory index dedups, so `GetNodesByLabelForTenant` returned the node twice in mmap vs once in JSON. Found by the hardened equivalence oracle. (#417)

## [0.5.0] - 2026-06-16

**Security re-audit hardening (Track S).** Closes the 11 High / 16 Medium / 10
Low backlog from the 2026-06-10 security re-audit (#371), across Waves 1–3.

### Security
- Versioned snapshot envelope (`GSNP` magic + version + flags) replacing the `data[0] != '{'` heuristic, plus construction-time encryption (M-14). (#395)
- WAL entry payloads encrypted through the snapshot engine (H-3). (#399)
- WAL checkpoint compaction purges deleted-tenant remanence (M-1) + GDPR Art-17 immediate tenant-erasure control. (#396, #393)
- Token revocation via a per-user generation counter + an admin revoke endpoint (M-7). (#390, #398)
- SHA-256 plugin manifest verification before `plugin.Open` (M-15, OSS side). (#397)
- Tenant-status enforcement + tenant-ID override validation (H-1, M-5); rate limiting on by default (H-5); owner-only at-rest files + WAL record-size cap (H-2, H-4); HNSW/traversal result caps (H-7, H-8); GraphQL depth/body/audit caps (M-3, M-4, M-16); request context honored in heavy algorithms (H-6). (#372–#387)
- Toolchain pinned to go1.26.4 to close stdlib vulnerabilities (H-9). (#374)

### Fixed
- TS/Python SDK hardening: path-segment encoding, cache identity namespace, idempotent-only retries, proxy handling, and keeping plaintext API keys out of representations (M-13, M-11, H-11). (#378–#380)
- CI: migrated actions to Node-24 majors + scoped workflow permissions; retired the tolerated benchmark-comment-step failure. (#368)

## [0.4.1] - 2026-06-05

### Changed
- Renamed the Go module `github.com/dd0wney/cluso-graphdb` → `github.com/dd0wney/graphdb`. (#335)

### Added
- First-party Python SDK (`clients/python`) — milestone M1. (#326, #327)
- `PUT`/`DELETE /edges/{id}` + SDK `edges.update`/`edges.delete`. (#332)

### Fixed
- Reject non-finite edge weights (±Inf/NaN) at the API boundary. (#334)
- Gate property-index `Remove`/`Insert` on type across the update and delete paths (no partial apply). (#321, #324)
- WAL-log vector-index create/drop for crash durability. (#320)

## [0.4.0] - 2026-06-04

**Tenant-isolation and durability hardening.**

### Added
- Durable, index-consistent `Transaction.Commit` built on a new atomic batch-WAL primitive. (#279, #280)

### Security
- Tenant-isolation sweep: gate `/api/metrics` admin-only (#300), scope `/api/v1/tenants/{id}` with `withTenant` (#301), scope GraphQL aggregate-schema discovery to the requesting tenant (#295), and rename tenant-blind helpers to `*AcrossTenants` (#302).

### Fixed
- Maintain per-tenant indexes across the batch/bulk-import and cascade-delete paths; rebuild the vector index and edge adjacency across restart. (#287, #288, #298, #304, #305, #307)
- Consumer-contract regression harness + metamorphic/invariant test suites for storage write paths (Tracks P/Q). (#291, #310, #311, #314)

## [0.3.0] - 2025-02-18

### Added
- GraphQL DoS protection with query complexity validation and rate limiting
- Comprehensive vector search endpoint tests
- Vector search API documentation and OpenAPI spec updates

### Security
- Query complexity limits to prevent resource exhaustion attacks
- Request rate limiting for GraphQL endpoints

## [0.2.0] - 2025-02-17

### Added
- Vector search with HNSW indexes for semantic similarity queries
- GraphQL subscriptions with pub/sub system for real-time updates
- Full-text search with inverted indexes
- DataLoader pattern for N+1 query optimization
- Query depth limiting and result limits for GraphQL
- REST API handlers and middleware
- Graph algorithms: cycle detection and topological sort
- Data import tool with CSV/JSON support
- Storage layer enhancements: compression, batched WAL
- Logical operators (AND/OR/NOT) in GraphQL filtering
- Aggregation queries (count, sum, avg, min, max)
- Sorting/ordering support in GraphQL queries
- Cursor-based pagination
- Edge CRUD operations in GraphQL

### Security
- JWT-based authentication system
- API key authentication for admin endpoints
- Enterprise-grade audit logging
- Storage encryption with CLI management tools
- Comprehensive input validation and sanitization

### Changed
- Migrated replication to NNG/mangos with SRP refactoring
- Split schema.go into modular files for maintainability

### Fixed
- Replace panics with error returns for production safety

## [0.1.0] - 2025-02-10

### Added
- Core graph storage engine with LSM trees
- Node and edge CRUD operations
- Property storage with typed values
- Label and type indexes
- GraphQL API with queries and mutations
- Pagination support for large result sets
- Basic filtering in GraphQL queries
- Write-ahead logging (WAL) for durability
- Crash recovery from WAL replay
- Disk-backed adjacency lists with LRU cache
- Replication support with primary/replica architecture
- Docker support with multi-architecture builds
- GitHub Actions CI/CD pipeline
- Benchmarking workflow for performance testing

### Performance
- 5x memory reduction through optimized data structures
- 100x concurrency improvement
- 650x faster LSM read performance

[Unreleased]: https://github.com/dd0wney/graphdb/compare/v1.16.2...HEAD
[1.16.2]: https://github.com/dd0wney/graphdb/compare/v1.16.1...v1.16.2
[1.16.1]: https://github.com/dd0wney/graphdb/compare/v1.16.0...v1.16.1
[1.16.0]: https://github.com/dd0wney/graphdb/compare/v1.15.0...v1.16.0
[1.15.0]: https://github.com/dd0wney/graphdb/compare/v1.14.0...v1.15.0
[1.14.0]: https://github.com/dd0wney/graphdb/compare/v1.13.1...v1.14.0
[1.13.1]: https://github.com/dd0wney/graphdb/compare/v1.13.0...v1.13.1
[1.13.0]: https://github.com/dd0wney/graphdb/compare/v1.12.0...v1.13.0
[1.12.0]: https://github.com/dd0wney/graphdb/compare/v1.11.1...v1.12.0
[1.11.1]: https://github.com/dd0wney/graphdb/compare/v1.11.0...v1.11.1
[1.11.0]: https://github.com/dd0wney/graphdb/compare/v1.10.0...v1.11.0
[1.10.0]: https://github.com/dd0wney/graphdb/compare/v1.9.0...v1.10.0
[1.9.0]: https://github.com/dd0wney/graphdb/compare/v1.8.0...v1.9.0
[1.8.0]: https://github.com/dd0wney/graphdb/compare/v1.7.0...v1.8.0
[1.7.0]: https://github.com/dd0wney/graphdb/compare/v1.6.0...v1.7.0
[1.6.0]: https://github.com/dd0wney/graphdb/compare/v1.5.0...v1.6.0
[1.5.0]: https://github.com/dd0wney/graphdb/compare/v1.4.0...v1.5.0
[1.4.0]: https://github.com/dd0wney/graphdb/compare/v1.0.0...v1.4.0
[1.0.0]: https://github.com/dd0wney/graphdb/compare/v0.8.0...v1.0.0
[0.8.0]: https://github.com/dd0wney/graphdb/compare/v0.6.0...v0.8.0
[0.7.0]: https://github.com/dd0wney/graphdb/compare/v0.6.0...b6eefef
[0.6.0]: https://github.com/dd0wney/graphdb/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/dd0wney/graphdb/compare/v0.4.1...v0.5.0
[0.4.1]: https://github.com/dd0wney/graphdb/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/dd0wney/graphdb/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/dd0wney/graphdb/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/dd0wney/graphdb/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/dd0wney/graphdb/releases/tag/v0.1.0
