# ADR-0018: Explicit host scoping (`user@host`) on DatabaseUser

- **Status:** Accepted
- **Date:** 2026-12-28

## Context

A MySQL account's identity is the `(username, host)` pair. Without a host field
the operator either always used `%` (any host) or could not express an account
restricted to a subnet or a specific client (#225).

## Decision

- `spec.host` is the host part of the account, as in `'username'@'host'`,
  defaulting to `%`. It is validated by CEL against the server's wildcard
  grammar (`%` and `_` allowed) and is immutable: changing it is rejected, not a
  move; delete and recreate to change it.
- Every ledger lookup, SQL statement, tombstone key and status field carries the
  `(username, host)` identity; a new identity dimension has its own tombstone
  key variant rather than changing the existing key function.
- Two resources may use the same username at different hosts.

## Consequences

- **Positive:** Least-privilege accounts can be scoped to the client hosts that
  need them, and identity collisions between hosts are impossible.
- **Trade-offs / limitations:** A host change is a delete and recreate, with
  whatever reclaim policy that implies.
