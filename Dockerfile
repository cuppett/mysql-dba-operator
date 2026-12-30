# Build the manager binary.
# Red Hat Hardened Images (Project Hummingbird) via the anonymous access
# endpoint - registry.redhat.com itself requires a Red Hat login, which CI and
# CodeBuild do not carry.
FROM --platform=$BUILDPLATFORM registry.access.redhat.com/hi/go:1.27 AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

# Copy the go source (relies on .dockerignore to filter)
COPY cmd/ cmd/
COPY api/ api/
COPY internal/ internal/
COPY orm/ orm/

# Build natively on BUILDPLATFORM and cross-compile to TARGETOS/TARGETARCH.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o manager ./cmd

# Use the Red Hat Hardened Images static base to package the manager binary.
# It carries no shell and no glibc - only CA certs and tzdata - which is all a
# static CGO_ENABLED=0 binary needs. See https://images.redhat.com/ for the
# Hardened Images catalog. Pulled anonymously from registry.access.redhat.com;
# no mirror row or registry credentials involved.
FROM registry.access.redhat.com/hi/static:latest

LABEL maintainer="Stephen Cuppett <steve@cuppett.com>" \
      org.opencontainers.image.title="mysql-dba-operator" \
      org.opencontainers.image.description="Operator for managing MySQL connections, databases & users" \
      org.opencontainers.image.source="https://github.com/cuppett/mysql-dba-operator"

WORKDIR /
COPY --from=builder /workspace/manager .
USER 65532:65532

ENTRYPOINT ["/manager"]
