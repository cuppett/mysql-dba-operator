# ADR-0023: Ownership row signing, grants and leases

- **Status:** Accepted
- **Date:** 2027-01-01
- **Issue:** #217

## Context

The ownership ledger on the database server (`zz_dba_operator.managed_databases`
and `zz_dba_operator.managed_users`, ADR-0002) is the authority for who
owns a schema or account. Anyone with write access to those tables can today
insert, edit or delete rows and the operator obeys them: `DatabaseMine` /
`DatabaseRecorded` / `DatabaseAdoptable` and the `User*` twins take rows at
face value.

Brownfield adoption is itself an admin SQL `INSERT` of a `ts:` reservation row
(`docs/OPERATIONS.md` §1), accepted by `DatabaseAdoptable` when the row's
namespace matches the claimant. A signature over the row alone would therefore
be decorative: an attacker with SQL write would insert the same row the
runbook tells the DBA to insert.

Threat model. The principal we defend against has write access to
`zz_dba_operator` and **no Kubernetes authority**. That principal can also
DROP, GRANT and read the data (they hold, or can obtain, the server's admin
credentials); nothing here changes that. What they cannot do is create
Kubernetes objects. The platform admin who controls a participating cluster
and its signing key is the trust anchor and is assumed honest.

Cross-cluster: a server shared by several clusters is supported. Tombstone
rows are read unscoped and a foreign tombstone blocks the name; owner and
`cr:`/`rn:` rows are cluster-scoped. The two clusters share only the database,
so any cross-cluster fact must live in the ledger.

## Decision

1. **The operator is the sole signer.** Every row the operator writes carries
   an algorithm-tagged, single-signature envelope
   `v2:<alg>:<keyid>:<base64>` over a canonical, length-prefixed,
   domain-separated payload covering the **server identity**
   (the AdminConnection's namespace/name), `uuid`, `cluster_id`,
   `namespace`, `name`, `database_name` (or `username` + `host`),
   `created_at`, `updated_at`, `grant_uid`, `lease_until` and the table name.
   One process-wide key signs every AdminConnection, so the server identity is
   what stops a SQL principal copying a signed `ts:` reservation (or any row)
   from server A's ledger to server B's: the payload was produced for server
   A, so it fails verification on B — unless the same-named
   `AdminConnection` (same namespace/name) is re-pointed or re-created
   against B, in which case the identity matches again and the rows verify.
   Payload version `v2` (the prefix changed
   from `v1` when the server identity was added; no released installs, no
   migration — rows signed under `v1` fail closed). The identity is
   namespace/name, not the UID, so deleting and re-creating an
   `AdminConnection` does not orphan the rows it wrote; one
   `AdminConnection` per managed server is the supported topology, and a
   second one to the same server under a different namespace/name does
   not see the first one's rows as another server's: both share the
   cluster's `cluster_id`, so each reports the other's rows as
   untrusted-own (different server identity in the payload), and neither
   may own them. The envelope stays `v2`:
   the structure is unchanged and there are no released installs to
   migrate.
   `alg` is explicit (`ES256`, `MLDSA44/65/87`, ...). The envelope shape
   leaves room for additional signatures later, but as implemented the
   verifier accepts exactly one signature per row: a row is *trusted* iff
   its single signature verifies under an `(alg, keyid)` in the verifier
   set. The operator reads the row back and self-verifies after writing.
2. **Fail closed.** An untrusted row of this cluster never authorizes and
   blocks the name — no CREATE, ADOPT, ALTER, RENAME, DROP or grant change —
   and sets an `AdminConnection` condition plus an Event. Untrusted is never
   "absent" and never "legacy". Foreign rows are not verified; existing
   cluster scoping is unchanged. **Identity-scoped trust checks (C3):** the
   primary key is `uuid` alone and `cluster_id` is mutable, so the
   own-resource checks look the row up by `uuid` regardless of `cluster_id`;
   a row carrying this resource's identity whose `cluster_id` differs from
   this cluster's is tampering (`UntrustedRowError`, reason `cluster_id
   changed`) and blocks exactly like a bad signature. A signed upsert never
   overwrites a row that verifies under another `cluster_id`: that is a
   takeover, not a reconcile, and only an `OwnershipGrant` may replace a
   foreign row.
3. **Structural invariants are checked without crypto**: a `ts:` key must
   equal `TombstoneKey(cluster_id, name)`, `cr:`/`rn:` must be
   `CreateKey`/`RenameKey` of a UID-shaped tail.
4. **The authority to admit a row moves to the Kubernetes API.** Admitting a
   row the operator did not write, or a name a foreign row holds, is
   authorized only by an `OwnershipGrant` (admin-only RBAC, cluster-scoped,
   immutable spec): `serverRef`, `namespace`, `resource`, `name` (optional —
   empty means every name in the namespace), `action` (`Adopt` | `Takeover`),
   `sourceCluster` (required for `Takeover`). A grant is one-shot; its status
   records the row it wrote. A grant always writes a **`ts:` reservation**
   (uuid = `TombstoneKey(cluster_id, name)`, user variant with host, zero
   `lease_until`, `grant_uid` in the payload); the existing `*Adoptable` /
   `Record*` claim paths then run unchanged, so adoption stays observe-first.
   `Adopt` applies to a name with no live row; `Takeover` applies to a foreign
   row whose lease has expired, and never to a trusted live row.   `Takeover` is the **sole** path allowed to delete or replace another
   cluster's row, and only one whose `cluster_id` equals `sourceCluster` and
   whose name is in the grant's namespace. A namespace-wide `Takeover` with
   `sourceCluster` also supersedes that cluster's tombstones for the namespace.
   **Lease guard:** a foreign owner/intent row (`uuid`, `cr:`, `rn:`) is
   takeable only with a **real** lease (not zero, not the epoch sentinel)
   that has expired against the server's clock. A row with no lease
   pends, untouched, saying it predates leases — delete it and use
   `Adopt`. Foreign `ts:` rows stay takeable without a lease, since
   reservations never carry one. Without this guard every row written
   before leases existed would read as expired and a Takeover could
   supersede a live foreign owner.
   **Foreign-lease boundary (C3).** A foreign row's `lease_until` is unverified
   data: the taking cluster holds no foreign public keys, so it cannot check
   that the value was written by the source cluster's operator. What the
   grant's transaction does buy is the renewal race — the source rows are
   locked (`SELECT ... FOR UPDATE`) and their `lease_until` re-read under the
   lock in the same transaction as the delete and the reservation write, so a
   live source operator renewing through the same rows blocks until the
   transaction commits and its compare-and-swap then matches no row. A source
   cluster that lies about its own lease, or a SQL principal writing a foreign
   `cluster_id` with a fake past `lease_until`, can make a row look takeable;
   that is the documented boundary of cross-cluster trust (a grant's
   `sourceCluster` and an admin-authored Kubernetes object remain the
   authority).
5. **Grants are the only cross-cluster transition.** A cluster verifies only
   its own rows. It never verifies a foreign row, so there is no shared key,
   no keyring, no cross-account key policy: each cluster signs with its own key
   and every handover is an audited Kubernetes object.
6. **The lease.** Owner rows (`uuid`, `cr:`, `rn:`) carry
   `lease_until = server UTC_TIMESTAMP(3) + leaseTimeout`, inside the signature.
   Tombstones carry the **epoch sentinel** `1970-01-01 00:00:00.000` —
   the column default and what `stampLease` writes — for no lease; a zero
   `time.Time` reads the same way (no lease). The owner renews on its recheck loop when
   `lease_until − UTC_TIMESTAMP(3) < leaseTimeout/2`, as a compare-and-swap on the old
   signature; the requeue becomes `min(recheckInterval, leaseTimeout/4)`.
   `leaseTimeout` is `AdminConnection.spec.leaseTimeout` (default `24h`,
   minimum `10s`) and is a **writer-side** policy: the taker compares the
   absolute `lease_until` against the server's clock, so no two clusters need
   to agree and no cluster clock is involved. A row with no lease reads as
   expired for `LeaseExpired`, but the takeover lease guard (decision 4)
   does not treat a leaseless foreign owner row as takeable: it pends
   until deleted and re-granted with `Adopt`.
7. **Keys and crypto agility.** A `Signer`/`Verifier` interface keyed by
   `(alg, keyid)`, built on `crypto.Signer` semantics with a per-algorithm
   adapter (ECDSA signs `SHA-256(payload)`; ML-DSA signs the raw payload,
   optionally with a fixed `mldsa.Options.Context` for domain separation).
   Phase 1 is an operator-generated ECDSA P-256 keypair in a Secret in the
   operator namespace (self-contained; no cert-manager), plus support for an
   admin-provided Secret, stored as PKCS#8 so an `*mldsa.PrivateKey` needs no
   format change. The verifier is a set loaded from a Secret of **public keys
   only**, and verification is **offline** (no KMS call on read; KMS signs
   writes only). The verifier set is loaded once at startup: an unknown
   `keyid` fails closed, and rotation restarts the operator (rotation
   itself is #248). Write access to the verifiers Secret is equivalent
   to signing authority: anyone who can add a public key to it makes
   rows signed with the matching private key verify.
   The operator creates the Secret on first start if absent and **reads** it on
   every later start — it never regenerates it. Rotation is "new key/algorithm
   signs, old verifies only" followed by an explicit re-sign sweep; a key or
   algorithm is retired only after the sweep. Key loss is fail-closed;
   recovery is restoring the key or grant-adopting, never implicit
   regeneration. **No-regeneration guard (C3):** a missing key Secret beside an
   existing verifiers Secret refuses to start with an explicit error; the
   administrator deletes the verifiers Secret to consent to a fresh trust
   state. A fresh key is generated only when neither Secret exists. The key
   Secret's `pub.pem` must be the public half of its `key.pem` (mismatch
   refuses to start), and the verifier set is loaded from **every** `*.pem`
   entry of the verifiers Secret, current key included — the signer's key must
   be present. Phase 3 swaps in AWS KMS `Sign`/`Verify` via IRSA 1:1 and can
   add `MLDSA65` with **no payload version or schema change**.
   ML-DSA (FIPS 204) is the signature algorithm that affects this design:
   Go 1.27's `crypto/mldsa` is already available in this repo, and AWS KMS
   offers `ML_DSA_44/65/87` with `ML_DSA_SHAKE_256` and `RAW` messages up to
   4 KB (our payload fits, so `EXTERNAL_MU` is unnecessary). Signatures are
   2420 / 3309 / 4627 bytes, so the signature column is sized at 8 KB.
   **ML-KEM (FIPS 203) is a KEM, not a signature**: it belongs to #222's TLS
   key-exchange groups (`CurvePreferences`) and to any future envelope
   encryption, never to the signer interface. Ledger rows carry no
   confidential payload.
8. **Disaster recovery is not gated by the lease.** Restore the key Secret (or
   KMS key, later) and keep the old `--cluster-id`, and the rebuilt cluster is
   the same signer: restored rows verify and it owns them with no takeover,
   and an `AdminConnection` may be re-created freely (the server identity is
   namespace/name, not the UID). Lost key, or a row that must change hands:
   delete the row (absent name → `Adopt`) or `Takeover` after expiry —
   deleting the row makes the lease moot. The lease only gates an in-place
   takeover of a surviving foreign row while the old owner might still be
   renewing.
9. **No migration.** There are no released installs to keep (no users, not on
   OperatorHub, community project). There is no upgrade path, no backfill, no
   NULL-means-legacy semantics and no sign-on-first-reconcile window: a row
   without a verifying signature is untrusted and blocks, and the ledger
   columns are `NOT NULL` (no NULL ever carries a meaning).
10. **Transport is not the integrity boundary.** #222 adds configurable TLS
    verification, TLS profiles and PQC key-exchange groups to
    `AdminConnection`, replacing the hardcoded `preferred`. Its
    `PQCRequired` profile buys confidentiality and harvest-now-decrypt-later
    resistance; #217's signature verification buys ledger integrity. A
    downgrade to plaintext still lets an on-path attacker read or alter the
    ledger stream, but cannot make the operator accept a forged row. The two
    mechanisms are independent and must not be coupled.

## Consequences

- A DB-write-only principal cannot commandeer a name, drop another tenant's
  object, or mint a reservation through the operator, except by replay of a
  once-valid row (see below). The operator's actions are attributable to an
  admin-authored Kubernetes object.
- Replay is not prevented by signatures alone. **Any** once-valid signed row
  re-inserted later still verifies — owner rows as well as `ts:`
  reservations, and the affected object may belong to another namespace.
  The payload pins `cluster_id` and `namespace`, but nothing records that
  a row was consumed or superseded: a resource renamed in its own
  namespace leaves no tombstone, so an old owner row restored under its
  original namespace can point the resource back at a name another
  namespace's resource now holds, and the operator then applies its
  grants to the wrong account and drops it on delete. A consumed
  reservation resurrected in its own namespace after the name has
  legitimately moved is the narrower case of the same residual. A plain
  `DELETE` of a `ts:` row also releases a reservation outright.
  Remediation is manual: delete the replayed row (owner row or `ts:`
  row, scoped by `uuid` and the row's current `cluster_id`) and restore
  the victim's ownership with an `Adopt` grant for the victim's namespace
  and name. The real fix is retired-row state kept in Kubernetes (which
  names have been consumed or released, consulted on `Adopt`/`Takeover`);
  it is future work, not this change.
- The operator can no longer be tricked by an SQL `INSERT`; the runbook's
  brownfield adoption becomes "create an `OwnershipGrant`", and `docs/
  OPERATIONS.md` §1 changes accordingly.
- Every deployment now depends on a signing key: losing it fails closed
  (everything blocks) until restored or re-adopted. The Secret must be backed
  up with the cluster, or moved to KMS.
- SQL tampering is detected and surfaced (condition + Event) rather than
  obeyed; tampering with a row is a way to halt that resource (fail-closed
  DoS, same class as the forged-tombstone DoS).
- Extra columns on both ledger tables (`signature VARBINARY(8192)` — sized for
  ML-DSA-87's 4627-byte signature — `lease_until DATETIME(3)`,
  `grant_uid CHAR(36)`), all `NOT NULL`; `AutoMigrate` ADD COLUMN only, no
  backfill, no released-install migration.
