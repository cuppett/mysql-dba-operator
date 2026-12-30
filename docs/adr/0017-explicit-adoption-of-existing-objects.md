# ADR-0017: Explicit, audited adoption of pre-existing databases and users

- **Status:** Accepted
- **Date:** 2026-12-28

## Context

Brownfield servers already have databases and accounts created by hand or by
another tool. The operator refused them rather than risk clobbering data, which
left no supported path to bring them under management (#226). Allowing a spec
field alone to adopt would let any tenant claim any existing schema by naming
it.

## Decision

- Adoption requires an administrator to insert a reservation row in the ledger
  bound to the adopter's namespace before the resource is created; nothing in a
  tenant's own manifest can authorize adoption.
- On adoption the operator is observe-first: it runs no `CREATE` and no `ALTER`
  on the existing object; a database's current character set and collation and
  an account's password/plugin are read into status.
- `status.adopted` records that adoption happened. Reclaim policy resolves for
  adopted objects like any other (defaults `Delete`/`Delete`).
- An adopted account's password is not changed until the referenced Secret's
  `resourceVersion` changes after adoption; declared grants are applied on the
  first grant sync and undeclared database-level grants revoked.
- A resource in any other namespace for the same server name is refused.

## Consequences

- **Positive:** Brownfield objects can be managed without a data-loss window,
  and adoption is an audited, per-namespace decision by an administrator.
- **Trade-offs / limitations:** Adoption is an out-of-band administrator step,
  documented in docs/OPERATIONS.md; first-pass grant sync follows declared
  permissions.
