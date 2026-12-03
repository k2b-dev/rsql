---
title: Backups and Scaling
navTitle: Backups and scaling
section: Hosting
order: 100
description: Back up, restore, move, and shard namespace databases safely.
tags: [backup, restore, scaling]
updated: 2026-12-03
---

# Backups and Scaling

The namespace export endpoint produces a consistent SQLite database stream.
The import endpoint accepts a database file for an existing namespace and
validates it before replacement.

## Database backup

```http
GET /v1/namespaces/tenant_01/export
Authorization: Bearer <admin-token>
```

Stream the response directly to durable storage. Do not buffer large exports in
the gateway.

Exports and duplicates use a compact SQLite snapshot (`VACUUM INTO`), which
omits free pages and includes committed WAL changes. After a successful purge,
a new export or duplicate does not contain the destroyed content. Exports
taken before the purge remain independent copies.

## Purge deleted content

Every namespace connection uses `PRAGMA secure_delete = ON`: deleting a row or
replacing a value, including setting it to `NULL`, overwrites its freed B-tree
content with zeros. This is always enabled. Every connection also sets
`journal_size_limit=0`, so rollback journals are truncated after commit,
including `journal_mode=persist`.

If the namespace uses FTS5, enable namespace `fts_secure_delete` when creating
the namespace, before creating its FTS tables. This setting defaults to `false`:
incremental FTS overwrites can substantially increase update and delete costs.
With `true`, rsql sets FTS5 `secure-delete=1` at creation, import, configuration
updates, and writer opening. Other namespaces keep FTS5's default write cost.
The persisted setting removes deleted entries during deletion; purge does not
rebuild indexes. Enabling it later does not erase historical index remnants.
Old page images can remain in the WAL until finalization. External tools
reading indexes written with this setting require SQLite 3.42 or newer.

A namespace with any FTS5 table and `fts_secure_delete=false` returns
`409 fts_purge_disabled`, even for an empty index. Purge cannot confirm FTS
destruction in that configuration. Namespaces without FTS5 need no opt-in.
For new retention databases, set `fts_secure_delete=true` when provisioning.

If an existing FTS table contains index segments when this setting changes from
false to true, rsql records that the table may retain older entries. Purge then
returns `409 fts_residue`, even if the table has no live rows. Disabling and
reenabling the setting, reopening the database, or exporting and importing it
preserves this status. To recover, drop and recreate each affected FTS table
while the setting is enabled, indexing only content that should remain. For a
structured FTS index, delete and recreate the index through the schema API.
A compact export alone does not remove historical FTS entries.

Importing into a namespace with `fts_secure_delete=true` also marks every FTS
table that contains index segments, regardless of the uploaded file's settings.
This includes genuine rsql exports, even those taken after a successful purge.
Recreate those FTS tables after import before expecting purge to return `204`.
Purge also returns `409 fts_residue` if a table's native overwrite setting no
longer matches the namespace protection; recreate the affected table.

After committing all deletions and removing application-owned copies, call:

```http
POST /v1/tenant_01/purge
Authorization: Bearer <server-token>
```

The request has no body. A `204` response confirms that
`wal_checkpoint(TRUNCATE)` has completed and both the WAL and rollback journal
are absent or empty: destroyed content is absent from the active database and
its journals. Purge also drains a PERSIST journal left by an older connection.
Live rows and index entries are preserved. Repeating the request is safe.

Purge shares the namespace writer slot with row and SQL writes. It uses the
namespace `query_timeout` (10 seconds by default), with a 30-second ceiling
including admission. An active reader can pin old WAL frames; `503
database_busy` or `408 sql_timeout` means completion has not been confirmed.
The checkpoint busy-handler waits at most one second or the remaining request
time, whichever is shorter; the connection's original timeout is restored.
Retry with bounded backoff after readers finish. The earlier deletions stay
committed even if purge fails. Purge is allowed on read-only namespaces; their
row-write restriction is restored before the connection is reused.

If the initial FTS5 configuration upgrade encounters `SQLITE_FULL`, the API
returns `507 quota_exceeded`. Check both the namespace page quota and available
disk space before retrying.

Purge requires the server bearer token; tenant gateways must authorize it for
the bound namespace.

Go callers use `db.Purge(ctx)`; TypeScript callers use
`await client.ns("tenant_01").purge()` and check `result.ok`. Keep the
application's purge job pending until the call succeeds. Explicit finalization
lets an application batch a retention sweep without making every write wait
for readers and a WAL truncation.

The guarantee covers content deleted through rsql after this behavior is
enabled, with the FTS opt-in set at table creation for FTS erasure proofs.
It does not erase existing backups, filesystem snapshots, live copies
in other rows or indexes, or residual content already present in an imported
database. Applications must keep external-content FTS indexes synchronized
with their source tables. SQLite file overwrites and WAL truncation do not
control physical storage copies maintained by the filesystem or device.
Deleted rowids can remain as separator keys in interior B-tree pages; avoid
using an `INTEGER PRIMARY KEY` itself as a business value that must be erased.

## Restore

Upload a `.db` file as multipart form data:

```bash
curl -X POST http://rsql:8080/v1/namespaces/tenant_01/import \
  -H 'Authorization: Bearer admin-token' \
  -F 'file=@backup.db'
```

Imports are control-plane operations. Coordinate application writes during a
restore and verify the namespace overview afterward.

If the destination has `fts_secure_delete=true`, recreate imported FTS tables
that contain index segments before finalizing retention deletions. Import
returns success, but purge returns `409 fts_residue` until this is done. Keep
the retained source content available when recreating the indexes. See
[Purge deleted content](#purge-deleted-content).

## CSV movement

CSV import targets one table:

```bash
curl -X POST \
  'http://rsql:8080/v1/namespaces/tenant_01/import?table=contacts' \
  -H 'Authorization: Bearer admin-token' \
  -F 'file=@contacts.csv'
```

CSV export is a data-plane table operation and accepts the row filtering,
selection, ordering, and search grammar:

```http
GET /v1/tenant_01/tables/contacts/export?format=csv&status=eq.active
```

## Process sharding

Assign each namespace to exactly one rsql process and data directory. Route
requests through the orchestrator's placement record. Moving a namespace means
exporting it, importing it into the destination instance, switching routing,
and removing the old copy after verification.

One process can register substantially more namespaces than it keeps open.
`max-open-namespaces` bounds the warm working set; tenant database pools open
on demand and are evicted when the limit or idle timeout is reached. Keep this
limit sized for the instance's memory and file-descriptor budget rather than
setting it to the total fleet size.

Read and write pools initialize independently. A namespace that only receives
reads does not open or retain its writer connection. Namespace files use
deterministic two-level hash directories below `data/namespaces`, avoiding one
directory with an entry for every provisioned database.

The default `namespace-read-connections=1` is tuned for traffic spread across
many namespaces. Increase it only when a small number of namespaces need
parallel reads. More per-namespace connections improve hot-database throughput
but consume more file descriptors and duplicate connection-local SQLite work.

Namespace listing uses cursor pagination. Startup neither lists the registry
nor scans namespace files, so cold fleet size does not determine startup work.
If thousands of namespaces must remain hot simultaneously, split them across
processes and route by placement.

rsql does not provide replication, consensus, distributed transactions, or
automatic failover. Build those properties at the deployment layer or use
durable block storage and a single active process with an external recovery
procedure.

Native package installations store all service data below `/var/lib/rsql`.
Stop `rsql.service` before taking an offline filesystem copy. Online backups
should use the namespace export endpoint instead of copying active SQLite
files.
