# ADR-0001: Operate inside existing MySQL and MariaDB servers

- **Status:** Accepted
- **Date:** 2021-01-28

## Context

Applications need a database and an account on a server that already exists and
is run by someone else: a managed service, a shared server, a DBA-owned host.
An operator that tries to provision servers would duplicate the job of the
platform that owns them, and would need to model storage, topology, backups and
upgrades it does not own.

## Decision

The operator never provisions or restarts a database server. Its resources act
inside servers that exist and are described to it:

- `AdminConnection` names a server (host/port or a projected ConfigMap endpoint),
  the administrative credentials to reach it, and the namespaces allowed to use it.
- `Database`, `DatabaseUser` and `Connection` describe objects inside that server.

Everything the operator needs to know about the server (flavor, version,
character sets, existing objects) is read from the server at runtime.

## Consequences

- **Positive:** No lifecycle of servers, storage or backups to own; works the
  same against a container in a test, a self-managed server and a cloud-managed
  one, provided the account has administrative rights.
- **Trade-offs / limitations:** Failures of the server's own availability are
  outside the operator's control and surface as conditions and retries, not as
  remediation.
