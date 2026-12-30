# ADR-0022: OLM bundle and File-Based Catalog release artifacts

- **Status:** Proposed
- **Date:** 2026-12-30

## Context

Releases were built in an AWS account, mirrored to `ghcr.io`, and published as a
GitHub release with no OLM packaging. OpenShift clusters install operators
through OperatorHub/OLM, and the project wants the bundle and catalog to be
release outputs of the same repository, like a self-contained operator package.

## Decision

- The release workflow builds and pushes the multi-arch manager image, a
  `registry+v1` OLM bundle image and a multi-arch File-Based Catalog image to
  `ghcr.io`, all digest-pinned, with build provenance attestations.
- Bundle and catalog are generated from repository inputs by scripts under
  `hack/` (CRDs, generated RBAC, the icon in `config/assets/`), without
  operator-sdk; `hack/validate-bundle.py` gates the bundle before it is pushed.
- The release publishes a plain-manifest install (`config/default` rendered with
  the digest-pinned image) and an OLM install manifest (namespaces, OperatorGroup,
  CatalogSource, Subscription), plus the catalog index.
- The catalog package is `mysql-dba-operator` in channel `alpha`; upgrade edges
  are discovered from the previous catalog image.
- The CSV names Stephen Cuppett as provider and support contact.

## Consequences

- **Positive:** One source of truth for images, bundle, catalog and release
  notes; OpenShift installs come from the catalog with an upgrade path.
- **Trade-offs / limitations:** Community catalog submission
  (`community-operators-prod`) is a separate pull request using
  `config/community/ci.yaml`; publishing to it is manual.
