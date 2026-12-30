# ADR-0009: Least-privilege manager RBAC and three unbound human roles

- **Status:** Accepted
- **Date:** 2026-12-27

## Context

Installing an operator should not grant anyone anything, and the roles people
need differ from the role the manager needs. Earlier RBAC granted broad verbs on
Secrets and ConfigMaps to the manager and shipped no roles for tenants.

## Decision

- The generated manager ClusterRole carries exactly the verbs the controllers
  use, with `resourceNames` narrowing where possible (the `kube-system`
  namespace read for cluster identity) and no wildcards.
- Metrics are served with built-in authentication and authorization; the
  metrics-auth ClusterRole has only `tokenreviews` and `subjectaccessreviews`.
- Three human-facing ClusterRoles ship unbound: `app-team-role` (full management
  of `Connection`, `Database` and `DatabaseUser` in the team's namespace), and
  `viewer-role` and `adminconnection-editor-role`. None grants Secret access;
  a ClusterRole with Secret access exposes every Secret in the cluster if bound
  cluster-wide.
- A tenant creates a `Connection` and the operator writes its Secret: creating
  the Connection does not grant reading that Secret.

## Consequences

- **Positive:** Installing the operator grants no person anything; each role is
  a deliberate RoleBinding by a cluster administrator.
- **Trade-offs / limitations:** Tenants that want to read their own Connection
  Secret need a namespace-scoped Secret read granted separately by the platform.
