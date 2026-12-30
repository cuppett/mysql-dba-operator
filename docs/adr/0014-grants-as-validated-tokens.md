# ADR-0014: Grants are CEL-validated privilege tokens scoped to the named database

- **Status:** Accepted
- **Date:** 2026-12-27

## Context

Grant statements were assembled from user-supplied text and applied to whatever
database name was nearby (#27, #30, #31). A free-form grant string is an
injection path into SQL and a portability problem between MySQL and MariaDB.

## Decision

- `spec.databasePermissions` is a list of `{name, grants}`: `name` is the
  Kubernetes resource name of a `Database`, `grants` are MySQL privilege names
  validated by CEL at admission as a set of privilege tokens.
- Grants are always applied to the database the owning `Database` resource
  resolves to, never to a name assembled from spec text.
- Database-level grants not declared in the spec are revoked; an absent grant is
  not an error; a grant statement failing individually does not abandon the rest
  of the reconcile and is retried.
- Dropping a database removes its grants with it; grant state is echoed in the
  resource status so drift is visible.

## Consequences

- **Positive:** No free-form SQL from a spec; the granted database is resolved
  through the ledger's ownership, not from the text of the grant.
- **Trade-offs / limitations:** Grants are database-level only; server-wide or
  table-level privileges are not expressible.
