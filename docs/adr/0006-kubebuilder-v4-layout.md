# ADR-0006: Kubebuilder v4 layout replaces Operator SDK

- **Status:** Accepted
- **Date:** 2026-12-13

## Context

The project was scaffolded with Operator SDK 1.3 in 2021 and carried its layout,
Makefile and bundle scaffolding through Kubernetes 1.31 and Go 1.23. Operator SDK
stopped being the maintained path for plain CRD+controller operators, and its
bundle scaffolding pulled the project toward an in-tree bundle the project does
not publish.

## Decision

- The source layout, Makefile and markers follow the kubebuilder v4 plugin
  layout (`cmd/`, `api/v2alpha1/`, `internal/controller/`, `config/`).
- CRDs and RBAC are generated with controller-gen from kubebuilder markers;
  deepcopy objects with `make generate`.
- No operator-sdk bundle scaffolding lives in the tree. The OLM bundle and
  catalog are generated from the same CRD, RBAC and icon inputs by
  `hack/build-bundle.py` and `hack/build-catalog.py` (ADR-0022).

## Consequences

- **Positive:** Standard kubebuilder tooling (`make manifests generate test`)
  works without Operator SDK installed; generated manifests have one source.
- **Trade-offs / limitations:** The repository does not carry an in-tree
  `bundle/` directory; OLM artifacts are release outputs, not checked-in files.
