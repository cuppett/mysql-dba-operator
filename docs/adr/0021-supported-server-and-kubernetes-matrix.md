# ADR-0021: Supported MariaDB/MySQL and Kubernetes test matrix

- **Status:** Accepted
- **Date:** 2026-12-30

## Context

The operator speaks SQL to several server generations, and its behavior has
differed between MySQL and MariaDB and between strict-mode versions (#26, #31,
#48, #453a2a9). A single default test image proves neither portability nor
forward compatibility, and a version nobody tests is a version nobody supports.

## Decision

The CI matrix is the support statement. Every cell runs the full envtest suite
against a real server container:

- **Servers:** `mariadb:10.11`, `mariadb:11.4`, `mariadb:11.8`, `mariadb:12.3`,
  `mysql:8.4`, `mysql:9.7` — LTS lines only. MySQL 5.7 was dropped when it went
  end of life.
- **Kubernetes (envtest):** 1.36 and 1.37, selected per cell by
  `ENVTEST_K8S_VERSION`.
- A version is supported only once a cell exists for it; the server image list
  and the workflow matrix are changed together.

## Consequences

- **Positive:** Both flavors and both LTS lines are exercised on every change;
  a new LTS version is added in one place with a known cost.
- **Trade-offs / limitations:** Twelve test cells per run; a release needs the
  matrix green, not a single-image run.
