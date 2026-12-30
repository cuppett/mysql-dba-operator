# ADR-0002: Control-schema ownership ledger on the server

- **Status:** Accepted
- **Date:** 2022-05-22

## Context

Namespace-scoped objects in two namespaces can name the same database or user.
Without a record on the server, an operator reconciling `Database{name: app}`
cannot tell its own object from one created by another namespace, a previous
install, or a DBA by hand (#27, #30). Deleting an object then either drops
someone else's data or leaves objects nobody owns.

## Decision

Each `AdminConnection` creates and maintains a control schema, `zz_dba_operator`,
on the server it manages. It holds `managed_databases` and `managed_users`:
the owner rows (`uuid` = Kubernetes resource UID, with `cluster_id`, `namespace`,
`name` and the server-side name), tombstone and reservation rows keyed by a
deterministic `ts:` synthetic key, and the applied-state columns.

- The ledger is the authority for who owns a name. A name is only created,
  altered, adopted or dropped for the row that owns it.
- Uniqueness of a name is enforced against the ledger, not only against
  `SHOW DATABASES` / `mysql.user`.
- Reading server state decides what exists; reading the ledger decides who may
  act on it.

## Consequences

- **Positive:** Names are never commandeered across namespaces or clusters;
  state survives operator restarts and lost status writes; a server shared by
  several clusters can be partitioned by `cluster_id`.
- **Trade-offs / limitations:** The administrative account needs DDL rights in
  the control schema; the ledger rows are user-visible state that administrators
  must scope by `cluster_id` (see `docs/OPERATIONS.md`).
