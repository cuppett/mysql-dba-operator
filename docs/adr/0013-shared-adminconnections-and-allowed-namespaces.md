# ADR-0013: Shared AdminConnections only from the admin namespace

- **Status:** Accepted
- **Date:** 2026-12-27

## Context

A cluster with one platform team and many tenant namespaces needs one
`AdminConnection` per server, not one per tenant. Without a rule, any namespace
could name another namespace's AdminConnection and use its credentials to create
databases on that server. A permissive pattern such as a bare `*` would turn a
single AdminConnection into cluster-wide database access.

## Decision

- An `AdminConnection` is usable only from its own namespace and, when it lives
  in the operator's admin namespace (ADR-0007), from namespaces listed in
  `spec.allowedNamespaces`.
- `allowedNamespaces` counts only on an AdminConnection in the admin namespace;
  on any other AdminConnection it grants nothing.
- Each entry is either an exact namespace name or a prefix pattern with a single
  trailing `*`, enforced by CEL at admission. A bare `*` cannot be expressed; a
  prefix pattern is only as strong as control over creating namespaces with that
  prefix.
- A refusal is reported on the referring object as `Valid=False` with reason
  `NamespaceNotPermitted`, and is cleared automatically once the namespace is
  permitted again.

## Consequences

- **Positive:** One central AdminConnection per server serves many tenants with
  an explicit, reviewable list; the trust boundary is visible in the object.
- **Trade-offs / limitations:** Platform teams add a namespace to the list
  before its first Database or DatabaseUser can reconcile.
