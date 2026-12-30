# ADR-0003: Finalizer deletion safety and settlement of interrupted steps

- **Status:** Accepted
- **Date:** 2026-12-27

## Context

Creating or renaming a user spans several statements: the account may exist on
the server before the ledger row carries its status, the resource may be deleted
mid-step, and a failed pass may leave the server and the ledger disagreeing. A
finalizer that always drops the object lets a half-finished rename orphan an
account; one that never removes the row reopens the cross-namespace hole that
ADR-0002 closed.

## Decision

- Every `Database` and `DatabaseUser` carries a finalizer. Deletion settles any
  interrupted create or rename first: an account created for this resource is
  found by its ledger row and dealt with, and a rename half applied to the server
  is completed rather than restarted.
- On finalize, the reclaim policy decides outcome: `data` whether the server
  object is dropped, `binding` whether a tombstone row keeps the name for this
  namespace (ADR-0016).
- Leftover rows are never silently removed: a leftover ledger row (owner or
  tombstone) binds the name to its recorded namespace.
- Deleting a database removes its grants with it; revoking a grant is idempotent
  and never fails a reconcile because the grant is already absent.

## Consequences

- **Positive:** Server state and ledger converge after interruption; no
  namespace can claim a name another namespace's deleted resource held.
- **Trade-offs / limitations:** A resource whose `AdminConnection` is gone
  cannot be fully finalized with a connection; its row is left behind on purpose
  and released by the procedure in `docs/OPERATIONS.md`.
