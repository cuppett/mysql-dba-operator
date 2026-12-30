---
name: release-prep
description: "Use when preparing, auditing, or cutting a mysql-dba-operator release."
metadata:
  version: 1.0.0
  tags: [release, olm, catalog, changelog]
---

# Release preparation & publishing

Cutting a release is one signed tag: `.github/workflows/release.yml` builds the
manager image, OLM bundle, FBC catalog, install manifests and release notes. Full
detail in `docs/RELEASE.md`.

## Inputs

- `RELEASE_TAG` — semver tag with leading `v` (e.g. `v0.4.0`).

## Checks before tagging

1. `main` is green (the CI matrix is the support statement: MariaDB
   10.11/11.4/11.8/12.3 + MySQL 8.4/9.7 on envtest 1.36/1.37).
2. `make lint-config lint lint-api` and `make build` are clean locally.
3. `make test` is green for at least the default cell.
4. Optional curated notes at `docs/release-notes/<tag>.md` if anything changes
   for upgraders — copy `docs/release-notes/TEMPLATE.md` (the generator embeds
   the file verbatim).
5. ADRs updated for any decision the release changed.

## Dry run

```bash
make manifests
python3 hack/build-bundle.py "${RELEASE_TAG#v}" ghcr.io/cuppett/mysql-dba-operator@sha256:<digest> /tmp/bundle
python3 hack/validate-bundle.py /tmp/bundle
python3 hack/generate-release-notes.py --tag "$RELEASE_TAG" --out /tmp/notes.md
```

## Cut

```bash
git tag -s -a "$RELEASE_TAG" -m "$RELEASE_TAG"
git push origin "$RELEASE_TAG"
```

## Verify after the workflow finishes

```bash
skopeo inspect --raw docker://ghcr.io/cuppett/mysql-dba-operator:${RELEASE_TAG} | jq '.manifests[].platform'
skopeo inspect docker://ghcr.io/cuppett/mysql-dba-operator-bundle:${RELEASE_TAG} | jq -r .Digest
skopeo inspect docker://ghcr.io/cuppett/mysql-dba-operator-catalog:${RELEASE_TAG} | jq -r .Digest
gh attestation verify oci://ghcr.io/cuppett/mysql-dba-operator:${RELEASE_TAG} --repo cuppett/mysql-dba-operator
```

## Community catalog

`config/community/ci.yaml` is the `ci.yaml` for
`community-operators-prod/operators/mysql-dba-operator`; take `manifests/` and
`metadata/` from the generated bundle. The submission is a separate pull request.
