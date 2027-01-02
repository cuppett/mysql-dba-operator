# Running the operator on a shared cluster

## Central or local

A `Database` or `DatabaseUser` uses one of two kinds of `AdminConnection`:

* **Local:** one in its own namespace. It is always permitted.
* **Central:** one in the **admin namespace**, which must list the resource's
  namespace in `allowedNamespaces`.

A reference to any other namespace is refused, and `allowedNamespaces` on an
`AdminConnection` outside the admin namespace grants nothing. A refused resource
reports `Valid=False` with reason `NamespaceNotPermitted`.

Whatever a `Database` or `DatabaseUser` reads or generates, such as a password
Secret, is in its own namespace. The credential Secrets of an `AdminConnection`
are in the `AdminConnection`'s namespace.

| Flag | Meaning |
|------|---------|
| `--admin-namespace` | The admin namespace. Required DNS-1123 label, and must differ from the operator's own namespace. `config/default` passes `mysql-dba-operator-admin`. |
| `--watch-namespaces` | Comma separated namespaces to serve. Empty, the default, means all namespaces except the operator's own. The admin namespace is always included. Must not name the operator's own namespace. |

## Who can define or change endpoints

**Creating or editing an `AdminConnection` is a privileged right.** It chooses
which server receives the credentials it references, so anyone who can create
one can send the value of any Secret in that namespace to a server they control.
Grant it only to people who may read those Secrets.

In the admin namespace it also decides which namespaces may use the server.
Bind `adminconnection-editor-role` in a team's own namespace only as a
deliberate decision to let that team run local `AdminConnection`s. The right
also concerns availability: see [time limits](../README.md#time-limits).

## The two namespaces

`config/default` creates two:

| Namespace | Holds |
|-----------|-------|
| `mysql-dba-operator-system` | The operator: its `Deployment`, service account and leader election `Lease` |
| `mysql-dba-operator-admin` | Central `AdminConnection`s and their Secrets |

They are separate because **permission to create Secrets in the operator's
namespace is permission to act as the operator.** Kubernetes issues a token for
a service account into a Secret which asks for one, and the token carries the
operator's permissions: with `config/default`, they include reading every Secret
in the cluster. Permission to run Pods there amounts to the same.

**Permission to create `AdminConnection`s or Secrets in the admin namespace is a
trust decision.** An `AdminConnection` there chooses a server and which
namespaces may use it, and can send the value of any Secret in the admin
namespace to that server. Grant these rights only to people trusted to define
database servers for others. Run nothing in the admin namespace, and give no
service account there permissions.

The operator takes the admin namespace only from `--admin-namespace`, and its
own namespace only from the `NAMESPACE` environment variable the deployment sets
through the Downward API. The service account namespace file is never read. Both
are required and must differ, and `--watch-namespaces` must not name the operator's
own namespace — not as the only entry, one of many, duplicated, or padded with
whitespace. The operator's own namespace contributes no objects to the cache,
watches or reconciliation in every mode, including default watch-all mode.

**On any namespace configuration error the operator does not exit.** That covers
a missing or invalid `NAMESPACE`, a missing or invalid `--admin-namespace`, equal
admin and operator namespaces, an invalid `--watch-namespaces` entry (such as an
empty entry from a trailing comma), or `--watch-namespaces` naming the operator's
namespace. The operator logs every problem together and starts with **no
controllers and no watches**. `/healthz/live` returns 200, while `/readyz` and
aggregated `/healthz` return 500. The pod stays **Running/NotReady** instead of
crash-looping, never reconciles in the meantime, and reconciles only after the
configuration is fixed and the process restarts.

**Upgrading:** an `AdminConnection` in the operator's namespace is no longer
central with `config/default`. Create each central one, with its Secrets, in
`mysql-dba-operator-admin`, and change `adminConnection.namespace` in the
resources which use it. To keep them elsewhere, set `--admin-namespace` to that
namespace.

**Overlays:** one which sets `namespace:` must build on `config/operator`, as on
`config/default` kustomize would rename the admin namespace too. `config/operator`
is the operator alone, so such an overlay also creates its admin namespace and
passes `--admin-namespace`.

## Prefix patterns in `allowedNamespaces`

Prefer exact names. An entry ending in `*`, such as `team-a-*`, permits every
namespace whose name starts that way, including ones created later. It is only
as strong as control over creating namespaces with that prefix: anyone who can
create one can use the server. Note that `team-a*` also matches `team-ab`.

## Responsibilities

This is how the [shared-cluster example](../config/examples/shared-cluster/)
divides them.

| Task | Who | Through |
|------|-----|---------|
| Define endpoints and administrator credentials | Platform engineers | `adminconnection-editor-role`, and a `Role` for Secrets, both bound in the admin namespace |
| Permit a namespace to use a server | Platform engineers | `allowedNamespaces` on the central `AdminConnection` |
| Create databases and users | Each team | `app-team-role` bound in the team's namespace |
| Read generated passwords | Whoever can read Secrets, or run Pods, in the team's namespace | Your cluster's own roles; none of the operator's roles for people grants it |
| Control where the operator connects | Cluster administrators | `NetworkPolicy` |
| Handle an unreachable server | Platform engineers | Repair it, or delete the `AdminConnection` |

## Roles for people

The operator installs these `ClusterRole`s and binds none of them. None is added
to the built-in `admin`, `edit` or `view` roles, and none gives access to
Secrets. `config/default` prefixes each name with `mysql-dba-operator-`.

| ClusterRole | Allows | Bind it |
|-------------|--------|---------|
| `adminconnection-editor-role` | Manage `AdminConnection` | With a `RoleBinding` in the admin namespace, or deliberately in a team's own |
| `app-team-role` | Manage `Database` and `DatabaseUser`, read their status. No access to `AdminConnection` | With a `RoleBinding` in the team's namespace |
| `viewer-role` | Read all three kinds and their status | With a `ClusterRoleBinding` for every namespace, or a `RoleBinding` for one |

A `DatabaseUser` can name any Secret in its own namespace as its password, and
the operator then sets that value on the account. Whoever may create
`DatabaseUser`s in a namespace can do so without being able to read the Secret.

## The shared-cluster example

[`config/examples/shared-cluster`](../config/examples/shared-cluster/) adds to an
installed operator:

* in `mysql-dba-operator-admin`, a central `AdminConnection` with its Secret,
  `allowedNamespaces` naming `tenant-a`;
* bindings for the groups `platform-engineers` and `tenant-a-admins`;
* in `tenant-a`, a sample `Database` and `DatabaseUser`;
* in the operator's namespace, an egress `NetworkPolicy`.

It is not part of `config/default`. The host, credentials, group names,
namespaces and addresses are placeholders. Change them, then install the
operator and apply the example:

```bash
kustomize build config/default | kubectl apply -f -
kustomize build config/examples/shared-cluster | kubectl apply -f -
```

## Permissions namespace by namespace

With `config/default` the operator's role is bound cluster-wide, so it can read
every Secret in the cluster. [`config/examples/namespaced-install`](../config/examples/namespaced-install/)
instead binds `manager-role` with a `RoleBinding` in the admin namespace and in
each served namespace, and passes `--watch-namespaces`. In its own namespace
the operator has the leader election `Role` and a ledger-key reader `Role`:
`get` on the two ledger-key Secrets by name, plus `create` and `update` on
Secrets so first start can create them. `OwnershipGrant` is cluster-scoped,
so the grant controller gets its own narrow `ClusterRole` (`get`, `list`,
`watch` and status `update` only), and the `kube-system` read for the cluster
identity gets another narrow `ClusterRole` (`get` on `kube-system` only).

```bash
kustomize build config/examples/namespaced-install | kubectl apply -f -
```

The metrics endpoint's `ClusterRoleBinding` to `metrics-auth-role` stays, as
does the leader election `Role`. Over an install from `config/default`, delete
the `ClusterRoleBinding` `mysql-dba-operator-manager-rolebinding` too: applying
the example does not remove it.

* **To add a namespace,** create it and its `RoleBinding` first, then add it to
  `--watch-namespaces`. Without access to every namespace it watches, the cache
  fails to sync and the manager fails to start. That includes a listed namespace
  which has been deleted, and its `RoleBinding` with it, at the operator's next
  restart. Never list the operator's own namespace here: that is a namespace
  configuration error, which leaves the operator Running/NotReady with no
  controllers (see [The two namespaces](#the-two-namespaces)).
* **To remove a namespace,** delete its `Database` and `DatabaseUser` resources
  first. Nothing handles their finalizers once it is no longer watched, which
  blocks their deletion and the namespace's.

## Restricting egress

The operator connects to whatever host an `AdminConnection` names. A
`NetworkPolicy` limits that: allow DNS, the API server and the approved database
servers. The policy belongs in the operator's namespace. The example's
[`networkpolicy.yaml`](../config/examples/shared-cluster/networkpolicy.yaml) has
placeholder addresses, which must be changed before it is applied. Many network
plugins match the API server's endpoint address and port (often 6443) rather
than the `kubernetes` Service's, and enforcement depends on the cluster's plugin
supporting `NetworkPolicy` at all.

## TLS to the server

The operator connects with TLS mode `preferred`: it uses TLS if the server
offers it, does **not** verify the server's certificate, and falls back to
plaintext. It does not protect against an active attacker on the network. There
is no setting to change this.

This is the operator's own connection. `tlsOptions` on a `DatabaseUser` is
separate: it sets what the server requires of that account's connections.

The operator checks each connection for the session settings its quoting
depends on, so a proxy which drops session settings is refused. A proxy which
moves statements between server sessions is not supported, because the check is
per connection.

## Deletion

Deleting a `Database` drops its database, and deleting a `DatabaseUser` drops
its account.

| At deletion | Result |
|-------------|--------|
| The `AdminConnection` does not exist, or the namespace may not use it | The resource is removed; nothing is dropped |
| The database or account is not recorded as belonging to this resource | The resource is removed; nothing is dropped |
| The server is unreachable, its credentials cannot be read, or a query or the DROP fails | The resource stays, and the operator retries |
| It cannot be told which account is the `DatabaseUser`'s (`AccountUnclear`) | The resource stays until an administrator has resolved it |

**For a server which is gone for good,** delete its `AdminConnection`. Every
resource using it can then be deleted, and nothing is dropped. A tenant cannot
do this for a central `AdminConnection`, and until someone does, the deletion of
a tenant's resources, and of its namespace, waits.

Removing a namespace from `allowedNamespaces` stops the operator changing what
that namespace's resources have on the server. The databases, accounts and
grants stay, and deleting the resources then drops nothing.
