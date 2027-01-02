# MySQL DBA Operator

<img align="right" width="112" alt="MySQL DBA Operator icon" src="config/assets/mysql-dba-operator-icon.png">

This operator does **not** provision MySQL database servers.
It works against and within existing database servers (MySQL and MariaDB).
It helps user applications by allowing provisioning of individual
databases and database users inside an existing MySQL database server.

The current API version is **v2alpha1** — a breaking redesign of the
original v1alpha1 API, conformant to the OpenShift API conventions
(see [docs/api-review/v2alpha1-proposal.md](docs/api-review/v2alpha1-proposal.md)
for the full rationale). There is **no conversion path** from v1alpha1:
existing resources must be recreated from manifests.

## Documentation

* [Installing](docs/INSTALL.md) — OLM and plain manifests, namespaces and the
  trust boundary, roles for people, smoke test.
* [Operations](docs/OPERATIONS.md) — the ownership ledger on the server and the
  procedures that change it (adoption, moving a name, releasing a name).
* [Releasing](docs/RELEASE.md) — what a tag publishes (manager image, OLM
  bundle, File-Based Catalog, install manifests) and how to verify it.
* [Migrating](docs/MIGRATION.md) — v1alpha1 to v2alpha1, v0.2 to v0.3, and
  brownfield adoption.
* [Architecture decisions](docs/adr/README.md) — the ADR record.
* [Running on a shared cluster](docs/shared-clusters.md) — who should be able to
  do what, with installable examples.
* [AGENTS.md](AGENTS.md) — working on the repository: invariants, commands,
  definition of done.
* [Changes since v0.3.0](#changes-since-v030) and
  [Changes in v0.3.0](#changes-in-v030).

## Design highlights

* **No admission webhook server.** Everything the old webhook validated
  at admission is either enforced by CEL rules in the CustomResourceDefinition
  schema (object-local and immutable facts) or by the reconciler
  (cross-resource facts), reported via standard `metav1.Condition`s on
  each resource. The operator runs with a smaller footprint and less
  wiring: no cert-manager, no per-webhook RBAC, no secret plumbing.
* **Charset/collation validation happens in the reconciler** against the
  capabilities reported in the AdminConnection status (what the live
  server actually offers) and surfaces as the `Valid` condition.
* **Namespace permissions** on each AdminConnection are enforced by the
  reconciler and reported as `Valid=False / NamespaceNotPermitted`
  conditions on the referring resources.
* **Admission-time fences are CVE-conscious**: database names exclude
  the quoting characters that the operator's SQL builders cannot
  safely wrap (including backtick), namespace patterns admit only
  exactly the trailing-`*` prefix grammar the matcher implements, and
  grant tokens are CEL-validated privilege names.

## Types

### AdminConnection

Database servers can be provisioned separately and then made available
for use with this operator by defining an <code>AdminConnection</code>. To
share one between namespaces, create it, with the Secrets it names, in the
operator's <a href="#namespaces">admin namespace</a>. An
<code>AdminConnection</code> anywhere else serves its own namespace only.

<strong>Creating or editing an <code>AdminConnection</code> is a privileged
right.</strong> It chooses which server receives the credentials it references,
so anyone who can create one can send the value of any Secret in that namespace
to a server they control. Grant it only to people who may read those Secrets.

The default install runs the operator in
<code>mysql-dba-operator-system</code> and makes
<code>mysql-dba-operator-admin</code> the admin namespace. They are separate
because <strong>permission to create Secrets in the operator's namespace is
permission to act as the operator.</strong> Permission to create
<code>AdminConnection</code>s or Secrets in the admin namespace is a trust
decision too: grant it only to people trusted to define database servers for
others. See <a href="docs/shared-clusters.md#the-two-namespaces">the two
namespaces</a>.

Sample:

<pre>
apiVersion: mysql.apps.cuppett.dev/v2alpha1
kind: AdminConnection
metadata:
  name: db1
  namespace: mysql-dba-operator-admin    # the default install's admin namespace
spec:
  host: 172.25.234.155.nip.io
  port: 3306            # optional, defaults to 3306
  adminUser:            # optional, defaults to root
    secretKeyRef:
      name: mysql-admin
      key: username
  adminPassword:        # optional, defaults to an empty password
    secretKeyRef:
      name: mysql-admin
      key: database-root-password
  allowedNamespaces:
    - tenant1
    - openshift-*
</pre>

<code>host</code> is required to be a valid hostname. The status reports the
server's default <code>characterSet</code>/<code>collation</code>, the full set of
offered charsets/collations, the detected <code>serverFlavor</code>
(MySQL or MariaDB) and <code>serverVersion</code>, and a
<code>controlDatabase</code> used for bookkeeping. The status is written only
when something in it changes, so <code>syncTime</code> shows when it last
changed, not when the server was last contacted. The server is contacted at
least <a href="#changes-made-on-the-server">about every 10 minutes</a>.

The Secrets named by <code>adminUser</code> and <code>adminPassword</code> are
in the <code>AdminConnection</code>'s namespace. A change to them is picked up
at once, and the next connection uses the new credentials.

The operator's own sessions use <code>utf8mb4</code> and keep the server's
<code>sql_mode</code> except <code>NO_BACKSLASH_ESCAPES</code>, which they turn off,
so that passwords reach the server exactly as given. If a session does not
keep these settings, for instance behind a proxy that drops them, the
connection is refused: nothing is run on it, and
<code>status.message</code> says why. A proxy which moves statements between
server sessions is not supported, because the check is per connection.

The operator connects with TLS mode <code>preferred</code>: it uses TLS if the
server offers it, does <strong>not</strong> verify the certificate, and falls
back to plaintext, so it does not protect against an active attacker on the
network. This is separate from <code>tlsOptions</code> on a
<code>DatabaseUser</code>, which sets what the server requires of that account.

<code>allowedNamespaces</code> enables usage of the admin connection for
provisioning only where desired. The namespace containing the
<code>AdminConnection</code> is always permitted (and does not need to
be specified). The list counts only on an <code>AdminConnection</code> in the
admin namespace; on any other it grants nothing. Entries are either exact
namespace names or a prefix
pattern with a single trailing <code>*</code> — enforced by CEL at admission.
A bare <code>*</code> (allow all namespaces) is deliberately not expressible;
grant namespace-wide access by listing each namespace or by pinning
down the set of prefixes that need it. A prefix pattern is only as strong as
control over creating namespaces with that prefix.

<code>defaultReclaimPolicy</code> (optional) sets the reclaim policy for
<code>Database</code> and <code>DatabaseUser</code> resources that reference
this <code>AdminConnection</code> and do not set their own
<code>spec.reclaimPolicy</code>, axis by axis. <code>data</code> decides
what happens to the database or account on the server (<code>Delete</code>
drops it, <code>Retain</code> leaves it in place); <code>binding</code>
decides what happens to the name in the ledger (<code>Retain</code> leaves
a tombstone binding the name to the resource's namespace, <code>Delete</code>
frees the name for any cluster and namespace). Each axis defaults to
<code>Delete</code> when unset.

<code>leaseTimeout</code> (optional, default <code>24h</code>, minimum
<code>10s</code>) is how long an ownership row keeps its claim without a
renewal from its owner. Owner rows (<code>uuid</code>, <code>cr:</code>,
<code>rn:</code>) carry a real lease inside their signature,
<code>lease_until = server UTC_TIMESTAMP(3) + leaseTimeout</code>; the owner renews it
on its recheck loop when less than half the timeout remains, as a
compare-and-swap on the old signature, and requeues at
<code>min(recheckInterval, leaseTimeout/4)</code>. With the default 24h
that is roughly two signed writes per row per day. Tombstones
(<code>ts:</code>) never carry a lease: the epoch sentinel
<code>1970-01-01 00:00:00.000</code> stands for no lease, and a
reservation is permanent until claimed or superseded. An
<code>OwnershipGrant</code> with action <code>Takeover</code> replaces a
foreign owner row only once its real lease has expired against the
server's clock; a foreign owner row with no lease pends as
predating leases, and a foreign <code>ts:</code> row is takeable
without one.

With each <code>AdminConnection</code> an administrative database is created and
updated to track the objects provisioned with this operator. This
database helps ensure that unique UID, name and namespace databases
are created and that those previously existing or provisioned in other
namespaces are not overridden, commandeered or inadvertently removed.
Every ledger row the operator writes is signed with the operator's
ledger key (stored in Secrets in the operator namespace, never
regenerated), and every own-cluster row is verified on read. A row
that does not verify blocks its name and sets the
<code>LedgerVerifiable</code> condition to <code>False</code> on the
<code>AdminConnection</code>; a hand-inserted <code>ts:</code> row no
longer authorizes adoption (see <code>docs/OPERATIONS.md</code>).

The following tables are created and updated as objects are created/destroyed:

<pre>
mysql> describe zz_dba_operator.managed_databases;
+---------------+-------------+------+-----+---------+-------+
| Field         | Type        | Null | Key | Default | Extra |
+---------------+-------------+------+-----+---------+-------+
| uuid          | varchar(36) | NO   | PRI | NULL    |       |
| cluster_id    | varchar(36) | NO   | MUL |         |       |
| namespace     | varchar(64) | YES  |     | NULL    |       |
| name          | varchar(64) | YES  |     | NULL    |       |
| database_name | varchar(64) | YES  | MUL | NULL    |       |
| created_at    | datetime(3) | YES  |     | NULL    |       |
| updated_at    | datetime(3) | YES  |     | NULL    |       |
| signature     | varbinary(8192) | NO |     |          |       |
| lease_until   | datetime(3) | NO   |     | 1970-01-01 00:00:00.000 |       |
| grant_uid     | char(36)    | NO   |     |          |       |
+---------------+-------------+------+-----+---------+-------+
10 rows in set (0.00 sec)

mysql> describe zz_dba_operator.managed_users;
+------------+-------------+------+-----+---------+-------+
| Field      | Type        | Null | Key | Default | Extra |
+------------+-------------+------+-----+---------+-------+
| uuid       | varchar(36) | NO   | PRI | NULL    |       |
| cluster_id | varchar(36) | NO   | MUL |         |       |
| namespace  | varchar(64) | YES  |     | NULL    |       |
| name       | varchar(64) | YES  |     | NULL    |       |
| username   | varchar(32) | YES  | MUL | NULL    |       |
| created_at | datetime(3) | YES  |     | NULL    |       |
| updated_at | datetime(3) | YES  |     | NULL    |       |
| signature  | varbinary(8192) | NO |     |          |       |
| lease_until | datetime(3) | NO |     | 1970-01-01 00:00:00.000 |       |
| grant_uid  | char(36)    | NO   |     |          |       |
+------------+-------------+------+-----+---------+-------+
10 rows in set (0.00 sec)
</pre>

<p><code>cluster_id</code> identifies the cluster whose operator wrote the row;
every read and write is scoped by it, so two operators on one server keep
separate rows. The index on <code>(cluster_id, database_name)</code> (or
<code>(cluster_id, username)</code>) is for lookup speed only.</p>

The row whose <code>uuid</code> is a resource's UID says what belongs to it.
Before creating or renaming anything the operator writes a short-lived row,
with a <code>uuid</code> beginning <code>cr:</code> or <code>rn:</code>, naming what is
about to exist, so that an interrupted step is finished on a later pass. An
account is taken over this way only while it has no privileges, and a
database only while it is empty.

When a resource that owned a database or account is deleted, the operator
leaves a <strong>tombstone</strong> row in its place, with a <code>uuid</code>
beginning <code>ts:</code>, keeping the namespace and name of the owner and its
<code>created_at</code>. Under the default <code>Delete</code> reclaim policy it
also drops the database or account on the server; under <code>Retain</code> it
leaves the schema or account (and its data, password and grants) in place. Under
either policy the name stays bound to that namespace: a resource in the same
namespace may take it again (claiming the tombstone, keeping its
<code>created_at</code>), and a resource in any other namespace is refused.

A resource in the same namespace that finds the <strong>schema or account still
present</strong> alongside the tombstone <strong>adopts</strong> it (observe-first):
it runs neither <code>CREATE</code> nor <code>ALTER</code> for the database, nor
<code>CREATE USER</code>/<code>ALTER USER</code> for the account, records what is on
the server in status and sets <code>status.adopted: true</code>. For a
<code>DatabaseUser</code>, grants are then reconciled to
<code>spec.databasePermissions</code> as usual (declared grants applied, undeclared
database-level grants revoked), and the password is not changed until the
password Secret's version changes. A reservation written ahead of time by an
<code>OwnershipGrant</code> works the same way: it is a signed
<strong>reservation</strong> that authorizes exactly one namespace to adopt or
create that name. A hand-inserted <code>ts:</code> row does not authorize
anything — it is untrusted and blocks the name.

To release a name entirely, move it to another namespace, or authorize brownfield
adoption of an existing schema or account, an administrator applies an
<code>OwnershipGrant</code>, or releases the row directly: see
<a href="#ownership-ledger-administration">Ownership ledger
administration</a>. There is deliberately no operator flag to release names on
finalize — removing the tombstone on delete would hand the name straight to the
next namespace that asks for it.

A name stays with the resource it is recorded for while that resource exists,
even if the database or account is dropped on the server by hand: only its
owner makes it again, and another resource cannot create or rename to it. It is
reported as any database or account of another owner is. A leftover row —
including one left by an abandoned deletion — keeps the name for the namespace
recorded in it: only a resource of that namespace may resume it, or an
administrator may release the row (see <a href="#ownership-ledger-administration">Ownership
ledger administration</a>). Owners are looked for in the operator's own cluster
only, so this does not keep a name from the operator of another cluster using
the same server.

<p><strong>Cluster identity.</strong> The cluster id comes from
<code>--cluster-id</code> when set (at most 36 characters; a UUID is typical),
and otherwise from the UID of the <code>kube-system</code> namespace, read once
at startup. A rebuilt cluster has a new <code>kube-system</code> UID, so pass
<code>--cluster-id</code> with the old value to reclaim its rows. The signing
key is separate: restore the key Secret (or KMS key, later) and keep the old
<code>--cluster-id</code>, and the rebuilt cluster owns its rows again with no
grant; an <code>AdminConnection</code> may be re-created freely, since the
server identity in the signature is its namespace/name, not its UID. Do not
hand-edit a row's <code>cluster_id</code> in SQL: the signature covers it, so
the row becomes untrusted. Legacy rows written before signing carry no
signature, so they are unsigned and untrusted: they block their name and
are not stamped or adopted as-is; delete the row and authorize the name
again with an <code>OwnershipGrant</code>.</p>

If the operator cannot tell whether the owner still exists, as when its
namespace is not watched, the name is not taken and
<code>status.message</code> says so. An administrator frees it in one of two
ways: add the owner's namespace to <code>--watch-namespaces</code>, so that the
operator can look; or, knowing the owner is gone, remove the rows for the name
from the server:

<pre>
SELECT * FROM zz_dba_operator.managed_databases WHERE database_name = 'mydb' AND cluster_id = '&lt;cluster_id&gt;';
DELETE FROM zz_dba_operator.managed_databases WHERE database_name = 'mydb' AND cluster_id = '&lt;cluster_id&gt;';

SELECT * FROM zz_dba_operator.managed_users WHERE username = 'myuser' AND cluster_id = '&lt;cluster_id&gt;';
DELETE FROM zz_dba_operator.managed_users WHERE username = 'myuser' AND cluster_id = '&lt;cluster_id&gt;';
</pre>

Always include <code>cluster_id</code>: on a server shared by several operators, a
statement without it can match and remove another cluster's rows for the same
name.
#### Ownership ledger administration

Three administrator procedures — adopting existing schemas/accounts, moving a
name between namespaces, and releasing a name — are in the
[Operations Guide](docs/OPERATIONS.md#ownership-ledger-administration), along
with the `cluster_id` and tombstone-key rules every statement must follow.

### Database

Once you have an <code>AdminConnection</code> resource, you can create a
<code>Database</code> resource. Creating a new <code>Database</code> resource effectively
triggers a <code>CREATE DATABASE</code> against the server to match the
specification in your custom resource.

Sample:

<pre>
apiVersion: mysql.apps.cuppett.dev/v2alpha1
kind: Database
metadata:
  name: mydb
  namespace: customer-ns
spec:
  adminConnection:
    namespace: mysql-dba-operator-admin /* Optional: the object's namespace (default) or the admin namespace */
    name: db1
  name: mydb
  characterSet: utf8mb4       /* Optional, see below */
  collate: utf8mb4_general_ci /* Optional, see below */
  reclaimPolicy:             /* Optional: data and/or binding, Retain or Delete */
    data: Delete
</pre>

Either of <code>characterSet</code> and <code>collate</code> may be given
alone: a character set takes its default collation, and a collation takes the
character set it belongs to. With neither, the database is created with the
server's defaults.

Modifications to <code>characterSet</code> or <code>collate</code> trigger changes to the
database defaults. Removing both from a <code>Database</code> that had one
applied puts the server's defaults back; one that never had either is left as
it is. Updates to <code>name</code> are rejected at admission by a CEL
immutability rule in the CustomResourceDefinition schema; the name is
also pattern-constrained (no <code>? % * : | &lt; &gt; . \\</code>, no backtick).

As an alternative to <code>name</code>, set <code>baseName</code> (at most 53
characters, the same pattern rules) instead. The operator derives the full
database name as <code>baseName</code>, a dash, and a 10-character suffix from
the resource's UID, and reports it in <code>status.name</code> and in the
output ConfigMap. Exactly one of <code>name</code> and <code>baseName</code>
must be set, and the choice cannot change. The suffix is derived, not
stored, so the name is the same after an operator restart or a failed status
write, and two resources with the same <code>baseName</code> — in the same
or different namespaces, on the same server — get different names.
<code>baseName</code> is immutable: there is no rename. Deleting and
recreating the resource derives a new name from its new UID; the old name's
tombstone is not claimed by the new resource. If the derived name already
exists on the server and is not this resource's, reconciliation refuses and
leaves the existing database alone. Explicit <code>name</code> behaves exactly
as before.

The character set/collation combination itself is validated by the
operator against the capabilities reported by the admin connection and
surfaced as the <code>Valid</code> status condition, with reasons such as
<code>CharsetNotSupported</code>, <code>CollationNotSupported</code> and
<code>CollationNotDefault</code>.

<code>reclaimPolicy</code> (optional) says what happens to this database when
the resource is deleted, split into two independent axes: <code>data</code>
(<code>Delete</code> drops the database and its database-level grants,
<code>Retain</code> leaves it in place) and <code>binding</code>
(<code>Retain</code> leaves a tombstone keeping the name bound to this
namespace, <code>Delete</code> writes no tombstone and frees the name for any
cluster and namespace). Each axis defaults to the <code>AdminConnection</code>'s
<code>defaultReclaimPolicy</code>, then to <code>Delete</code>. The policy
is mutable and only takes effect at deletion time.

### DatabaseUser

Finally, you can create a <code>DatabaseUser</code> resource to programmatically
create users and control a few attributes and permissions for the user.
This object drives <code>CREATE USER</code>, <code>ALTER USER</code> and
<code>RENAME USER</code> operations within the database — renaming the user
in the spec renames it on the server.

If it cannot be told which account on the server is the resource's, the
operator changes nothing. <code>status.message</code> says what an administrator
has to do, and <code>PermissionsGranted</code> is <code>False</code> with reason
<code>AccountUnclear</code>. This happens when, after an interrupted rename,
accounts with both the old and the new name exist, or when the recorded
account is gone and an unrecorded one has the name in <code>spec.username</code>.

Sample:

<pre>
apiVersion: mysql.apps.cuppett.dev/v2alpha1
kind: DatabaseUser
metadata:
  name: cuppett
  namespace: customer-ns
spec:
  adminConnection:
    namespace: mysql-dba-operator-admin /* Optional: the object's namespace (default) or the admin namespace */
    name: db1
  username: cuppett
  authentication:
    secretRef:
      name: db-password
      key: password
    generate:            /* Optional password generation policy */
      length: 20
  tlsOptions:
    required: none       /* none (default) or required */
  databasePermissions:
  - name: mydb
    grants:
    - SELECT
    - INSERT
    - UPDATE
    - DELETE
</pre>

<code>host</code> is the host part of the account, as in
<code>'username'@'host'</code>. It defaults to <code>%</code> (any host), and
may be a pattern using the server's wildcards, e.g. <code>10.244.%</code> for
a pod CIDR. It is immutable: changing it is rejected, and deleting and
recreating the resource is the way to change it. The account's identity is
the <code>(username, host)</code> pair — two resources may use the same
username at different hosts, and grants, ownership and deletion are all
scoped to the pair. The ledger's <code>managed_users</code> table records
<code>host</code> alongside <code>username</code>.

As an alternative to <code>username</code>, set <code>baseName</code> (at
most 21 characters, letters, numbers, underscore and dash). The operator
derives the full username as <code>baseName</code>, a dash, and a
10-character suffix from the resource's UID, and reports it in
<code>status.username</code>. Exactly one of <code>username</code> and
<code>baseName</code> must be set, and the choice cannot change.
<code>baseName</code> is immutable: changing it is rejected, not a rename,
and deleting and recreating the resource derives a new name. The derived
name is used for grants and deletion exactly as an explicit
<code>username</code> is, and a derived name already taken by an account the
operator does not own is refused without touching it.

<code>databasePermissions</code> is a list of <code>Database</code> object names in the
cluster (not names in the database server). This allows for maintaining
correct constraints and permission controls via both systems
(Kubernetes and MySQL). Grant tokens are CEL-validated privilege names
in upper case; use <code>ALL</code> to grant everything on a database.

Grants apply only to the named database. The operator keeps the
database-level grants of each user it manages equal to
<code>databasePermissions</code>: missing privileges are granted and other
database-level entries are revoked, including ones added by hand. An
entry is granted only when its <code>Database</code> uses the same
<code>AdminConnection</code> as the user, its database exists on the server,
and the database belongs to that <code>Database</code> object. Otherwise the
<code>PermissionsGranted</code> condition is <code>False</code> with the
reason, and the grant is made once it can be. A change made on the server
itself is put right at the next <a href="#changes-made-on-the-server">check</a>.

Database-level <code>GRANT</code> treats <code>&#95;</code> and <code>%</code> as
wildcards, so the operator escapes them (and <code>\\</code>), except on MySQL
servers with <code>partial_revokes=ON</code>, which read names literally. The
server limits the escaped name to 64 characters. A database whose name length
plus its number of <code>&#95;</code> characters is more than 64 cannot be granted
for it alone on a server without <code>partial_revokes</code>, and reports
<code>DatabaseNameTooLong</code>.

<code>reclaimPolicy</code> (optional) works as it does on
<code>Database</code>: <code>data</code> (<code>Delete</code> drops the
account on deletion, <code>Retain</code> leaves it, with its password and
grants, in place) and <code>binding</code> (<code>Retain</code> leaves a
tombstone bound to this namespace, <code>Delete</code> frees the name for
any cluster and namespace), defaulting to the <code>AdminConnection</code>'s
<code>defaultReclaimPolicy</code>, then to <code>Delete</code> on both axes.
On an adopted account, the password is not reset until the referenced Secret changes
after adoption, and <code>databasePermissions</code> are reconciled on adoption
as usual (undeclared database-level grants are revoked).

<code>tlsOptions.required</code> applies with or without
<code>authentication</code>. Removing <code>tlsOptions</code> sets an account
that was required to use TLS through it back to <code>none</code>. An account
whose requirement was never set through it is left as it is.

<code>authentication</code> configures how the user authenticates:

* **An account is created only with a way to authenticate:** a
  <code>secretRef</code>, or a <code>plugin</code> which needs no password held
  by the server (such as <code>unix_socket</code> or <code>auth_socket</code>).
  Otherwise the user reports <code>Valid=False</code> with reason
  <code>AuthenticationMissing</code>. The server's own password plugins
  (<code>mysql_native_password</code>, <code>mysql_old_password</code>,
  <code>caching_sha2_password</code>, <code>sha256_password</code>,
  <code>ed25519</code>, <code>parsec</code>) need a <code>secretRef</code>. A
  plugin not in this list is allowed. An account that already exists is left
  as it is, with its password and its grants, when the spec no longer says how
  it authenticates, and it is not made again without one if it is dropped.
* <code>secretRef</code> references a <code>v1.Secret</code> key holding the **plaintext**
  password. Provisioning pre-hashed auth strings — a v1alpha1 feature
  that relied on deprecated server syntax — is no longer supported.
* <code>plugin</code> selects the authentication plugin (e.g.
  <code>mysql_native_password</code>, <code>caching_sha2_password</code>); when empty, the
  server default is used. The value is shape-validated at admission;
  a plugin the server does not support fails when the change is applied
  and the operator retries with the error recorded. It works together with
  <code>secretRef</code> on both MySQL and MariaDB; on MariaDB the plugin
  must be one that accepts a password, such as
  <code>mysql_native_password</code>, <code>ed25519</code> or
  <code>parsec</code>.
* <code>generate</code> describes the password generation policy used when the
  referenced secret does not exist yet: <code>length</code> (8-128, default 20)
  and optional counts for special, numeric and uppercase characters
  (omit a count to default to one; zero is a valid, explicit choice).

#### Password Secrets

The Secret is in the <code>DatabaseUser</code>'s namespace.

* **A Secret you supply is only read.** The operator never changes its data,
  labels or owner references. A change to it is applied to the account, for
  every <code>DatabaseUser</code> that names it, as is a change of
  <code>secretRef</code> to another Secret or key.
* **A Secret that does not exist yet is generated**, per the
  <code>generate</code> policy (or 24 characters when it is unset). The
  <code>DatabaseUser</code> owns it from its creation, so it is removed with
  the user.
* **A Secret that goes missing after its password was applied** is replaced
  only if <code>generate</code> is set. Otherwise the account and its password
  are left as they are, the user reports <code>Valid=False</code> with reason
  <code>SecretNotFound</code>, and the Secret is applied when it returns.
* **A missing key or an empty value** is not applied: the user reports
  <code>Valid=False</code> with reason <code>PasswordMissing</code>, and no
  account is created without a password.

Administrators can also spot refusals without reading operator logs: a
DatabaseUser (or Database) in a namespace not permitted by its
AdminConnection reports <code>Valid=False</code> with reason
<code>NamespaceNotPermitted</code>. The condition is removed once the
namespace is permitted.

The operator does not log the statements it runs. A failure is logged with
the operation (<code>create user</code>, <code>rename user</code> and so on), the
resource, the host and the server's error number. The server's error message
can quote a statement, so it is left out for any operation that may carry
credentials, such as <code>create user</code> and <code>alter user</code>; look the
number up in the server's error reference, or in the server's own log.

### OwnershipGrant

An <code>OwnershipGrant</code> is a cluster-scoped, immutable, one-shot
authorization for a ledger row the operator did not write itself. Only people
holding the <code>ownershipgrant-admin-role</code> ClusterRole may create one;
the operator can only read grants and update their status. A grant names an
<code>AdminConnection</code> through <code>serverRef</code>, a target
<code>namespace</code> (which the connection must permit), a
<code>resource</code> (<code>Database</code> or <code>DatabaseUser</code>), and an
<code>action</code>:

* <code>Adopt</code> requires a <code>name</code>. It applies only when the
  ledger holds no row for that name, in any cluster. It writes a signed
  <code>ts:</code> reservation bound to the namespace, and the tenant's
  <code>Database</code> or <code>DatabaseUser</code> then adopts through the
  ordinary observe-first path.
* <code>Takeover</code> requires a <code>sourceCluster</code>. With a
  <code>name</code> it takes over that cluster's row for the name; with no
  <code>name</code> it takes over every row of that cluster in the namespace.
  It applies only once a foreign owner row's real <code>lease_until</code> is
  at or before the server's clock; a foreign owner row with no lease
  (the epoch sentinel) pends until it is deleted and re-granted with
  <code>Adopt</code>, while a foreign <code>ts:</code> row needs no lease.
  A grant is the only way a foreign row is ever deleted.

A grant that applies writes its signed reservation and sets the
<code>Applied</code> condition to <code>True</code>, recording the rows it
wrote in <code>status.rows</code>; it never fires again. One that cannot
apply yet stays <code>Applied=False</code> with reason <code>Pending</code> and
the reason in <code>status.message</code>, and is rechecked; deleting the
grant disarms it. A grant never authorizes anything a <code>Database</code> or
<code>DatabaseUser</code> could do on its own — the adoption still runs
observe-first. See <a href="docs/OPERATIONS.md">Operations Guide</a> §1 for
the adoption and takeover procedures.

### Deletion

Deleting a Database drops its database under the <code>Delete</code> reclaim
policy (the default unless set to <code>Retain</code>, including via the
AdminConnection) and leaves it in place under <code>Retain</code>; deleting a
DatabaseUser likewise drops the account named in <code>status.username</code>
only under <code>Delete</code>. Under either policy a tombstone row is left
behind binding the name to this namespace. These rules apply to each:

| At deletion | Result |
|-------------|--------|
| The AdminConnection does not exist, or the namespace is not permitted to use it | The resource is removed; nothing is dropped, and no tombstone is written |
| The database or user is not recorded as belonging to this resource | The resource is removed; nothing is dropped and no tombstone is written (a name only noted by an interrupted create/rename is cleaned up under Delete) |
| Under <code>Retain</code>, the schema or account survives on the server | The resource is removed after writing the tombstone; its data, password and grants are left as they are |
| The server is unreachable, its credentials cannot be read, or a query fails (including the DROP or the ledger write) | The resource stays, and the operator retries |

If a server is gone for good, delete its AdminConnection to release the
resources that refer to it. A DatabaseUser reporting <code>AccountUnclear</code>
also stays until an administrator has resolved it.

Dropping a database also removes every database-level grant on it, including
grants made outside the operator, so that a later database of the same name
starts with none.

## Changes made on the server

About every 10 minutes the operator checks each resource against its server
and puts right what differs. For example:

* a database-level privilege added by hand is removed, and one revoked by hand
  is granted again;
* an account dropped by hand is made again, with the password from its Secret;
* a database dropped by hand while its <code>Database</code> still exists is
  created again, **empty**;
* a database's character set or collation changed by hand is put back, where
  its <code>Database</code> gives either.

It does **not** notice a password changed by hand, since only the Secret's
version is compared, or a TLS requirement changed by hand. An authentication
plugin changed by hand is put back only if
<code>spec.authentication.plugin</code> names one, and the password with it.

A server that stops answering is reported in the status of its
<code>AdminConnection</code> at the next check. A pass that fails is retried
after increasing delays, never more than 10 minutes apart.

### Time limits

Everything the operator asks of a server has a time limit:

| What | Limit |
|------|-------|
| Connecting, including setting up the control database | 15 seconds in all |
| A statement | 30 seconds |
| <code>DROP DATABASE</code> and <code>ALTER DATABASE</code>, which can rightly take long | 5 minutes |

A statement that runs out of time may still be carried out, and a later pass
finds out what happened. Then, as after a failed connection, the operator sends
that server nothing for 30 seconds, unless the <code>AdminConnection</code>'s
endpoint or credentials change.

Each controller works on one resource at a time, so while a server is being
waited for, resources on other servers wait too, and **several servers that do
not answer add up**. Give permission to create <code>AdminConnection</code>
resources only to those trusted with the operator's time, or leave their
namespaces out of <code>--watch-namespaces</code>.

## Namespaces

A <code>Database</code> or <code>DatabaseUser</code> uses an
<code>AdminConnection</code> in its own namespace, or one in the **admin
namespace** that lists it in <code>allowedNamespaces</code>. A reference to any
other namespace is refused.

| Flag | Meaning |
|------|---------|
| <code>--admin-namespace</code> | The admin namespace. Required: a configuration error without it, when not a DNS-1123 label, or when it names the operator's own namespace. The operator's own namespace comes only from the <code>NAMESPACE</code> variable the deployment sets through the Downward API; the service account namespace file is never read. <code>config/default</code> passes <code>mysql-dba-operator-admin</code>. |
| <code>--watch-namespaces</code> | Comma separated namespaces to serve. Empty (the default) means all namespaces <strong>except</strong> the operator's own namespace. The admin namespace is always included. Must not name the operator's own namespace (<code>NAMESPACE</code>): doing so is a configuration error, never an entry to drop and continue with. |

On any namespace configuration error — missing or invalid <code>NAMESPACE</code> or
<code>--admin-namespace</code>, equal admin and operator namespaces, or an invalid
<code>--watch-namespaces</code> list (an empty entry, a non-label name, or the operator's
own namespace) — the operator does <strong>not</strong> exit. It logs every problem at
once and starts with <strong>no controllers and no watches</strong>. Liveness stays 200 at
<code>/healthz/live</code>, while <code>/readyz</code> and aggregated <code>/healthz</code>
return 500, so the pod stays Running/NotReady for log and status review rather than
crash-looping. It begins reconciling only once the configuration is fixed and the
process restarts.

The operator's own namespace contributes no objects to the cache or
reconciliation: in watch-all mode every all-namespace informer filters it out
with <code>metadata.namespace!=&lt;operator&gt;</code>, and the operator-namespace
informer carries a label selector that matches nothing. In scoped mode it is
simply not in the watched set.

[Running on a shared cluster](docs/shared-clusters.md) covers who should be
able to do what, prefix patterns, restricting the operator's egress, and two
installable examples:
[a shared cluster](config/examples/shared-cluster/) and
[permissions bound namespace by namespace](config/examples/namespaced-install/).
Both use the default install's admin namespace.

## Secrets and permissions

### How Secrets are read

* A Secret is **read from the API server by name** when it is needed, and not
  kept. No Secret is ever listed to find one.
* To notice changes, the operator **watches the metadata** of Secrets
  (<code>PartialObjectMetadata</code>), in every namespace except its own, or
  only in the watched and admin namespaces when <code>--watch-namespaces</code>
  is set.
* **What is cached**, for every Secret in those namespaces, is its metadata
  without annotations, labels or managedFields: chiefly its name, namespace,
  UID and resourceVersion. Those three are removed as they can repeat a
  Secret's contents (client-side apply records them in an annotation). The API
  server still sends them with the metadata, so they pass through the
  operator's memory.

Kubernetes RBAC cannot limit <code>get</code>, <code>list</code> or
<code>watch</code> to the Secrets an application names, so the operator can
read every Secret in the namespaces its role is bound in. To narrow that, set
<code>--watch-namespaces</code> and bind the role in those namespaces and the
admin namespace only.

### What the operator does with Secrets

| Secret | Named by | Operations |
|--------|----------|------------|
| Administrator credentials (input) | <code>AdminConnection</code> <code>adminUser</code>, <code>adminPassword</code> | get, list, watch |
| Supplied password (input) | <code>DatabaseUser</code> <code>authentication.secretRef</code> | get, list, watch |
| Generated password (output) | the same, when it does not exist | create, then as a supplied one |

It never updates, patches or deletes a Secret. A generated one is removed by
Kubernetes garbage collection with its <code>DatabaseUser</code>.

### Roles

| ClusterRole | Contents |
|-------------|----------|
| <code>manager-role</code> | Secrets: get, list, watch, create. <code>adminconnections</code>: get, list, watch. <code>databases</code>, <code>databaseusers</code>: get, list, watch, update. Their status subresources and <code>databaseusers/finalizers</code>: update. <code>ownershipgrants</code>: get, list, watch; its status subresource: update. |
| <code>metrics-auth-role</code> | <code>tokenreviews</code>, <code>subjectaccessreviews</code>: create, for the metrics endpoint. |

<code>manager-role</code> holds namespaced permissions plus the cluster-scoped
<code>OwnershipGrant</code> reads and status update, so the admin and each
watched namespace bind it by <code>RoleBinding</code> (with a cluster-wide
<code>ClusterRoleBinding</code> for <code>OwnershipGrant</code>, which is
cluster-scoped) in place of the default <code>ClusterRoleBinding</code>. Create a namespace's binding
before adding it to <code>--watch-namespaces</code>: without access to every
namespace it watches, the cache fails to sync and the manager fails to start.
<code>metrics-auth-role</code> stays bound cluster-wide. For leader election the
operator also has a <code>Role</code> in its own namespace, for Leases and
events.

For people there are <code>adminconnection-editor-role</code>,
<code>app-team-role</code>, <code>viewer-role</code> and
<code>ownershipgrant-admin-role</code> (the only role that can create
<code>OwnershipGrant</code>s), none of which is
<a href="docs/shared-clusters.md#roles-for-people">bound by the install</a>.

## Changes since v0.3.0

* <code>--admin-namespace</code> is required, and must not be the operator's own
  namespace.
* <code>--watch-namespaces</code> must not name the operator's own namespace:
  doing so is a configuration error, not an entry that is dropped.
* The operator's own namespace, from <code>NAMESPACE</code> set through the
  Downward API, contributes no objects to the cache, watches or reconciliation,
  even when watching all namespaces.
* On any namespace configuration error (missing or invalid <code>NAMESPACE</code>
  or <code>--admin-namespace</code>, equal admin and operator namespaces, or
  <code>--watch-namespaces</code> naming the operator's namespace) the operator
  does not exit. It runs with no controllers and no watches, stays live at
  <code>/healthz/live</code>, and reports NotReady at <code>/readyz</code> and
  <code>/healthz</code>.
* The service account namespace file is no longer read.

## Changes in v0.3.0

* An <code>AdminConnection</code> is shared only from the admin namespace;
  references to any third namespace are refused.
* <code>--admin-namespace</code> and <code>--watch-namespaces</code> are new.
* The default install creates <code>mysql-dba-operator-admin</code> and makes it
  the admin namespace, apart from the operator's own. Move central
  <code>AdminConnection</code>s and their Secrets there and update the references
  to them, or set <code>--admin-namespace</code> to where they are. An overlay
  which sets <code>namespace:</code> now builds on <code>config/operator</code>.
* A prefix pattern in <code>allowedNamespaces</code> may end in a dash, as
  <code>team-a-*</code> does.
* A password Secret you supply is only read, and is no longer deleted with its
  <code>DatabaseUser</code>.
* A Secret that goes missing after its password was applied is replaced only if
  <code>generate</code> is set.
* An empty password is refused, and no account is created without one.
* A <code>DatabaseUser</code> with no <code>authentication</code>, or with a
  password plugin such as <code>caching_sha2_password</code> and no
  <code>secretRef</code>, is refused until it has one; an existing account is
  left as it is.
* While its resource exists, the resource recorded as owning a database or
  account name keeps it, and another resource naming it is refused.
* Grants apply only to the named database. Each account's database-level grants
  are kept equal to <code>databasePermissions</code>, so others are revoked;
  table and server-wide grants are left alone.
* A grant needs a <code>Database</code> that uses the same
  <code>AdminConnection</code> as the <code>DatabaseUser</code>.
* A database whose escaped name is over 64 characters cannot be granted.
* Deleting a resource waits while its server cannot be reached or the drop
  fails; delete the <code>AdminConnection</code> to release it.
* <code>tlsOptions</code> applies with or without
  <code>authentication</code>.
* <code>characterSet</code> and <code>collate</code> may each be given alone, and
  removing both restores the server's defaults.
* Every resource is checked against its server about every 10 minutes.
* The operator waits at most 15s to connect, 30s for a statement and 5m for
  DROP or ALTER DATABASE, and leaves a server that did not answer alone for 30s.
* The operator turns <code>NO_BACKSLASH_ESCAPES</code> off in its sessions and
  refuses a connection that does not keep its settings.
* Statements are not logged, and <code>status.grants</code> omits the
  authentication part of a grant.
* After an interrupted rename that left both names in place, the user reports
  <code>AccountUnclear</code> until an administrator drops one.
* The operator's RBAC is narrower, with the metrics permissions in
  <code>metrics-auth-role</code> and no ConfigMap access for leader election.
* The metrics Service now selects the manager's pods.
* <code>database-editor-role</code> and <code>databaseuser-editor-role</code> are
  replaced by <code>app-team-role</code>; <code>adminconnection-viewer-role</code>,
  <code>database-viewer-role</code> and <code>databaseuser-viewer-role</code> by
  <code>viewer-role</code>.
* <code>\\</code> is no longer accepted in database names.

## Development & Testing

### Prerequisites

* [Kubebuilder](https://book.kubebuilder.io/quick-setup.html) (scaffold/CLI, v4+)
* [Kustomize](https://kubectl.docs.kubernetes.io/installation/kustomize/)
* [Testcontainers for Go](https://golang.testcontainers.org/)
* [Docker](https://docs.docker.com/get-docker/) -or- [Podman](https://podman.io/getting-started/installation) (rootless works; the suite sets
  <code>DOCKER_HOST</code> to the podman socket)

### Testing

Ensure you've installed the prerequisites above.

```bash
make test
```

The suite runs against envtest (Kubernetes 1.37 assets) plus a real
MySQL/MariaDB container via testcontainers. Set <code>MYSQL_IMAGE</code> to run
it against a different server image; CI covers the LTS lines
(MariaDB 10.11/11.4/11.8/12.3, MySQL 8.4/9.7) against envtest 1.36 and 1.37.

An end-to-end suite runs the built image on a Kind cluster with an in-cluster
MariaDB server:

```bash
make test-e2e
```

Code style, API conformance to the OpenShift conventions, and the linter
configuration are gated in-repo:

```bash
make lint-config lint lint-api
```

See [AGENTS.md](AGENTS.md) for the full command list and the invariants a change
must not break.

### Lineage

Operator originally built using [Operator SDK 1.3.0](https://v1-3-x.sdk.operatorframework.io/) and
maintained on Operator SDK scaffolding through 1.32.0.<br />
Operator currently built using [Kubebuilder v4](https://book.kubebuilder.io/)
with Go 1.27, Kubernetes 1.37 and controller-runtime v0.25 —
see [docs/api-review/v2alpha1-proposal.md](docs/api-review/v2alpha1-proposal.md)
for the API modernization plan and
[docs/api-review/v1alpha1-findings.txt](docs/api-review/v1alpha1-findings.txt)
for the recorded findings that drove the v2alpha1 redesign.
