# ADR-0020: Red Hat Hardened Images and a multi-arch cross-compiled build

- **Status:** Accepted
- **Date:** 2026-12-30

## Context

The manager image was built on UBI/golang base images with a shell and a full
package set, and built for the host architecture only. A static Go binary needs
neither a shell nor a C library, and the release must run on arm64 as well as
amd64 (#218).

## Decision

- The build stage is `registry.access.redhat.com/hi/go` and the runtime stage is
  `registry.access.redhat.com/hi/static` (Red Hat Hardened Images, pulled
  anonymously from `registry.access.redhat.com` so CI needs no registry login).
- The build stage runs on `$BUILDPLATFORM` and cross-compiles to
  `$TARGETOS`/`$TARGETARCH` with `CGO_ENABLED=0`, `-trimpath` and
  `-ldflags="-s -w"`; the image runs as UID 65532 with no shell and no package
  manager.
- The release publishes a multi-arch (`amd64` + `arm64`) manager image with
  provenance attestation.

## Consequences

- **Positive:** Minimal runtime surface: no shell, no glibc, only CA
  certificates and tzdata; arm64 releases build without emulation.
- **Trade-offs / limitations:** Nothing can be exec'd into the runtime image for
  debugging; diagnostics come from logs and the health endpoints.
