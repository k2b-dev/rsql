---
title: Errors and Headers
navTitle: Errors and headers
section: API Reference
order: 165
description: Handle rsql authentication, request IDs, preferences, status codes, and stable error values.
tags: [api, errors, headers]
updated: 2026-12-04
---

# Errors and Headers

## Authentication

Every `/v1/*` request requires:

```http
Authorization: Bearer <server-token>
```

Missing or invalid credentials return `401` with error code `unauthorized`.
`/healthz` and `/metrics` do not require authentication.

## Request IDs

Every response includes `X-Request-ID`. If the request already has a value,
rsql preserves it; otherwise rsql generates one. Forward a trusted trace or
request ID from a gateway to correlate application, rsql, and proxy logs.

## Error response

JSON failures use:

```json
{
  "error": "validation_failed",
  "message": "..."
}
```

Stable error codes include:

| Code | Typical status | Meaning |
| --- | --- | --- |
| `invalid_request` | `400` | Malformed JSON, identifier, filter, or input |
| `unauthorized` | `401` | Missing or invalid bearer token |
| `not_found` | `404` | Requested resource does not exist |
| `namespace_not_found` | `404` | Namespace does not exist |
| `table_not_found` | `404` | Table or view does not exist |
| `read_only` | `405` | Mutation attempted against a read-only target |
| `conflict` | `409` | Name/unique-value conflict, or a temporarily busy namespace name |
| `validation_failed` | `400` | Row does not satisfy schema validation |
| `sql_not_read_only` | `400` | Query is outside the accepted read-only subset |
| `sql_forbidden` | `400` | SQL operation is outside the allowed namespace subset |
| `sql_timeout` | `408` | SQL or namespace lifecycle operation exceeded its deadline or was canceled |
| `sql_limit_exceeded` | `413` | SQL request, bound parameter count, result, or SQLite statement/compilation limit exceeded |
| `quota_exceeded` | `507` | SQLite storage exhausted: namespace page quota or disk space |
| `fts_purge_disabled` | `409` | Namespace contains FTS5 tables with `fts_secure_delete=false`; purge cannot confirm FTS destruction |
| `fts_residue` | `409` | FTS protection history is uncertain after late opt-in, import with index segments, or a changed native overwrite setting; recreate affected FTS tables with `fts_secure_delete=true` before confirming purge |
| `import_too_large` | `413` | Import upload exceeds `max-import-bytes` |
| `database_busy` | `503` | SQLite could not acquire required access |
| `internal_error` | `500` | Unexpected server failure |

SQL exec/transaction errors may include a zero-based `statement_index`.
Recognized SQLite depth, compound SELECT, column, LIKE/GLOB pattern, and bound
parameter count failures name the limit and its value in `message`.
Parameter numbers outside `?1` through `?1000` return `400 invalid_request`.
See [SQL transactions](/en/reference/sql-transactions-api).

A lifecycle reservation returns `409 conflict` with the message
`namespace name is busy; retry shortly`. Retry that request with bounded
backoff after the lifecycle operation finishes. A constraint conflict requires
correcting the data instead. Delete/import drain timeouts use messages starting
with `namespace deletion timed out` or `namespace import timed out`; they
preserve the current namespace for a retry.

Use the machine-readable `error` value in application logic. The human-readable
`message` may become more specific over time.

## Prefer

Mutation routes accept one `Prefer` value:

```http
Prefer: return=representation
Prefer: resolution=merge-duplicates
Prefer: resolution=ignore-duplicates
```

`return=representation` returns changed rows where supported. Without it,
delete operations return `204` and other mutations return count-oriented
responses.

Duplicate-resolution preferences apply to inserts with unique conflicts.
`merge-duplicates` updates the conflicting row; `ignore-duplicates` skips it.

## Content types

- JSON requests use `Content-Type: application/json`.
- Namespace and CSV imports use `multipart/form-data` with field `file`.
- SSE uses `text/event-stream`.
- CSV exports use `text/csv; charset=utf-8`.
- Database exports use `application/octet-stream`.

Streaming responses may terminate after headers were sent if a later read or
encoding error occurs. Clients must treat truncated exports and event-stream
disconnects as failures.
