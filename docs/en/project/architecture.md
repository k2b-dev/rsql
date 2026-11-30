---
title: Architecture
navTitle: Architecture
section: Project
order: 190
description: Understand the rsql process, package boundaries, storage layout, and request flow.
tags: [architecture, internals, go]
updated: 2026-11-30
---

# Architecture

rsql is one Go process that owns a control database, a telemetry database, and
one SQLite file per namespace.

```txt
client or gateway
  -> HTTP middleware
  -> transport handler
  -> service orchestration
  -> namespace manager
  -> SQLite control, telemetry, or tenant store
  -> SSE broker and operational metrics
```

## Package responsibilities

| Package | Responsibility |
| --- | --- |
| `cmd/rsql` | Process entrypoint |
| `internal/cli` | Cobra commands |
| `internal/config` | Viper and environment configuration |
| `internal/app` | Server lifecycle and graceful shutdown |
| `internal/httpapi` | Routes, middleware, request/response transport |
| `internal/service` | Business orchestration and error mapping |
| `internal/store/control` | Namespace registry |
| `internal/store/sqlite` | Tenant schema, rows, queries, imports, exports |
| `internal/namespace` | Lazy handles, pools, writer locks, idle eviction |
| `internal/telemetry` | Bounded namespace activity storage and rollups |
| `internal/sse` | Namespace-local subscriber fanout |
| `internal/observability` | Low-cardinality Prometheus metrics |
| `client` | Public Go client and TypeScript package |

Transport code decodes requests and maps errors. Service code coordinates
namespace lifecycle and mutations. SQLite packages own SQL construction,
validation, transactions, and storage details.

## Files on disk

The configured data directory contains the control registry, telemetry store,
namespace databases, and temporary export files. Namespace names map to stable
SHA-256 paths with two directory-sharding levels below `data/namespaces`.

Startup opens the control and telemetry stores but does not enumerate registry
rows or tenant files. Data-plane requests derive the namespace path directly;
control-plane operations use the registry for lifecycle metadata.

## Concurrency

Each namespace lazily opens one serialized writer and a small read pool. Bound
SQL uses separate connections of its own: one read-write connection under the
same writer lock and a read-only pool of the namespace read size. They stay
open with the namespace, so SQLite parses a large schema once per connection,
not once per request; each request installs its own authorizer, limits, and
namespace configuration. A connection that ran a write closes after that
request, so connection values such as `last_insert_rowid()` and `changes()`
never reach another request; the gain applies to reads. A read-only namespace does not retain a writer
connection. Independent namespaces
can execute concurrently. This matches SQLite's single-writer model while
avoiding a server-wide database lock.

## API safety

Identifiers are validated before SQL construction. Values use parameters.
Structured writes validate logical column types. The raw SQL endpoint accepts
constrained read-only statements and blocks internal objects. The separate
SQL exec and transaction routes use the same namespace writer lock with an
isolated, authorizer-protected connection and server-enforced budgets.

## Deployment boundary

rsql owns database behavior, runtime limits, storage layout, authentication of
its private API token, health endpoints, metrics, and graceful shutdown. Native
packages provide the service account, systemd unit, and environment file needed
to run that process.

The deployment owns user authentication, tenant routing, network policy, TLS,
DNS, proxy selection, secret distribution, backup scheduling, monitoring
products, and placement across rsql instances. None of those systems is bundled
or configured by rsql.

For implementation work, use the repository-local `skills/rsql` agent skill,
which routes agents to source-grounded architecture and API references.
