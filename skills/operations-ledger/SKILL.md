---
name: operations-ledger
description: "Use when administering the ownership ledger: adoption, moving a name, releasing a name."
metadata:
  version: 1.0.0
  tags: [ledger, operations, adoption, mysql]
---

# Ownership ledger operations

Every procedure runs SQL against `zz_dba_operator` on the managed server with
administrative credentials. The full procedures with copy-paste SQL are in
`docs/OPERATIONS.md#ownership-ledger-administration`; the rules below are the
ones that break things when forgotten.

## Rules

- Scope **every** statement by `cluster_id` as well as the row key. On a server
  shared by several clusters an unscoped statement can match or remove another
  cluster's rows for the same name.
- `cluster_id` is `--cluster-id` when set, else the UID of the `kube-system`
  namespace. Confirm it from an existing row before writing anything.
- Only rows whose `uuid` starts with `ts:` are tombstones/reservations. A row
  with a Kubernetes resource UID is a claimed owner row: never re-point or
  delete it by hand.
- Tombstone key: `CONCAT('ts:', LEFT(SHA2(CONCAT('<cluster_id>', '/', '<name>'), 256), 33))`.

## Procedures

1. **Adopt an existing database/account:** INSERT the `ts:` reservation row bound
   to the adopter's namespace *before* creating the resource. First pass
   observes and records; no CREATE/ALTER runs on it.
2. **Move a name to another namespace:** delete the source resource and wait for
   its finalizer; UPDATE only the tombstone row's `namespace`; create the
   resource in the target namespace.
3. **Release a name:** DELETE only the tombstone row (or the abandoned owner row)
   with its `uuid` and `cluster_id`. This unbinds the name; it does not drop
   anything on the server.

There is no operator flag for any of these. Never restore the old
"delete-the-row-on-finalize" behaviour.
