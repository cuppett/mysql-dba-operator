# Installing `mysql-dba-operator`

The operator manages databases, users, grants and connection Secrets inside
MySQL and MariaDB servers that already exist. Installing it grants no one
access to those servers until an `AdminConnection` is created — which is a
privileged action (see [Namespaces and trust](#namespaces-and-trust)).

## Prerequisites

- OpenShift 4.18+ (OLM install) or Kubernetes 1.36/1.37 (plain manifests).
- A MySQL (8.4, 9.7) or MariaDB (10.11, 11.4, 11.8, 12.3) server reachable from
  the cluster, and an administrative account on it whose username/password live
  in a Secret.
- Two namespaces: the operator's own (`mysql-dba-operator-system`) and an admin
  namespace (`mysql-dba-operator-admin`) for central `AdminConnection` resources
  and their Secrets. They must differ (ADR-0007).

## Option A — OLM (OpenShift)

Apply the release's OLM install manifest, which creates both namespaces, an
`OwnNamespace` OperatorGroup, a `CatalogSource` and a `Subscription`:

```bash
oc apply -f https://github.com/cuppett/mysql-dba-operator/releases/download/v0.5.0/mysql-dba-operator-olm-install.yaml
```

Approve the install plan (`installPlanApproval: Manual`), then confirm the CSV
is `Succeeded`:

```bash
oc get csv -n mysql-dba-operator-system
```

The catalog package is `mysql-dba-operator`, channel `alpha`, provider
Stephen Cuppett. The same bundle can be submitted to
`redhat-openshift-ecosystem/community-operators-prod` using
`config/community/ci.yaml` once the release exists.

## Option B — plain manifests (any Kubernetes)

Render and apply the default install from this repository (or apply the
release's rendered manifest):

```bash
make deploy IMG=ghcr.io/cuppett/mysql-dba-operator:v0.5.0
# or
kubectl apply -f https://github.com/cuppett/mysql-dba-operator/releases/download/v0.5.0/mysql-dba-operator-install.yaml
```

The default kustomization creates both namespaces, the CRDs, the manager RBAC
(the ClusterRole holds only the verbs the controllers use), the metrics Service,
the secure metrics endpoint and the manager NetworkPolicy.

### Egress and the NetworkPolicy

`config/network-policy/manager-egress-policy.yaml` restricts the manager to
cluster DNS, the Kubernetes API server (443/6443) and **TCP 3306** for database
traffic. An `AdminConnection` that names another port needs that policy widened
(one more egress rule) or its traffic is dropped. Nothing else is open by
default.

## Namespaces and trust

Creating an `AdminConnection` chooses which server receives the credentials it
references: anyone who can create one can send the value of any Secret in that
namespace to a server they control. Grant the admin namespace to platform staff
only.

- Central `AdminConnection` in `mysql-dba-operator-admin` serves namespaces
  listed in its `spec.allowedNamespaces` (exact names or a trailing `*` prefix;
  a bare `*` is not expressible) as well as its own namespace.
- An `AdminConnection` in any other namespace serves only that namespace.
- Tenants create `Database`, `DatabaseUser` and `Connection` in their own
  namespace; the operator writes the `Connection`'s Secret.

### Roles for people

Installed unbound — bind them deliberately:

| ClusterRole | Grants |
|---|---|
| `mysql-dba-operator-app-team-role` | manage `Connection`, `Database`, `DatabaseUser` in a team's namespace |
| `mysql-dba-operator-viewer-role` | read the resources and their status |
| `mysql-dba-operator-adminconnection-editor-role` | manage `AdminConnection` |

None grants Secret access. A tenant that needs to read its `Connection` Secret
needs a namespace-scoped Secret read granted by the platform.

## Smoke test

Create the admin credentials Secret in `mysql-dba-operator-admin`, then an
`AdminConnection` in the same namespace pointing at the server:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: mysql-admin
  namespace: mysql-dba-operator-admin
type: Opaque
stringData:
  username: root
  password: <the-admin-password>
---
apiVersion: mysql.apps.cuppett.dev/v2alpha1
kind: AdminConnection
metadata:
  name: db1
  namespace: mysql-dba-operator-admin
spec:
  host: mysql.example.svc.cluster.local
  adminUser:
    secretKeyRef: {name: mysql-admin, key: username}
  adminPassword:
    secretKeyRef: {name: mysql-admin, key: password}
  allowedNamespaces:
    - tenant-a
```

```bash
kubectl get adminconnection -n mysql-dba-operator-admin db1 \
  -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}'   # True
```

`status.controlDatabase` shows the `zz_dba_operator` schema the operator
created. Then follow the [README](../README.md#database) for `Database`,
`DatabaseUser` and `Connection` resources, and [OPERATIONS.md](OPERATIONS.md)
for ledger administration.

## Uninstall

- OLM: delete the Subscription, then the CSV; the CRDs are not removed by OLM.
- Plain manifests: `make undeploy` (and `make uninstall` for the CRDs).

Deleting the operator does not drop databases or accounts on the server; the
control schema `zz_dba_operator` stays until dropped by an administrator.
