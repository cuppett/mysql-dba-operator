# Architecture Decision Records

Decisions are numbered sequentially and never rewritten once accepted;
superseding a decision happens through a new ADR that references it.

| ADR | Title | Status |
|---|---|---|
| [0001](0001-operate-inside-existing-database-servers.md) | Operate inside existing MySQL and MariaDB servers | Accepted |
| [0002](0002-control-schema-ownership-ledger.md) | Control-schema ownership ledger on the server | Accepted |
| [0003](0003-finalizers-and-interrupted-steps.md) | Finalizer deletion safety and settlement of interrupted steps | Accepted |
| [0004](0004-validation-without-a-webhook.md) | Validation without a webhook: CEL plus reconciler conditions | Accepted |
| [0005](0005-v2alpha1-and-v1alpha1-retirement.md) | v2alpha1 under OpenShift API conventions; v1alpha1 retired | Accepted |
| [0006](0006-kubebuilder-v4-layout.md) | Kubebuilder v4 layout replaces Operator SDK | Accepted |
| [0007](0007-operator-and-admin-namespace-split.md) | Operator and admin namespace split | Accepted |
| [0008](0008-scoped-watching-and-cache-exclusion.md) | Scoped watching and the operator namespace excluded from caches | Accepted |
| [0009](0009-least-privilege-rbac-and-human-roles.md) | Least-privilege manager RBAC and three unbound human roles | Accepted |
| [0010](0010-password-secrets-handling.md) | Password Secrets: supplied or generated, read live, never logged | Accepted |
| [0011](0011-time-limits-and-server-isolation.md) | Per-server time limits, isolation and a ~10-minute recheck | Accepted |
| [0012](0012-charset-and-flavor-portability.md) | Charset and collation validated against the live server; flavor portability | Accepted |
| [0013](0013-shared-adminconnections-and-allowed-namespaces.md) | Shared AdminConnections only from the admin namespace | Accepted |
| [0014](0014-grants-as-validated-tokens.md) | Grants are CEL-validated privilege tokens scoped to the named database | Accepted |
| [0015](0015-deterministic-generated-names.md) | Generated names derive deterministically from the resource UID | Accepted |
| [0016](0016-reclaim-policy-and-tombstones.md) | Reclaim policy is a data x binding tuple with cluster-scoped tombstones | Accepted |
| [0017](0017-explicit-adoption-of-existing-objects.md) | Explicit, audited adoption of pre-existing databases and users | Accepted |
| [0018](0018-explicit-host-scoping.md) | Explicit host scoping (`user@host`) on DatabaseUser | Accepted |
| [0019](0019-connection-secrets-and-endpoint-projection.md) | Connection resources, synthesized app Secrets, and endpoint projection | Accepted |
| [0020](0020-red-hat-hardened-images-and-multi-arch.md) | Red Hat Hardened Images and a multi-arch cross-compiled build | Accepted |
| [0021](0021-supported-server-and-kubernetes-matrix.md) | Supported MariaDB/MySQL and Kubernetes test matrix | Accepted |
| [0022](0022-olm-bundle-and-fbc-catalog.md) | OLM bundle and File-Based Catalog release artifacts | Proposed |
| [0023](0023-ownership-row-signing.md) | Ownership row signing, grants and leases | Accepted |

Use [`0000-template.md`](0000-template.md) for new records.

## Writing conventions

- An ADR records a decision and the context that produced it. Consequences
  may state **current limitations** ("X is not supported") but not **plans**
  or open tasks.
- Keep records concise and verifiable against code, tests, or live evidence.
- Never embed personal account IDs, cluster hostnames, or secrets.
