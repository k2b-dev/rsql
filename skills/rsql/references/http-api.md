# HTTP API

Use this reference when calling routes directly, implementing a gateway, or
checking payloads, response types, status codes, headers, and event contracts.

## Common contracts

- API base: `/v1`
- Authentication: `Authorization: Bearer <server-token>`
- JSON errors: `{"error":"<code>","message":"<detail>"}`
- Managed row columns: `id`, `created_at`, `updated_at`
- All leading-underscore column names are reserved.
- Optional write audit metadata uses `_meta`.
- `Prefer: return=representation` returns changed rows.
- Insert conflict modes are `resolution=merge-duplicates` and
  `resolution=ignore-duplicates`.

## Operational endpoints

| Method | Path | Auth | Response |
| --- | --- | --- | --- |
| GET | `/healthz` | No | `200 {"status":"ok"}` |
| GET | `/metrics` | No | Prometheus text |

## Namespace control plane

| Method | Path | Success |
| --- | --- | --- |
| POST | `/v1/namespaces` | `201` name and resolved config |
| GET | `/v1/namespaces` | `200` fleet records with optional latest activity/storage |
| GET | `/v1/namespaces/:ns` | `200` registry metadata and config |
| PUT | `/v1/namespaces/:ns` | `200` name and applied config |
| DELETE | `/v1/namespaces/:ns` | `204` |
| POST | `/v1/namespaces/:ns/duplicate` | `201` source and target |
| GET | `/v1/namespaces/:ns/export` | `200` streamed SQLite file |
| POST | `/v1/namespaces/:ns/import` | `200` DB or CSV import result |

Create body:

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

DB and CSV imports use multipart field `file`. CSV import also requires
`?table=<table>`.

Duplicate reserves the target name until the complete copy is available.
Requests addressing that name during the copy return `409` (`conflict`)
without waiting; before the reservation they may return `404`
(`namespace_not_found`). Retry after the duplicate finishes. An existing target
is preserved and returns `409`. A failed copy releases the name and removes
its temporary output. Other namespaces remain available.

Delete also reserves the name until removal finishes. New requests return
`409` while deletion runs and `404` afterward. If active operations do not
finish within 10 seconds (the default namespace query timeout), deletion
returns `408` (`sql_timeout`) and preserves the namespace for a retry.

Database import uploads and validates a private copy while the namespace remains
available, then reserves the name for the final config/quota refresh and atomic
replacement, with the same 10-second drain limit. Writes before replacement are
superseded by the import; a name that no longer exists at replacement returns
`404 namespace_not_found`. If the name was deleted and recreated during upload,
import returns `409 conflict` and preserves the new namespace; start a new upload.
Delete/import checkpoint the old WAL before reusing the path; an incomplete
checkpoint returns `503 database_busy` and preserves the current namespace.
Corrupt or non-SQLite files remain deletable.
Busy names return `409 conflict` with `namespace name is busy; retry shortly`; retry with bounded
backoff. Lifecycle `408` messages identify deletion or import rather than a
SQL statement. Startup removes known duplicate/import/export staging files left by
the previous process; durable backups belong outside those directories.

## Purge deleted content

`POST /v1/:ns/purge` has no request body and returns `204` after the WAL and
rollback journal are absent or empty. Namespace connections always use
`secure_delete=ON` and `journal_size_limit=0`. Namespace `fts_secure_delete`
defaults to false. Enable it before creating FTS tables to set FTS5
`secure-delete=1` at creation, import, configuration updates, and writer open.
Purge returns `409 fts_purge_disabled` if FTS5 tables exist without this opt-in.
Enabling it on existing index segments records possible older remnants and
returns `409 fts_residue` until the affected FTS tables are recreated while
enabled. Export/import alone preserves this status.
Importing into a namespace with `fts_secure_delete=true` marks every FTS table
with index segments, even from a genuine rsql export; recreate those tables
before purge can return `204`. A changed native overwrite setting also returns
`409 fts_residue`.
Purge does not rebuild indexes. Commit retention deletions first,
then retry `503 database_busy` or `408 sql_timeout` until purge succeeds.
Read-only namespaces allow purge and retain their row-write restriction.
`SQLITE_FULL` during initial FTS configuration returns `507 quota_exceeded`;
check namespace quota and free disk space. Purge shares writer admission and
uses `query_timeout` (default 10 seconds), capped at 30 seconds including
admission. It requires the server token and gateway authorization for the
bound namespace. Earlier deletions remain committed if purge fails. Checkpoint
busy waits are capped at one second or remaining request time; original
connection settings are restored before reuse.

## Schema and indexes

| Method | Path | Success |
| --- | --- | --- |
| GET | `/v1/:ns/tables` | `200` tables and views |
| POST | `/v1/:ns/tables` | `201 {"created":"name","type":"table|view"}` |
| GET | `/v1/:ns/tables/:table` | `200` schema metadata |
| PUT | `/v1/:ns/tables/:table` | `200 {"updated":true}` |
| DELETE | `/v1/:ns/tables/:table` | `204` |
| POST | `/v1/:ns/tables/:table/indexes` | `201 {"created":true}` |
| DELETE | `/v1/:ns/tables/:table/indexes/:index` | `204` |
| GET | `/v1/:ns/tables/:table/export?format=csv` | streamed CSV |

Table create supports `type`, `name`, `metadata`, `columns`, `sql`, and `_meta`.
Table update supports `rename`, `add_columns`, `drop_columns`,
`rename_columns`, `sql`, `metadata`, and `_meta`.

Index types are `index`, `unique`, and `fts`.

## Rows

| Method | Path | Success |
| --- | --- | --- |
| GET | `/v1/:ns/tables/:table/rows` | `200` data and list metadata |
| POST | `/v1/:ns/tables/:table/rows` | `201` inserted count or data |
| PATCH | `/v1/:ns/tables/:table/rows` | `200` updated count or data |
| DELETE | `/v1/:ns/tables/:table/rows` | `204` or `200` data |
| GET | `/v1/:ns/tables/:table/rows/:id` | `200` row |
| PUT | `/v1/:ns/tables/:table/rows/:id` | `200` updated count or data |
| DELETE | `/v1/:ns/tables/:table/rows/:id` | `204` or `200` data |

Single inserts use a flat object. Bulk inserts use `{"rows":[...]}`. Bulk
update and delete filters use the same query grammar as row listing.

## Query, changelog, SSE, and overview

| Method | Path | Success |
| --- | --- | --- |
| POST | `/v1/:ns/query` | `200` single read result or sequential read batch |
| POST | `/v1/:ns/query/exec` | `200` `{ changes, lastInsertRowid? }` |
| POST | `/v1/:ns/query/transaction` | `200` atomic ordered `{ results }` |
| GET | `/v1/:ns/changelog` | `200` schema changelog entries |
| GET | `/v1/:ns/subscribe` | `200` SSE stream |
| GET | `/v1/:ns/overview` | `200` operational summary |

Query accepts one `sql` plus `params`, or `statements`. Only read-only
`SELECT`/`WITH` execution is accepted and internal objects are blocked.

Changelog options are `table`, `limit`, and `offset`. It records schema
mutations, not row mutations.

SSE accepts `tables=t1,t2`. Events contain namespace, table, action, optional
row or bulk ids, optional view invalidation source, `_meta`, and timestamp.
Delivery is at-most-once for a connection.

Overview windows are `1h`, `24h`, `7d`, and `30d`; default is `24h`. The full
wire contract is `internal/domain/overview.go`.

See `sql-transactions.md` for bound writes, atomicity, budgets, and SQL events.
