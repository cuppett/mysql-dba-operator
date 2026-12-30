# ADR-0004: Validation without a webhook: CEL plus reconciler conditions

- **Status:** Accepted
- **Date:** 2026-12-13

## Context

The v1alpha1 API relied on an admission webhook server. That required
cert-manager or a certificate bootstrap, webhook RBAC, extra secret plumbing and
a second network path into the operator, and it made local and envtest runs
depend on a running webhook.

## Decision

No validating or mutating webhook is deployed. Validation is split by what can
be known where:

- **Object-local and immutable facts** are enforced as CEL rules in the CRD
  schema (`XValidation`), including immutability, mutually exclusive fields, name
  grammar and namespace pattern shape. CEL uses the field-access form
  `has(self.field)` and validates optional fields at the spec or object level.
- **Cross-resource and live-server facts** are validated by the reconciler
  against the server and reported as `metav1.Condition`s (`Valid`, `Ready`) with
  stable reasons.
- Unsupported-by-server facts (a MariaDB-only option on a MySQL server, an
  unknown character set, a refused namespace) fail in the reconciler and are
  retried or refused, never silently dropped.

## Consequences

- **Positive:** No cert-manager, no webhook RBAC, no secret plumbing; CRDs are
  installable and testable without extra components; every rejection carries a
  condition reason a tenant can read.
- **Trade-offs / limitations:** A cross-resource error is reported after
  admission, on the object's status, not at `kubectl apply` time.
