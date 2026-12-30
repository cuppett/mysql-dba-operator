# ADR-0012: Charset and collation validated against the live server; flavor portability

- **Status:** Accepted
- **Date:** 2026-12-27

## Context

MySQL and MariaDB differ in character set defaults, collation naming, strict
mode rules, timestamp columns, `CREATE USER` clauses and what `SHOW COLLATION`
returns (#26, #31, #33). Validating a charset or collation against a static list
either rejects what the server supports or accepts what it does not.

## Decision

- The `AdminConnection` status carries the server's default character set and
  collation and the full set offered by the server.
- `Database.spec.characterSet` and `spec.collate` are validated by the
  reconciler against those reported capabilities and surface as the `Valid`
  condition; giving only one of the two is accepted and completed from the
  server's defaults.
- Queries tolerate both flavors' result shapes (for example `SHOW COLLATION`
  without a `Default` column) and stamp timestamps compatible with MySQL 9.x
  strict mode.
- Statements use the quoting the server's session settings require: the
  operator's own sessions pin `utf8mb4` and clear `NO_BACKSLASH_ESCAPES`, and a
  session that does not keep those settings is refused rather than used.
- A clause that is MariaDB-only is emitted only on a MariaDB server (detected
  from `VERSION()`); it fails in the reconciler on MySQL rather than being
  dropped silently.

## Consequences

- **Positive:** One CRD supports both flavors and every supported version; a
  server upgrade that adds a collation is usable without an operator release.
- **Trade-offs / limitations:** Validation needs a connection, so an invalid
  charset is a condition on the object, not an admission error.
