# ADR-0016: Reclaim policy is a data x binding tuple with cluster-scoped tombstones

- **Status:** Accepted
- **Date:** 2026-12-28

## Context

Deleting a `Database` or `DatabaseUser` answers two independent questions: what
happens to the object on the server, and what happens to the name. A single
Retain/Delete enum covers only three of the four combinations — there is no
value for "keep the data, free the name" — and keeping a name reserved for a
namespace after deletion needs a ledger row that survives the resource (#221).

## Decision

- `ReclaimPolicy{Data, Binding}` is a value struct with `omitzero` on the spec:
  `data` decides whether the server object is dropped or left in place, `binding`
  decides whether a tombstone row keeps the name for the resource's namespace or
  frees it for any cluster and namespace. Each axis has its own
  `Enum=Retain;Delete`, and unset resolves axis by axis:
  `spec.reclaimPolicy` then `AdminConnection.defaultReclaimPolicy` then `Delete`.
- Defaults are `Delete` on both axes, including for adopted objects; there is no
  adopted safety exception.
- A tombstone is a ledger row keyed by a deterministic `ts:` key. It reserves
  the name for its namespace; tombstone claims are read unscoped so a
  foreign-cluster tombstone blocks create and adopt in every cluster, while only
  this cluster's tombstone for this namespace is claimable.
- Ledger identity reads and all writes are scoped by `cluster_id` (compared
  binary); a cluster never matches, adopts or deletes another cluster's rows.
- There is no operator flag for releasing a name; that is an explicit
  administrator procedure (docs/OPERATIONS.md).

## Consequences

- **Positive:** Every combination of keep/drop data and keep/free name is
  expressible; a deleted tenant's name cannot be taken by another namespace
  while its tombstone stands; a shared server can be partitioned per cluster.
- **Trade-offs / limitations:** A tombstone keeps a name reserved until an
  administrator releases it; `cluster_id` must be stable for the cluster's life
  (`--cluster-id`, else the `kube-system` namespace UID).
