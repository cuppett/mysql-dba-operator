# ADR-0015: Generated names derive deterministically from the resource UID

- **Status:** Accepted
- **Date:** 2026-12-28

## Context

Some tenants do not want to pick a name; they want a unique one. Random or
status-only generated names do not survive a lost status write or an interrupted
create, need a pre-persist step, and collide when two clusters share a server
(#231).

## Decision

- `spec.baseName` is the start of a name; the operator appends a dash and a
  suffix derived from the resource's UID. Exactly one of `name`/`username` and
  `baseName` is set, and which one cannot change.
- The effective name is computed once per reconcile from the resource UID and
  used everywhere the spec's name was used: ledger checks, `nameFree`,
  finalizers, and grants on a referenced resource through that resource's
  effective name.
- A taken generated name is a permanent refusal, not a retry: a `Database`
  reports its generated name in status and refuses; a `DatabaseUser` claims
  nothing, leaves `status.username` empty and reports `Invalid username
  specified.` once its finalizer is in place.
- Deleting and recreating a resource derives a different suffix, because the UID
  differs.

## Consequences

- **Positive:** No pre-persist step, no random state; the same UID always yields
  the same name, and different clusters sharing a server do not collide.
- **Trade-offs / limitations:** The generated name cannot be chosen or changed;
  a tenant wanting a stable, human-chosen name sets `name`/`username` instead.
