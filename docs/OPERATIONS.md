# Operations Guide

Day-to-day administration of `mysql-dba-operator`: the ownership ledger on the
server, the procedures that change it, and what the operator keeps in sync.

Installation lives in [INSTALL.md](INSTALL.md); the API reference and the
resource-by-resource description are in the [README](../README.md).

## Ownership ledger administration

Three procedures let an administrator adopt existing schemas/accounts, move a
name to another namespace, or release a name. Each runs SQL against
`zz_dba_operator` with the server's administrative credentials. Scope
every statement that targets a name by `cluster_id` as well as the row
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
(`database_name` for `managed_databases`, `username`
for `managed_users`). You can compute it directly in MySQL/MariaDB with
`CONCAT('ts:', LEFT(SHA2('<cluster_id>/<name>', 256), 33))`.

All three procedures act on rows keyed by `uuid` **and**
`cluster_id`. Only rows whose `uuid` begins with
`ts:` are tombstones/reservations: a row whose `uuid` is a
Kubernetes resource UID is a **claimed owner row** and must never be
re-pointed or deleted by hand.

### 1. Brownfield adoption (#226)

> **Ledger signing (#217, C1a).** A hand-inserted `ts:` row is **no
> longer an authorization**: every ledger row the operator acts on must
> carry a signature written by the operator, and an untrusted row of this
> cluster blocks the name (no CREATE, ADOPT, ALTER, RENAME or DROP) and
> sets the `LedgerVerifiable` condition on the AdminConnection. The
> reservation procedure below therefore no longer works; brownfield
> adoption returns via the `OwnershipGrant` resource (C1b), which writes
> a signed reservation. Tombstones the operator itself writes on delete
> are signed, so recreating in the same namespace still claims them.
> Until then, delete any unsigned hand-inserted rows by hand.

To let a tenant adopt an existing database or account, insert a reservation row
bound to the target namespace **before** creating its
`Database` or `DatabaseUser`:

```
-- For a Database named appdb (database_name is the name on the server):
INSERT INTO zz_dba_operator.managed_databases
  (uuid, cluster_id, namespace, name, database_name, created_at, updated_at)
VALUES
  (CONCAT('ts:', LEFT(SHA2(CONCAT('<cluster_id>', '/', 'appdb'), 256), 33)),
   '<cluster_id>', 'tenant-c', 'appdb', 'appdb', NOW(3), NOW(3));

-- For a DatabaseUser named appuser (username is the account name on the server):
INSERT INTO zz_dba_operator.managed_users
  (uuid, cluster_id, namespace, name, username, created_at, updated_at)
VALUES
  (CONCAT('ts:', LEFT(SHA2(CONCAT('<cluster_id>', '/', 'appuser'), 256), 33)),
   '<cluster_id>', 'tenant-c', 'appuser', 'appuser', NOW(3), NOW(3));
```

(`name` is the expected Kubernetes resource name; once claimed, the
owner row carries the real resource's name.)

Then create the `Database` or `DatabaseUser` in that
namespace (`tenant-c`), naming that database or account. Until the row
exists for its namespace, an existing object is refused and left untouched
(R1) — nothing in the tenant's own manifest can authorize adoption.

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
2. Re-point **only the tombstone row** to the target namespace.
   Match both `uuid` (the `ts:` key) and
   `cluster_id`:

```
UPDATE zz_dba_operator.managed_databases
SET namespace = 'ns-b', name = 'appdb', updated_at = NOW(3)
WHERE uuid = CONCAT('ts:', LEFT(SHA2(CONCAT('<cluster_id>', '/', 'appdb'), 256), 33))
  AND cluster_id = '<cluster_id>';

UPDATE zz_dba_operator.managed_users
SET namespace = 'ns-b', name = 'appuser', updated_at = NOW(3)
WHERE uuid = CONCAT('ts:', LEFT(SHA2(CONCAT('<cluster_id>', '/', 'appuser'), 256), 33))
  AND cluster_id = '<cluster_id>';
```

(`Rows matched: 1` is the expected count; run only the statement
matching the kind being moved.) The `WHERE uuid = ...` clause above
matches only a `ts:` tombstone key, never a claimed row's UID
`uuid`. Re-pointing a **claimed** row is invalid and
unsupported: its `uuid` stays the source resource's UID, so even if
its `namespace` column is changed, a new object in the target
namespace has a different UID and is refused over an existing object. Never
edit `uuid` on any row; complete step 1 (delete the source object
and wait for its finalizer) so a tombstone exists first.

3. Create the `Database` (or `DatabaseUser`) in
   `ns-b` with that name. It claims the re-pointed tombstone (a
   resource in `ns-a` can no longer take it). If the schema/account
   survived (`Retain`), the new object adopts it as described above;
   if it was dropped (`Delete`), the new object creates it fresh.

### 3. Releasing a name

To unbind a tombstoned name from its namespace so that no namespace owns it in
the ledger, delete **the tombstone row only**:

```
DELETE FROM zz_dba_operator.managed_databases
WHERE uuid = CONCAT('ts:', LEFT(SHA2(CONCAT('<cluster_id>', '/', 'appdb'), 256), 33))
  AND cluster_id = '<cluster_id>';

DELETE FROM zz_dba_operator.managed_users
WHERE uuid = CONCAT('ts:', LEFT(SHA2(CONCAT('<cluster_id>', '/', 'appuser'), 256), 33))
  AND cluster_id = '<cluster_id>';
```

Run only the statement for the kind you are releasing. This removes the ledger's
binding on the name; it does not drop a schema or account still on the server. If
one did survive (a `Retain` delete) and the tombstone is removed, a
tenant object alone still cannot adopt it — insert a reservation row again
(procedure 1) for whichever namespace is to have it. There is deliberately no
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

