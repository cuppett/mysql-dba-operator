# ADR-0007: Operator and admin namespace split

- **Status:** Accepted
- **Date:** 2026-12-27

## Context

Central `AdminConnection` resources hold the credentials to servers shared by
many namespaces. Placing them in the operator's own namespace would mean
permission to create a Secret where the operator runs is permission to act as the
operator, and a single namespace would hold both the manager's pod and the
cluster's central trust material. Conversely, an operator that will run against
the wrong namespace configuration (admin == operator namespace) should not
crash-loop out of sight.

## Decision

- The operator runs in `mysql-dba-operator-system`; central AdminConnections and
  their Secrets live in `mysql-dba-operator-admin`, created by the default
  install. They must differ.
- `--admin-namespace` is required (`NAMESPACE` comes from the Downward API). The
  manager refuses to start its controllers when it is unset, malformed, or names
  the operator's own namespace, and instead logs every problem at once.
- A misconfigured manager stays live at `/healthz/live`, reports `NotReady` at
  `/readyz` and `/healthz`, registers no controllers and starts no watches, so
  the pod keeps its diagnostic logs instead of restarting.
- A namespace configuration error that clears is followed without a restart: the
  manager reconciles again once the configuration is valid.

## Consequences

- **Positive:** Distinct namespaces give distinct SELinux MCS labels and UID
  ranges between the manager and tenant workloads; the admin namespace is a
  single, explicit trust decision; misconfiguration is diagnosable.
- **Trade-offs / limitations:** Two namespaces must exist before first use; the
  OLM install manifest creates both.
