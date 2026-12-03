---
title: Namespace API
navTitle: Namespaces
section: API Reference
order: 120
description: Provision, configure, copy, import, export, and delete databases.
tags: [api, namespaces, control-plane]
updated: 2026-12-01
---

# Namespace API

Namespace endpoints are administrative. Do not expose them through a
tenant-facing gateway.

## Create

```http
POST /v1/namespaces
Content-Type: application/json
```

```json
{
  "name": "tenant_01",
  "config": {
    "journal_mode": "wal",
    "synchronous": "full",
    "busy_timeout": 5000,
    "max_db_size": 1073741824,
    "query_timeout": 10000,
    "foreign_keys": true,
    "read_only": false
  }
}
```

Returns `201` with the namespace record. Omitted creation settings default to
WAL with `synchronous=full`, a 5000 ms busy timeout, a 10000 ms query timeout,
foreign keys enabled, no quota, and read-write mode.

`fts_secure_delete` defaults to `false`. Set it to `true` before creating FTS5
tables if deleted index content must be overwritten.
Go exposes `NamespaceConfig.FTSSecureDelete`; TypeScript exposes
`config.fts_secure_delete`. It increases FTS update/delete costs. Purge refuses
namespaces containing FTS5 while the setting is disabled. Enabling it on an
index with existing segments makes purge return `409 fts_residue` until that
FTS table is recreated with the setting enabled. See
[Purge deleted content](/en/hosting/backups-and-scaling#purge-deleted-content).

Namespace names must match `[A-Za-z0-9][A-Za-z0-9_-]{0,63}`.

## List and get

```http
GET /v1/namespaces?limit=100&cursor=tenant_0099
GET /v1/namespaces/tenant_01
```

The list is ordered by namespace name. `limit` defaults to `100` and accepts
values from `1` through `500`. Pass `next_cursor` from one response as `cursor`
to request the next page:

```json
{
  "data": [
    {
      "name": "tenant_0100",
      "created_at": "2026-07-26T17:00:00Z"
    }
  ],
  "next_cursor": "tenant_0199"
}
```

The endpoint reads registry and latest telemetry metadata only for the selected
page. It does not open tenant databases. Records may include creation time,
last activity, and a compact storage snapshot.
Creation timestamps use RFC 3339 and may include fractional seconds.

## Update configuration

```http
PUT /v1/namespaces/tenant_01
Content-Type: application/json
```

```json
{
  "config": {
    "journal_mode": "wal",
    "synchronous": "full",
    "busy_timeout": 5000,
    "max_db_size": 2147483648,
    "query_timeout": 10000,
    "foreign_keys": true,
    "read_only": false
  }
}
```

The configuration is replaced, not patched. Send every setting that must
remain active. Returns the updated record.

`synchronous=full` is the durable default. `synchronous=normal` reduces fsync
work and can improve write throughput, but the newest WAL transactions may be
lost after an operating-system crash or power loss. Database consistency is
preserved. Other synchronous modes are rejected.

## Duplicate and delete

```http
POST /v1/namespaces/tenant_01/duplicate
Content-Type: application/json

{"name":"tenant_01_copy"}
```

Duplicate returns `201` after the complete copy is available. The target name
is reserved while the copy runs. Concurrent requests addressing that name
return `409` (`conflict`) immediately; requests before the reservation may
return `404` (`namespace_not_found`). Retry after the duplicate finishes.
An existing target also returns `409` and is preserved.

A failed copy removes its reservation and temporary output, so the target can
be retried. Requests for other namespaces continue normally.

Delete returns `204`. It also reserves the name until removal finishes, so
concurrent requests cannot reopen the database being removed. New requests
return `409` during deletion and `404` after it completes. Active database
operations have up to 10 seconds (the default namespace query timeout) to
finish; otherwise deletion returns `408` (`sql_timeout`) and preserves the
namespace for a retry.

```http
DELETE /v1/namespaces/tenant_01_copy
```

## Export

```http
GET /v1/namespaces/tenant_01/export
```

The response is an `application/octet-stream` attachment named
`tenant_01.db`. Consume it as a stream.

Startup removes leftover internal duplicate, import, and export staging files
from a previous process. Store backups outside rsql's internal staging directories.

## Import

Send multipart form data with one field named `file`.

Database replacement:

```bash
curl -X POST http://rsql:8080/v1/namespaces/tenant_01/import \
  -H 'Authorization: Bearer admin-token' \
  -F 'file=@backup.db'
```

CSV insertion:

```bash
curl -X POST \
  'http://rsql:8080/v1/namespaces/tenant_01/import?table=contacts' \
  -H 'Authorization: Bearer admin-token' \
  -F 'file=@contacts.csv'
```

Database uploads stream to unique private staging files on the same filesystem
as the namespace database; CSV rows are read into memory before insertion. Uploads above
`max-import-bytes` fail with `413`, `import_too_large`. The request is bounded
by progress, not by its total duration: each read must arrive within
`read-timeout-ms`. Database import validates the uploaded SQLite file and quota
before replacement.

Database import uploads and validates a private copy while the namespace stays
available. Before replacement, it reserves the name, waits up to 10 seconds for
active operations and pool closes, and refreshes the current configuration and
quota. Requests during this final phase return `409 conflict`. It atomically
replaces the file and syncs its directory. A drain timeout returns `408 sql_timeout`
and leaves the current file and registry entry intact. Writes made before the
replacement are superseded by the imported database. If the namespace no longer
exists when replacement starts, import returns `404 namespace_not_found`.
If the name was deleted and recreated during upload, import returns `409 conflict`
and preserves the new namespace; start a new upload to replace it.

Delete and database import checkpoint the old WAL before removing or replacing
the file. If the checkpoint cannot finish, they return `503 database_busy` and
preserve the current namespace for a retry.
Corrupt or non-SQLite files remain deletable even when they cannot be checkpointed.

An imported file must contain only a schema that rsql or bound SQL could have
created: rsql's internal tables and structured objects as rsql writes them,
and application tables, indexes, views, triggers, and FTS5 tables that follow
the [SQL policy](/en/reference/sql-transactions-api). Exports from rsql meet
this rule. Any other schema object, such as a trigger on a structured table, a
view that reads internal data, or an unsupported virtual table, rejects the
import with `400` (`validation_failed` or `sql_forbidden`); the namespace keeps
its current database. The namespace configuration, including quota and
`read_only`, always comes from rsql, never from the file.

When the destination has `fts_secure_delete=true`, every imported FTS table
with index segments requires recreation before purge can return `204`.
This applies even to genuine rsql exports and files claiming that FTS
overwrites were enabled. Until recreation, purge returns `409 fts_residue`.
See [Purge deleted content](/en/hosting/backups-and-scaling#purge-deleted-content).
