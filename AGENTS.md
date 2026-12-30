# mysql-dba-operator - AI Agent Guide

Everything an agent needs before changing this repository: what it is, where the
rules live, and the checks that must pass.

## What this operator is

It manages databases, users, grants and connection Secrets **inside MySQL and
MariaDB servers that already exist**. It never provisions servers (ADR-0001).
Its authority over server objects is a control-schema ledger (`zz_dba_operator`)
on the server, plus CEL rules in the CRDs and conditions written by the
reconciler. There is no admission webhook.

Read these before designing anything:

- `docs/adr/README.md` — the decisions and why they were made (23 ADRs).
- `docs/OPERATIONS.md` — ledger administration procedures (adoption, moves,
  releasing names).
- `README.md` — the API reference, resource by resource.
- `docs/api-review/` — the v1alpha1 findings and the v2alpha1 proposal.

## Project structure

```
cmd/main.go, cmd/options.go      Manager entry, flags, namespace validation
api/v2alpha1/*_types.go          CRD schemas (+ kubebuilder markers, CEL rules)
api/v2alpha1/zz_generated.*      Auto-generated (DO NOT EDIT)
internal/controller/*.go         Reconciliation logic (database, databaseuser,
                                 adminconnection, connection)
orm/*.go                         SQL, ledger model, pooled connections, limits
config/crd/bases/*.yaml          Generated CRDs (DO NOT EDIT)
config/rbac/role.yaml            Generated RBAC (DO NOT EDIT)
config/rbac/*_role.yaml          Hand-written roles (manager auth, human roles)
config/default/, config/operator/ Install kustomizations (default = operator +
                                 admin namespace)
config/network-policy/           Manager egress policy (DNS, API, TCP 3306)
config/assets/                   112px PNG icon and its 1024px original
config/samples/                  Example CRs (edit these)
hack/                            OLM bundle/catalog/install/release-note scripts
docs/                            ADRs, install, migration, operations, release
test/e2e/                        Kind end-to-end suite (build tag `e2e`)
test/manifests/, test/examples/  Golden-manifest and example tests
```

## Critical rules

### Never edit these (generated)
- `config/crd/bases/*.yaml`, `config/rbac/role.yaml` — from `make manifests`
- `**/zz_generated.*.go` — from `make generate`
- `PROJECT` — kubebuilder metadata

### Design invariants (do not break)
- **The ledger is the authority.** Ownership checks, tombstone claims and name
  allocation go through `internal/controller/names.go`, `accounts.go` and
  `orm/model.go`; a name is only created, changed, adopted or dropped for the row
  that owns it. Ledger identity reads and all writes are scoped by `cluster_id`
  (`= BINARY ?`); tombstone claims are deliberately read unscoped (ADR-0016).
- **No webhook.** Object-local and immutable rules are CEL in the CRD schema
  (use the field form `has(self.field)`; validate optional fields at the
  spec/object level); cross-resource and live-server facts are reconciler
  conditions (ADR-0004). A bad CEL rule fails CRD installation, not just admission.
- **Namespace split.** The operator namespace (`mysql-dba-operator-system`) and
  the admin namespace (`mysql-dba-operator-admin`) must differ and neither may
  be watched (ADR-0007, ADR-0008). `--admin-namespace` is required.
- **Secrets are read live** and never logged, never written to status, never in
  error text. The cache holds Secret metadata only (ADR-0010).
- **Two reclaim axes**, `data` and `binding`, resolved spec → AdminConnection
  default → `Delete`; defaults are `Delete`/`Delete` even for adopted objects.
- **No operator flag** may restore a behaviour that is itself the vulnerability
  (deleting ledger rows on finalize, dropping tombstones).
- **API changes** follow the OpenShift API conventions and must pass
  `make lint-api` with 0 issues. Godoc on a field starts with the lowercase json
  name; optional struct fields are value types with `omitzero`; a struct with no
  required field needs `+kubebuilder:validation:MinProperties=1`.
- **Never add a column for a feature that has not started**; a later feature
  brings its own migration, tested against an old-shape table on both flavors.

### Programming conventions
- Logging: Kubernetes message style — capitalised, no trailing period, active
  voice, object type named, balanced key/value pairs. `make lint` runs
  `logcheck` and enforces it.
- Go style: `make lint` runs golangci-lint v2 (revive, modernize, staticcheck,
  gocyclo, dupl, lll, ginkgolinter, logcheck, and `depguard` bans `sort` in
  favour of `slices`). Fix findings; do not add blanket exclusions.
- Tests: Ginkgo/Gomega. Unit and envtest specs run against a real server
  container; `test/manifests` renders the kustomizations with kustomize and
  asserts on the objects. Test fixtures may repeat literals — that is excluded.
- No commit may contain a credential, token or personal account id.

## Commands

```bash
make manifests generate      # after editing *_types.go or markers
make lint                    # golangci-lint (custom build with logcheck)
make lint-config             # verify the linter configuration itself
make lint-api                # kube-api-linter with the OpenShift API policy
make build                   # build bin/manager
make test                    # envtest + testcontainers suite (needs a DB image)
make test-e2e                # Kind suite: builds image, deploys, runs MariaDB
make verify-manifests        # render config/default and every example
```

`make test` needs a container runtime for the database server:

```bash
export DOCKER_HOST="unix:///run/user/$(id -u)/podman/podman.sock"
export TESTCONTAINERS_RYUK_DISABLED=true
export MYSQL_IMAGE=ghcr.io/cuppett/mariadb:11.4
make test
```

The CI matrix is the support statement (ADR-0021): MariaDB 10.11/11.4/11.8/12.3
and MySQL 8.4/9.7, on envtest 1.36 and 1.37. `ENVTEST_K8S_VERSION` selects the
Kubernetes version; `MYSQL_IMAGE` the server. Before adding a server version,
add its CI cell.

The Kind suite (`make test-e2e`) needs `kind` and either podman or docker
(`CONTAINER_TOOL`), creates cluster `mysql-dba-operator-test-e2e`, builds the
manager image, deploys the default install and runs MariaDB in-cluster. It is
the only place the real image, the NetworkPolicy and the ClusterRole are
exercised together.

## Definition of done

- `make manifests generate` produces no diff.
- `make lint-config lint lint-api` → 0 issues.
- `make build` and `go vet ./...` clean.
- `make test` green for at least the default cell; `make test-e2e` for changes
  to manifests, RBAC, the NetworkPolicy or the Dockerfile.
- ADR added or amended when a decision changed; docs updated when flags,
  namespaces, roles or procedures changed.

## References

- Kubebuilder book: https://book.kubebuilder.io
- Logging conventions:
  https://github.com/kubernetes/community/blob/master/contributors/devel/sig-instrumentation/logging.md#message-style-guidelines
- API conventions:
  https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md
- OpenShift API rules: the `kube-api-linter` policy in `.golangci-kal.yaml`
