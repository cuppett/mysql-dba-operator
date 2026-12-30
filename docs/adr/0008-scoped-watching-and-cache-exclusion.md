# ADR-0008: Scoped watching and the operator namespace excluded from caches

- **Status:** Accepted
- **Date:** 2026-12-27

## Context

An operator that watches every Secret and ConfigMap in every namespace holds the
whole cluster's secrets in its informer cache, and needs cluster-wide read
rights to do it. An operator with permission only in its own namespace would
also fail cache sync if it watched itself.

## Decision

- `--watch-namespaces` restricts the manager's cache and watches to a comma
  separated list of namespaces; empty means all namespaces. Entries are
  validated as DNS-1123 labels; an empty entry such as a trailing comma is an
  error, not a wider scope.
- The operator's own namespace is excluded from every watch mode. Listing it in
  `--watch-namespaces` is a startup configuration error, never silently dropped.
- Secrets are read live and the cache holds only their metadata, so a rotated
  password or a newly written credential Secret is seen without restarting.
- Manager RBAC is reduced to what the code uses: no wildcard verbs, no cluster
  Secret list beyond the live read path, and no write verbs outside the objects
  the operator owns.

## Consequences

- **Positive:** The operator can be run with a namespace-scoped footprint; a
  secret's value is never held in a long-lived informer cache.
- **Trade-offs / limitations:** Live Secret reads cost an API call per
  credential use; a Secret that changes is noticed through its metadata watch,
  not through the cache.
