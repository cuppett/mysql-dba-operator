---
name: install-operator
description: "Use when installing, upgrading, or smoke-testing mysql-dba-operator on a cluster."
metadata:
  version: 1.0.0
  tags: [install, olm, kubernetes, openshift]
---

# Install & smoke-test mysql-dba-operator

Installs the operator and proves it can reach a database server. Read
`docs/INSTALL.md` for the full text; this is the short path.

## Steps

1. Choose the install path:
   - OpenShift/OLM: `oc apply -f .../releases/download/<tag>/mysql-dba-operator-olm-install.yaml`
     (creates `mysql-dba-operator-system` and `mysql-dba-operator-admin`, an
     `OwnNamespace` OperatorGroup, CatalogSource and Subscription), then approve
     the install plan and check `oc get csv -n mysql-dba-operator-system`.
   - Kubernetes: `make deploy IMG=<registry>/mysql-dba-operator:<tag>` or the
     release's `mysql-dba-operator-install.yaml`.
2. Confirm the manager pod is Ready and the admin namespace exists; the manager
   reports `NotReady` (not crash-loop) when `--admin-namespace` is missing,
   malformed or equal to its own namespace.
3. Create the admin credentials Secret in `mysql-dba-operator-admin`, then an
   `AdminConnection` in that namespace naming the host (or an
   `endpointConfigMap`), the credential keys and `allowedNamespaces`.
4. Wait for `AdminConnection` `Ready=True` and note `status.controlDatabase`
   (`zz_dba_operator`).
5. Remember the NetworkPolicy: the manager may egress only to DNS, the API
   server and TCP 3306. An AdminConnection on another port needs the policy
   widened.

## Verify the trust boundary

A `Database` in a namespace not listed in `allowedNamespaces` must end up
`Valid=False` with reason `NamespaceNotPermitted`.
