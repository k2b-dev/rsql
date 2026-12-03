---
title: Configuration
navTitle: Configuration
section: Operations
order: 170
description: Configure rsql through Cobra flags, environment variables, and dotenv files.
tags: [configuration, cobra, viper]
updated: 2026-12-03
---

# Configuration

rsql resolves configuration in this order:

1. CLI flag.
2. `RSQL_*` environment variable.
3. Built-in default.

At startup, `.env` and then `.env.local` are loaded when present. Environment
variables use uppercase names and replace hyphens with underscores.

| Flag | Environment | Default |
| --- | --- | --- |
| `--listen` | `RSQL_LISTEN` | `127.0.0.1:8080` |
| `--data-dir` | `RSQL_DATA_DIR` | `data` |
| `--api-token` | `RSQL_API_TOKEN` | required |
| `--log-level` | `RSQL_LOG_LEVEL` | `info` |
| `--query-timeout-ms` | `RSQL_QUERY_TIMEOUT_MS` | `10000` |
| `--namespace-idle-timeout-ms` | `RSQL_NAMESPACE_IDLE_TIMEOUT_MS` | `300000` |
| `--max-open-namespaces` | `RSQL_MAX_OPEN_NAMESPACES` | `128` |
| `--namespace-read-connections` | `RSQL_NAMESPACE_READ_CONNECTIONS` | `1` |
| `--read-timeout-ms` | `RSQL_READ_TIMEOUT_MS` | `15000` |
| `--write-timeout-ms` | `RSQL_WRITE_TIMEOUT_MS` | `15000` |
| `--idle-timeout-ms` | `RSQL_IDLE_TIMEOUT_MS` | `120000` |
| `--shutdown-timeout-ms` | `RSQL_SHUTDOWN_TIMEOUT_MS` | `10000` |
| `--max-import-bytes` | `RSQL_MAX_IMPORT_BYTES` | `8589934592` (8 GiB) |
| `--pprof-enabled` | `RSQL_PPROF_ENABLED` | `false` |
| `--pprof-listen` | `RSQL_PPROF_LISTEN` | `127.0.0.1:6060` |

Supported log levels are `debug`, `info`, `warn`, and `error`.

The default listener is intentionally restricted to loopback. Set it to a
private interface or `0.0.0.0:8080` only when the deployment provides the
required network boundary.

`max-open-namespaces` is a soft retention bound. Active handles are never
evicted, but excess non-busy handles are closed by a bounded clock-style pass.
Higher values require more memory and file descriptors for SQLite pools.

`read-timeout-ms` and `write-timeout-ms` bound a whole request. Database
imports, database exports, and event streams can take longer: for them, each
read or write must progress within that timeout instead. A client that stalls
longer is disconnected.

`max-import-bytes` bounds one uploaded database or CSV file; a larger upload
fails with `413`, `import_too_large`. Set `0` to remove the bound. A namespace
`max_db_size` also limits database imports. Database uploads stream to unique
private staging files on the same filesystem as the namespace database.

`namespace-read-connections` limits concurrent reads inside each open
namespace. Keep the default of `1` for large multi-tenant fleets. Increase it
for deployments where a small number of databases receive many parallel reads;
each additional connection increases file-descriptor and statement-cache use.

## Inspect the effective configuration

```bash
rsql config print \
  --format=json \
  --api-token=dev-token
```

The token is redacted in output.

## Namespace configuration

Server configuration controls the process. Each namespace separately stores
`journal_mode`, `synchronous`, `busy_timeout`, `max_db_size`, `query_timeout`,
`foreign_keys`, `read_only`, and `fts_secure_delete`. Manage those through the
[Namespace API](/en/reference/namespaces-api).

Namespace `journal_mode` accepts SQLite's `delete`, `truncate`, `persist`,
`memory`, and `wal` values (case-insensitive). Prefer `wal`. All namespace
connections run in SQLite's defensive mode, which does not support `off`; a new
configuration with `off` is rejected, and a namespace that stored `off` earlier
keeps its current journal mode. Unknown modes are rejected before storing
configuration.

Every namespace connection also uses `secure_delete=ON`. This cannot be
disabled through namespace configuration or SQL. `journal_size_limit=0` empties
rollback journals after commit. Namespace `fts_secure_delete` defaults to
`false`; enable it before creating FTS tables to set FTS5 `secure-delete=1`.
It applies to creation, import, configuration updates, and existing writers.
FTS update/delete costs can increase substantially. Purge returns
`409 fts_purge_disabled` if any FTS5 table exists with this setting disabled.
Enabling it on a table with existing index segments records possible older
remnants and makes purge return `409 fts_residue` until the affected FTS table
is dropped and recreated with the setting enabled. Export/import preserves
this status; a compact export alone does not clean those entries. Importing
into a namespace with this setting enabled marks every FTS table containing
index segments, including tables from genuine rsql exports. Recreate those
tables before expecting purge to return `204`. After
committing retention deletions, use [Purge deleted content](/en/hosting/backups-and-scaling#purge-deleted-content)
to drain the WAL and any remaining rollback journal.
