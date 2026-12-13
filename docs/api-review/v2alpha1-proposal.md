# v2alpha1 API Proposal (DRAFT for review)

Status: draft, pending discussion. This documents the planned material changes
for `api/v2alpha1`, derived from two sources:

1. The full kube-api-linter (KAL) audit of v1alpha1 under the OpenShift API
   policy (`docs/api-review/v1alpha1-findings.txt`, 106 findings).
2. Latent defects discovered while modernizing the operator (below).

The OpenShift policy (`make lint-api`) is wired into CI and will be enforced
on `api/v2alpha1` from the first commit.

## Latent v1alpha1 defects feeding the redesign

* `json:"...,omitEmpty"` (capital E) appears throughout v1alpha1. Go's
  encoding/json is case-sensitive, so these are **no-op options**: fields such
  as `characterSet`, `collate`, `host` always serialize. Wire-visible breakage
  risk on any v2alpha1 retrofit; fixed cleanly by changing the tags - and the
  CRD requirement semantics - in v2alpha1 only.
* **Unconstrained wildcard patterns (allowedNamespaces)** — admission never
  validated pattern shape: `*` alone granted allow-everything (the runtime's
  empty-prefix prefix match), and malformed patterns (`te*t`, `**`) were
  silently unmatchable. The runtime matcher itself was (and remains)
  trailing-star prefix matching only - no path.Match, no regexp - but supply
  and semantics could disagree, which is its own availability/authorization
  footgun. v2alpha1 closes the supply side with the CEL shape rule
  (see section 3); bare `*` is deliberately no longer expressible.
* **Backtick was never excluded from the database name charset** — the old
  webhook-era regex class and every rule since omitted the one character
  that breaks out of the operator's backtick-wrapped SQL
  (`CREATE/ALTER/DROP DATABASE \`` + name + ``\``, and the GRANT ... ON
  statement). Usernames and auth strings are `Escape()`d, but names are not.
  Fixed in both versions' schemas with a `\x60` exclusion and a regression
  test (`test\`test` is rejected at admission). v2alpha1 additionally CEL
  validates grant tokens (`^[A-Z][A-Z_]+$` style rule), closing the raw
  interpolation of spec.grants into GRANT statements that v1alpha1 allows
  until Stage B retires it.
* `DatabaseStatus.Port` (json:"port", no omitempty, schema minimum 1024) must
  be populated before **any** status write; a status update on a fresh object
  is rejected by the API server (`status.port: Invalid value: 0`). This bit
  the webhook-replacement work (fixed tactically by populating host/port
  before the Valid-condition write; structurally fixed in v2alpha1).
* `DatabaseStatus` mirrors `host`/`port` from the referenced AdminConnection -
  redundant state that drifts and complicates status semantics.
* `Message string` free-text status on all three kinds duplicates what
  conditions express better.

## Mechanical conformance (from the KAL audit)

| Rule | Count | v2alpha1 action |
|---|---|---|
| commentstart | 60 | every field godoc begins with the lowerCamel field name |
| maxlength | 19 | MaxLength on all strings (and items:MaxLength for list elements) |
| minlength | 10 | required fields / MinProperties on struct types |
| nonullable | 5 | drop `+nullable` on value types (use pointers/omitzero instead) |
| defaults | 4 | `+kubebuilder:default` -> `+default` markers |
| arrayofstruct | 4 | required fields inside Charset/Collation and permission structs |
| optionalorrequired | 2 | explicit optional/required markers everywhere |
| nobools | 1 | `Collation.Default bool` -> `IsDefault bool` or drop for an explicit `defaultCollation` string |
| conditions | 1 | Conditions on all kinds; isFirstField ordering convention |

Plus policy settings: optional fields get `omitempty` (or `omitzero` for
structs), required fields keep `omitempty` with explicit markers, pointers
only when zero-vs-unset is meaningful ("WhenRequired"), and
`kubebuilder:validation:Pattern` is replaced by `XValidation` CEL rules for
better error messages (OpenShift preferredmarkers).

## Material changes proposed for v2alpha1

1. **Status conformance (all kinds)**
   * `conditions: []metav1.Condition` (listType=map) on AdminConnection,
     Database, DatabaseUser; deprecate `message` free-text fields.
   * Drop the `host`/`port` mirror from Database status (it is reachable via
     the referenced AdminConnection).
   * All status fields optional, correctly omitempty/omitzero; ports validated
     by int32 + Min/Max only when set.

2. **Identification / authentication (DatabaseUser + AdminConnection)**
   Current `authPlugin` + `clearText` predates the auth split between modern
   MySQL and MariaDB:
   * MySQL 8.4 disables `mysql_native_password`, 9.x removes it
     (`caching_sha2_password` is the only default); MariaDB keeps
     `mysql_native_password`, adds `ed25519`/`unix_socket`, and allows
     `IDENTIFIED BY` inside `GRANT` (MySQL does not).
   * Proposal: `authentication:` block on DatabaseUser with
     + `secretRef` (SecretKeySelector, required when not using generated
       passwords),
     + `plugin` as an open enum-validated string, default unset meaning
       "server default", CEL-validated against a known-set per flavor the
       operator detects and reports on the AdminConnection status,
     + `generate` policy (length/special/digits/upper) replacing the loose
       clearText/authString shape.
   * AdminConnection status gains a `serverFlavor`/`serverVersion` report so
     validation and SQL dialect selection are declarative instead of
     implicit.

3. **AdminConnection references**
   * Keep name(+optional namespace) reference, but make defaulting explicit
     with CEL (`namespace == ""` means same namespace) and document it in the
     godoc; align with the reconciler/watch semantics fixed in this branch.
   * `allowedNamespaces` stays policy data on the AdminConnection, but with a
     split enforcement model:
     - CEL on the AdminConnection CRD validates the *shape* of each entry
       (namespace names or trailing-`*` prefix patterns only - matching the
       trailing-star prefix semantics the reconciler has always implemented;
       bare `*` (allow-all) is deliberately not expressible).
     - The *match* is enforced in-process at reconcile time
       (`GetAdminConnection`), because it requires cross-resource reads that
       structural-schema CEL and ValidatingAdmissionPolicy params cannot
       express (params bind per-policy, not by `spec.adminConnection`; and
       admission was one-shot while this authorization is continuous - the
       list is mutable).
     - A refusal is reported as a status condition (Valid=False, reason
       NamespaceNotPermitted, message naming the AdminConnection) instead of
       today's anonymous error bubbling into status.message.
     - Rejected alternative: SubjectAccessReview/RBAC-based checks
       (cert-manager approver / external-secrets ClusterStore pattern) - it
       would split the domain model across RBAC plumbing and does not
       cleanly express "which namespaces may reference this object".

4. **Permissions**
   * `DatabasePermission` entries get required `name` + `grants` with
     items:MaxLength, listType=sets where ordered sets matter, XValidation for
     grant verb casing/format.

5. **Versioning/storage**
   * v2alpha1 as storage version for new installs; conversion webhooks are
     NOT planned (no webhook server by design) - upgrade path is "create
     v2alpha1 objects fresh" or a migration job. Worth discussing: is
     in-place conversion a requirement for anyone but the two stars?

## Open questions (for Steve)

* ~~Does anyone need in-place v1alpha1 -> v2alpha1 conversion?~~
  Resolved (Steve): recreate-from-manifests; no conversion webhook, no
  migration tooling. Alpha API, dormant/deprecated for two years.
* ~~Should `AllowedNamespaces` wildcard patterns stay, or move to CEL?~~
  Resolved: split enforcement model — CEL validates entry shape on the
  AdminConnection, the reconciler enforces the match, refusals surface as
  NamespaceNotPermitted conditions. See section 3.
* ~~MySQL 9.x innovation track in the test matrix?~~
  Resolved (default): CI pins LTS lines only (8.4, 9.7, MariaDB 11.4/11.8);
  innovation-track images can be exercised opt-in via MYSQL_IMAGE overrides.
