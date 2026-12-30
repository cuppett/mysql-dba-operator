# ADR-0005: v2alpha1 under OpenShift API conventions; v1alpha1 retired

- **Status:** Accepted
- **Date:** 2026-12-13

## Context

The v1alpha1 API had grown field by field since 2021 and did not follow the
OpenShift API conventions the project now lints against (docs/api-review/ holds
the findings). Carrying both versions means a conversion webhook and a supported
conversion path for an API that is alpha in both versions.

## Decision

- The served API is `mysql.apps.cuppett.dev/v2alpha1`, shaped to the OpenShift
  API conventions and linted with kube-api-linter (`make lint-api`, policy in
  `.golangci-kal.yaml`).
- v1alpha1 is removed rather than converted: there is no conversion webhook and
  no stored-version migration. Existing v1alpha1 resources must be recreated from
  manifests (see `docs/MIGRATION.md`).
- Field granularity follows the conventions: conditions as `metav1.Condition`
  lists, value structs with `omitzero` for optional blocks, enums and length
  limits on every field that has them.

## Consequences

- **Positive:** One API to test and document; the full API surface passes the
  same linter that gates promotion of OpenShift APIs.
- **Trade-offs / limitations:** v0.2.0 and later are a breaking API change for
  any v1alpha1 user; automation cannot upgrade in place.
