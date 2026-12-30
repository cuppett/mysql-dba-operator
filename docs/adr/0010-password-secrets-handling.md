# ADR-0010: Password Secrets: supplied or generated, read live, never logged

- **Status:** Accepted
- **Date:** 2026-12-27

## Context

A `DatabaseUser` needs a password. Two use cases exist: the tenant supplies the
Secret (externally generated, synced from a vault), or asks the operator to
generate one. Passwords must not leak into logs, status or error messages, and
an operator holding a whole cluster's Secrets in cache is a liability.

## Decision

- An account is created only with a way to authenticate: `spec.authentication`
  names a `secretRef` (supplied or generated into it), or a plugin that needs no
  password. Nothing else creates an account.
- With `generate`, the operator creates the password Secret if it is missing,
  with configured length and character-class counts; an existing Secret is never
  overwritten unless it is missing and generation was asked for.
- The operator reads Secrets live, caches only their metadata, follows changes
  to the Secret named in `authentication.secretRef` (including a move to another
  key), and re-applies the password when the Secret's `resourceVersion` changes.
- Credentials are kept out of logs, error text and status; only conditions and
  reasons are reported.
- When `secretRef` points at a Secret that also references the user by an owner
  reference, the operator takes ownership rather than fighting over it.

## Consequences

- **Positive:** Both Bring-Your-Own-Secret and generated passwords work without
  a webhook; rotating a Secret is applied on the next reconcile; no credential
  appears in status or logs.
- **Trade-offs / limitations:** A password rotated directly on the server (not
  through the Secret) is reverted to the Secret's value on the next reconcile.
