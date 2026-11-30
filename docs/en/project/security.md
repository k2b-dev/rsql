---
title: Security
navTitle: Security
section: Project
order: 220
description: Deploy rsql within its authentication, network, SQL, and resource boundaries.
tags: [security, authentication, deployment]
updated: 2026-11-30
---

# Security

rsql is an authenticated internal database service, not a public tenant
identity provider or untrusted-code sandbox.

## Deployment requirements

- Keep the rsql listener on a private network or loopback interface.
- Store the server-wide API token as a secret and rotate it through deployment
  configuration.
- Put tenant authentication and namespace authorization in a gateway.
- Never accept a namespace path directly from an untrusted caller.
- Restrict the public `/metrics` endpoint at the network boundary.
- Keep pprof disabled or bound to a protected operations listener.
- Apply request-size, rate, CPU, memory, and stream limits outside rsql.

## SQL controls

Schema and filter identifiers are validated. Values are parameterized. The
query endpoint accepts one `SELECT` or `WITH` statement per entry and runs it
on a read-only connection with `query_only` and the SQL authorizer, which
reject writes, DDL, comments, several statements, and internal objects.

The SQL write and transaction routes use an isolated defensive SQLite connection,
a connection authorizer, bound values, quotas, and execution/result limits.
They reject attachments, extension loading, internal objects, and unsafe
connection settings. Pooled namespace connections apply the same rules to
stored trigger and view bodies, so a body never gains access that a bound
statement lacks. See [SQL transactions](/en/reference/sql-transactions-api).

These controls reduce accidental and malicious SQL access but do not replace
gateway authorization or operating-system isolation.

## Data files and backups

Protect the data directory and exported `.db` files as sensitive tenant data.
Use encrypted storage and transport where required by the deployment. Database
exports contain complete namespace contents.

## Reporting vulnerabilities

Do not publish security vulnerabilities as public issues. Follow the repository
[security policy](https://github.com/k2b-dev/rsql/security/policy) to
report them privately.
