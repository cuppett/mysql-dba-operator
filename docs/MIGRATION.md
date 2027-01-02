# Migrating between versions

## From v1alpha1 to v2alpha1 (v0.1.x → v0.2.0 and later)

v2alpha1 is a breaking redesign under the OpenShift API conventions (ADR-0005).
There is **no conversion webhook and no stored-version conversion**: v1alpha1
resources are not read by the operator and must be recreated from manifests.

1. Record what exists. From v1alpha1 objects, note every `Database` and
   `DatabaseUser` (name, namespace, database/user name, grants, password Secret
   reference) and every `AdminConnection` (host, credentials Secret).
2. Keep the data. Before deleting a v1alpha1 object, set the equivalent of a
   retain policy so deletion does not drop the database or account: in v1alpha1
   there is no reclaim policy, so deleting a `Database` drops it. To keep it,
   either leave the v1alpha1 object in place until the replacement is ready, or
   take a server backup first.
3. Convert manifests to v2alpha1. The shapes that changed:
   - `spec.adminConnection` is a reference `{name, namespace?}` resolved from the
     managed server list; `allowedNamespaces` replaces the old namespace fields
     and is only honoured on an `AdminConnection` in the admin namespace.
   - `Database.spec.name` and `DatabaseUser.spec.username` are alternatives to
     `baseName`; `DatabaseUser.spec.host` scopes the account (`user@host`).
   - `DatabaseUser.spec.databasePermissions` is a list of `{name, grants}` where
     `name` is a `Database` resource name.
   - `reclaimPolicy` is `{data, binding}`; the default is `Delete`/`Delete`.
4. Delete the v1alpha1 CRDs and objects, install the v2alpha1 CRDs, apply the
   converted manifests. If the database or account already exists on the server,
   the replacement refuses it until an administrator inserts a reservation row —
   the brownfield adoption procedure in
   [OPERATIONS.md](OPERATIONS.md#1-brownfield-adoption-226).

## From v0.2.x to v0.3.0

v0.3.0 tightened the namespace trust boundary (ADR-0007, ADR-0008, ADR-0013):

- **`--watch-namespaces` and `--admin-namespace`**: the manager now requires
  `--admin-namespace`, and the admin namespace must differ from the operator's
  own namespace (`NAMESPACE`). The default install creates
  `mysql-dba-operator-admin` and passes it. If you ran with an admin namespace
  equal to the operator namespace, move central `AdminConnection` resources and
  their Secrets to `mysql-dba-operator-admin` and relabel their
  `spec.adminConnection.namespace` references.
- **Misconfigured managers no longer crash-loop**: a manager with an invalid
  namespace configuration stays up, reports `NotReady`, and reconciles nothing
  until fixed. Check `/readyz` and the startup logs after upgrading.
- **`--watch-namespaces` entries are validated**: a trailing comma or an invalid
  name fails startup; naming the operator's own namespace is a startup error.
- **Ownership ledger scoping**: rows now carry `cluster_id` and are read and
  written scoped to it. `cluster_id` is `--cluster-id` when set, otherwise the
  UID of the `kube-system` namespace. Rebuilding a cluster changes that UID; pass
  the previous value with `--cluster-id` to keep claiming rows it wrote, and
  restore the signing key Secret. An `AdminConnection` may be re-created: the
  server identity in the signature is its namespace/name. See
  [OPERATIONS.md](OPERATIONS.md#ownership-ledger-administration) for the
  cluster-scoped SQL.
- **Reclaim policy (v0.3.0+)**: `spec.reclaimPolicy` and the AdminConnection's
  `defaultReclaimPolicy` default to `Delete` on both axes. Set `data: Retain`
  and/or `binding: Retain` explicitly to keep a database, an account, or the
  name's binding to its namespace after deletion.

## Migrating from hand-managed databases and accounts

Objects created before the operator existed are not adopted automatically. Use
the brownfield adoption procedure in
[OPERATIONS.md](OPERATIONS.md#1-brownfield-adoption-226): insert the reservation
row for the target namespace, then create the resource. The first pass observes
and records, it does not alter.
