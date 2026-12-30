# ADR-0019: Connection resources, synthesized app Secrets, and endpoint projection

- **Status:** Accepted
- **Date:** 2026-12-28

## Context

An application needs a host, port, database, username, password and URI. Those
were scattered across a Database's status, a DatabaseUser's password Secret and
the AdminConnection, leaving every application to assemble them, and a
hard-coded host in an AdminConnection could not follow a server move (#223, #28).

## Decision

- `Connection` names an `AdminConnection`, a `DatabaseUser` and a `Database` in
  its own namespace, and owns the Secret it writes (`secretName`, defaulting to
  its own name, immutable). The Secret carries `host`, `port`, `database`,
  `username`, `uri`, a `password` key when the account has one, and `jdbc-uri`
  unless `includeJdbcUri: false`.
- A `Database` projects its name and endpoint into an owned ConfigMap;
  `AdminConnection.spec.endpointConfigMap` can read host and optional port from
  such a ConfigMap instead of `spec.host`/`spec.port`. An unresolvable endpoint
  is reported on `Valid` and never falls back to a different address.
- A Connection is held not ready until the Database it names has its owned
  output ConfigMap, so an application never reads an endpoint before it is known.
- The Secret is gated on rotation: the Connection reports not ready while the
  password Secret it depends on is being changed, and rewrites its output when
  values change.

## Consequences

- **Positive:** One Secret per application with everything it needs; endpoint
  changes follow the AdminConnection without editing application manifests.
- **Trade-offs / limitations:** The Connection is convenience, not an access
  control: the Secret it writes is readable by anyone with Secret read in the
  namespace.
