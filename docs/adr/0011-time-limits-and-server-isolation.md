# ADR-0011: Per-server time limits, isolation and a ~10-minute recheck

- **Status:** Accepted
- **Date:** 2026-12-27

## Context

A database server that does not answer used to hold up reconciles for every
other server (#118): the work queue blocked on dials and statements, and a dead
server produced endless retries with no status. A settled resource was also
never re-examined, so drift on the server went unnoticed.

## Decision

- Every operation asked of a server carries a time limit. Dialling is bounded
  separately from statements, because a long statement such as `DROP DATABASE`
  must not be cut off while a dead server must not hang the queue.
- A server that does not answer gives up its turn: the reconcile returns with a
  condition and the queue moves on; connections are per-server and pooled, and
  unused ones are closed.
- Server lookup errors are reported as errors, never treated as absence.
- Settled resources are rechecked about every 10 minutes; an unresponsive server
  is not re-asked immediately, and the same error is reported rather than a new
  one per attempt.
- A server that does not support the SSL probe path still reconciles: the TLS
  check falls back to certificate paths and skips the login recheck where the
  server offers no SSL.

## Consequences

- **Positive:** One unreachable server cannot stall the operator; drift on a
  healthy server is noticed within the recheck period.
- **Trade-offs / limitations:** On a busy cluster the recheck adds one
  connection attempt per server per period; the period is fixed, not per-resource
  configurable.
