# ADR-0023: Ownership row signing

- **Status:** Proposed
- **Date:** 2026-12-30

## Context

The ownership ledger is on the database server, and anyone with write access to
`zz_dba_operator` can forge a row that claims a name for a namespace. The
operator trusts the ledger as the authority (ADR-0002), so a forged row is
indistinguishable from a legitimate one.

## Decision

Proposed (open issue #217): ownership rows would carry a signature the operator
can verify against a key it holds, so a row inserted directly through SQL is
refused unless it verifies. The design of key distribution, rotation, and the
behavior for unsigned legacy rows has not been decided.

## Consequences

- **Positive:** Direct-SQL ownership forgery would be detected rather than
  obeyed.
- **Trade-offs / limitations:** Not implemented; today the mitigation is that
  the control schema's credentials are administrative credentials.
