# Operations Guide

Day-to-day administration of `mysql-dba-operator`: the ownership ledger on the
server, the procedures that change it, and what the operator keeps in sync.

Installation lives in [INSTALL.md](INSTALL.md); the API reference and the
resource-by-resource description are in the [README](../README.md).

## Ownership ledger administration

Three procedures let an administrator adopt existing schemas/accounts, move a
name to another namespace, or release a name. Adopting and moving are
`OwnershipGrant` objects (the only authorization the operator accepts for
admitting a row it did not write; see §1 and §2). Releasing a name still runs
SQL against `zz_dba_operator` with the server's administrative credentials.
Scope every statement that targets a name by `cluster_id` as well as the row
key: on a server shared by several operators, an unscoped statement can match or
remove another cluster's rows for the same name.

`cluster_id` is the operator's cluster identity: the value of the
`--cluster-id` flag when set, and otherwise the UID of the
`kube-system` namespace. Confirm it by looking at any row the operator
wrote:

```
SELECT DISTINCT cluster_id FROM zz_dba_operator.managed_databases;
```

Every tombstone and reservation row has the deterministic primary key
`orm.TombstoneKey(cluster_id, name)` — `"ts:"` followed by the
first 33 hex characters of the SHA-256 of `cluster_id + "/" + name`
(`database_name` for `managed_databases`, `username@<host>` for
`managed_users`, per `orm.TombstoneUserKey`; grants use host `%` only, so
the user formula is `cluster_id + "/" + username + "@%"`). You can
compute it directly in MySQL/MariaDB with
`CONCAT('ts:', LEFT(SHA2('<cluster_id>/<name>', 256), 33))`.

All three procedures act on rows keyed by `uuid` **and**
`cluster_id`. Only rows whose `uuid` begins with
`ts:` are tombstones/reservations: a row whose `uuid` is a
Kubernetes resource UID is a **claimed owner row** and must never be
re-pointed or deleted by hand.

### 1. Brownfield adoption (#226)

> **Ledger signing (#217).** A hand-inserted `ts:` row is **no
> longer an authorization**: every ledger row the operator acts on must
> carry a signature written by the operator, and an untrusted row of this
> cluster blocks the name (no CREATE, ADOPT, ALTER, RENAME or DROP) and
> sets the `LedgerVerifiable` condition on the AdminConnection. Delete
> any unsigned hand-inserted rows by hand. The reservation procedure below
> therefore no longer works; brownfield adoption goes through an
> `OwnershipGrant`, which writes a signed reservation. Tombstones the
> operator itself writes on delete are signed, so recreating in the same
> namespace still claims them.

To let a tenant adopt an existing database or account, create an
`OwnershipGrant` with `action: Adopt`, bound to the target namespace
**before** creating its `Database` or `DatabaseUser`. The grant is
cluster-scoped, its spec is immutable, and only the
`ownershipgrant-admin-role` ClusterRole may create it:

```
apiVersion: mysql.apps.cuppett.dev/v2alpha1
kind: OwnershipGrant
metadata:
  name: adopt-appdb
spec:
  serverRef:
    namespace: mysql-dba-operator-admin
    name: db1
  namespace: tenant-c
  resource: Database
  name: appdb
  action: Adopt
```

For an account, set `resource: DatabaseUser` and `name` to the account
name on the server (the account's `username`; the host part is `%`).
The grant applies only when the ledger holds **no** row for the name in
any cluster: an own-cluster owner row, a foreign row, or an untrusted
row all leave the grant pending with the reason in `status.message`.
The namespace must be permitted by the `AdminConnection` named in
`serverRef`, as for any other use of it. When the grant applies, the
operator writes a signed `ts:` reservation (`grant_uid` set to the
grant's UID) and sets the `Applied` condition to `True`; it never
re-fires, and deleting the grant disarms it. A grant that cannot apply
yet stays pending (`Applied=False / Reason=Pending`) and is rechecked;
once the blocking row is gone it applies on its own.

Then create the `Database` or `DatabaseUser` in that namespace
(`tenant-c`), naming that database or account. Until the grant applies,
an existing object is refused and left untouched — nothing in the
tenant's own manifest can authorize adoption.

**Taking over another cluster's rows.** When a server is shared, an
`OwnershipGrant` with `action: Takeover` and `sourceCluster` set to the
source cluster's id takes over that cluster's rows for a name in the
grant's namespace: the grant deletes the source cluster's row(s) and
writes its own signed `ts:` reservation, after which the tenant adopts as
above. Only rows whose `cluster_id` is `sourceCluster` are ever deleted
— the grant's sole privilege — and only once their `lease_until` is at
or before the server's `UTC_TIMESTAMP(3)`; a trusted own-cluster row is never
replaced, and rows of other clusters are never touched (they still bind
the name by the ordinary claim rules). Omit `name` to take over every
row of `sourceCluster` in the namespace, owner rows and `ts:` rows
alike. A grant that is not yet eligible stays pending and rechecks;
delete the grant to disarm it.

Prefer a **named** grant. A namespace-wide `Takeover` signs
reservations for whatever names unverified source rows carry, so a
row an SQL principal planted in the namespace while the grant is
pending becomes a reservation the operator wrote. `status.rows` lists
only the reservation hashes, so audit what a namespace-wide grant did
from the ledger, not from the grant's status.

The lease guard distinguishes the row kind. A foreign **owner/intent**
row (`uuid`, `cr:`, `rn:`) is takeable only if it carries a **real**
lease (not zero, not the epoch sentinel) and that lease has expired
against the server's clock. A foreign owner row with **no** lease —
written before leases existed — stays pending, untouched, with a
"predates leases" message: delete the row by hand and use an `Adopt`
grant instead. A foreign **`ts:`** row stays takeable without a lease,
since reservations never carry one.

**Promotion / disaster recovery.** To move ownership from a source
cluster that is going away, stop the source cluster's operator first,
then wait out its leases, then create the `Takeover` grant: a live
source operator keeps renewing its owner rows, so the grant would
stay pending while it runs. The wait is bounded by the source cluster's
`leaseTimeout`, and that setting is the **owner's** — it is read from
the `AdminConnection` on the source cluster, not from the taking
cluster's. Lowering `leaseTimeout` on the source cluster's `AdminConnection`
**does not shorten leases already stamped**: rows keep the `lease_until`
they were written with (`server UTC_TIMESTAMP(3) + leaseTimeout` at write time), and
the renewal loop compares the *remaining* lease against half the **new**
timeout, so a lowered value only shortens leases stamped after the change.
Pre-flight for a fast promotion is therefore either to lower `leaseTimeout`
on the source cluster's `AdminConnection` well ahead of time — long enough
for the source's rows to be renewed under the new value — or, once the
source operator has stopped, to wait out the existing lease or delete the
source rows (a deleted row makes the name free for a fresh `Adopt`). The
lease never gates a fresh `Adopt`: if the row is deleted
(or the server has no row for the name), `Adopt` applies at once.
Restoring the signing key and the ledger together makes a rebuilt
cluster the same signer again — its rows verify and it owns them with
no grant at all. Keep passing the old `--cluster-id` (a rebuild changes
the `kube-system` UID it would otherwise default to). The server identity
in the signature is the `AdminConnection`'s namespace/name, so an
`AdminConnection` may be deleted and re-created freely without orphaning
the rows it wrote. One `AdminConnection` per managed server is the
supported topology: a second `AdminConnection` to the same server, under
a different namespace/name, does **not** see the first one's rows as
another server's — both share the cluster's `cluster_id`, so each
reports the other's rows as untrusted-own (the payload's server identity
differs) and neither may own them. Do not delete healthy rows to clear
the resulting `LedgerVerifiable` condition; use one `AdminConnection`
per server.

What happens on adoption:

* **Observe-first:** if the schema or account already exists, the
  operator runs no `CREATE` and no `ALTER` on it. A
  database keeps its current character set and collation, which are read into
  `status`; an account keeps its password and authentication plugin.
  If the schema or account does not exist yet, it is created normally.
* **Reclaim defaults:** an adopted object has
  `status.adopted: true` and resolves its reclaim policy like
  any other object — `spec.reclaimPolicy`, then the
  `AdminConnection`'s `defaultReclaimPolicy`, then
  `Delete` on both axes — so set a policy explicitly to keep an
  adopted database or account on deletion.
* **Grants:** for an adopted `DatabaseUser`, the first
  `syncGrants` runs as it does for a created user: grants in
  `spec.databasePermissions` are applied, and database-level grants
  not declared there are revoked. Declare the grants you want the account to
  have in the spec when adopting. (Grants on a `Database` it adopts
  are not touched; only dropping a database removes its grants.)
* **Password:** an adopted account's password is not changed until
  the referenced Secret's `resourceVersion` changes after adoption
  (editing the Secret's data changes its `resourceVersion`).
* **Character set and collation drift:** after adoption the usual
  drift rules apply. A database whose `spec.characterSet` and
  `spec.collate` are both unset is left alone; setting either puts the
  declared pair in place.

A `Database` or `DatabaseUser` in any other namespace for
the same server name is refused.

### 2. Moving a name to another namespace (R5)

Names never move on their own. Move a name from `ns-a` to
`ns-b` in three steps:

1. Delete the source `Database` (or `DatabaseUser`) in
   `ns-a` and wait for its finalizer to finish (the object
   disappears). The finalizer leaves a tombstone row bound to
   `ns-a`. Under `Delete` the schema/account was also
   dropped; under `Retain` it survives on the server.
2. Remove the tombstone row and authorize the target namespace with
   an `Adopt` grant. A hand `UPDATE` of the tombstone's `namespace`
   breaks the row's signature, so the row must be deleted — scoped by
   `uuid` (the `ts:` key) **and** `cluster_id` — and replaced by the
   signed reservation a grant writes:

```
DELETE FROM zz_dba_operator.managed_databases
WHERE uuid = CONCAT('ts:', LEFT(SHA2(CONCAT('<cluster_id>', '/', 'appdb'), 256), 33))
  AND cluster_id = '<cluster_id>';

DELETE FROM zz_dba_operator.managed_users
WHERE uuid = CONCAT('ts:', LEFT(SHA2(CONCAT('<cluster_id>', '/', 'appuser', '@%'), 256), 33))
  AND cluster_id = '<cluster_id>';
```

(Run only the statement matching the kind being moved; `Rows matched:
1` is the expected count.) The user tombstone key hashes
`<cluster_id>/<username>@<host>` (`orm.TombstoneUserKey`); accounts are
granted at host `%` only, so the `@%` is part of the hash — without it the
statement matches nothing. Then create an `Adopt` grant as in §1 with
`namespace: ns-b` and `name` set to the **server-side schema or account
name** (the name in the ledger: `spec.name` of the `Database`, or
`spec.username` of the `DatabaseUser`), not the Kubernetes
`metadata.name`. The `WHERE uuid
= ...` clause above matches only a `ts:` tombstone key, never a
claimed row's UID `uuid`. Re-pointing a **claimed** row is invalid
and unsupported: its `uuid` stays the source resource's UID, so even
if its `namespace` column is changed, a new object in the target
namespace has a different UID and is refused over an existing
object. Never edit `uuid` on any row; complete step 1 (delete the
source object and wait for its finalizer) so a tombstone exists
first.

3. Create the `Database` (or `DatabaseUser`) in
   `ns-b` with that name, once the grant has applied. It claims the
   new reservation (a resource in `ns-a` can no longer take it). If
   the schema/account survived (`Retain`), the new object adopts it as
   described above; if it was dropped (`Delete`), the new object
   creates it fresh.

After the move, delete the source `OwnershipGrant` and the moved
resource's CR if the move was temporary, so no stale grant can fire
again. A replayed row — a once-valid signed row re-inserted after the
name has legitimately moved — is not limited to `ts:` reservations:
owner rows replay too, and the affected object may belong to another
namespace. A rename in the source namespace leaves no tombstone, so an
old owner row restored under its original namespace can point the
resource back at a name another namespace's resource now holds; the
operator then applies its grants to the wrong account and drops it on
delete. Remove the replayed row the same way as any unwanted row: the
scoped `DELETE` in step 2 above for a `ts:` row, or scoped by `uuid`
and the row's current `cluster_id` for an owner row (its `uuid` is the
resource's UID). Then restore the victim's ownership with an `Adopt`
grant for the victim's namespace and server-side name. Signatures
cannot tell a replay from an original; retired-row state in Kubernetes
is future work (see ADR-0023).

### 3. Releasing a name

To unbind a tombstoned name from its namespace so that no namespace owns it in
the ledger, delete **the tombstone row only**:

```
DELETE FROM zz_dba_operator.managed_databases
WHERE uuid = CONCAT('ts:', LEFT(SHA2(CONCAT('<cluster_id>', '/', 'appdb'), 256), 33))
  AND cluster_id = '<cluster_id>';

DELETE FROM zz_dba_operator.managed_users
WHERE uuid = CONCAT('ts:', LEFT(SHA2(CONCAT('<cluster_id>', '/', 'appuser', '@%'), 256), 33))
  AND cluster_id = '<cluster_id>';
```

Run only the statement for the kind you are releasing. This removes the ledger's
binding on the name; it does not drop a schema or account still on the server. If
one did survive (a `Retain` delete) and the tombstone is removed, a
tenant object alone still cannot adopt it — apply an `Adopt` grant (procedure
1) for whichever namespace is to have it. There is deliberately no
operator flag for releasing names or for restoring the old "delete the ledger
row on finalize" behaviour: that behaviour is what let a second namespace claim
a deleted tenant's name.

An abandoned resource — one deleted while its `AdminConnection` was
missing or not permitted — leaves its **owner row** behind (its
`uuid` is the resource's UID, not a `ts:` key), and that row
keeps the name for its namespace just as a tombstone does. Release it the same
way, by deleting that row with its `uuid` and `cluster_id`:

```
DELETE FROM zz_dba_operator.managed_databases
WHERE uuid = '<leftover resource UID>' AND cluster_id = '<cluster_id>';

DELETE FROM zz_dba_operator.managed_users
WHERE uuid = '<leftover resource UID>' AND cluster_id = '<cluster_id>';
```

This only unbinds the name; it does not drop a schema or account still on the
server.

### 4. A tampered owner row

A row whose signature no longer verifies — edited in SQL, or copied
from another server — blocks its resource: the reconcile fails closed
and the `LedgerVerifiable` condition on the `AdminConnection` reports
the row. If the resource is being deleted it stays stuck with its
finalizer, because the finalizer will not drop an object it cannot prove
is its own.

This is the one documented exception to the rule above that a claimed
owner row must never be deleted by hand: a tampered row can never
verify again, and the operator will not remove it on its own. Delete
the row, scoped by `uuid` and `cluster_id`, as in the abandoned-owner
case above. Use the `cluster_id` the row **currently** carries, not
the one it was written with: if the tampering edited `cluster_id`, a
`DELETE` scoped by the original value matches nothing. Read the row
first (`SELECT cluster_id FROM ... WHERE uuid = ...`) and delete with
the value now stored. The resource then needs an `Adopt` grant
(procedure 1) or re-creation: the database or account itself is untouched by the
deletion of its ledger row, and the operator re-records it only once
ownership is authorized again.

> **Two `AdminConnection`s to one server.** If a second
> `AdminConnection` to the same server, under a different namespace/name,
> reports the first one's rows as untrusted, that is expected and the
> rows are healthy: both share the cluster's `cluster_id`, so each
> sees the other's rows as untrusted-own. Do not delete them to clear
> the `LedgerVerifiable` condition — keep one `AdminConnection` per
> managed server.

