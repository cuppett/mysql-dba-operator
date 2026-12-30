#!/usr/bin/env python3
"""Render a self-contained OpenShift/OLM install manifest for a release.

Usage:
  python3 hack/render-install.py VERSION CATALOG_IMAGE@sha256:... OUT_FILE
"""
import pathlib
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
OPERATOR_NAMESPACE = "mysql-dba-operator-system"
ADMIN_NAMESPACE = "mysql-dba-operator-admin"


def main():
    if len(sys.argv) != 4:
        sys.exit("usage: render-install.py VERSION CATALOG_IMAGE@sha256:... OUT_FILE")

    version = sys.argv[1].lstrip("v")
    catalog_ref = sys.argv[2]
    out_path = pathlib.Path(sys.argv[3])

    if "@sha256:" not in catalog_ref:
        sys.exit(f"catalog image must be digest-pinned: {catalog_ref}")

    manifest = f"""# MySQL DBA Operator v{version} — OLM install manifest
# Operator namespace: {OPERATOR_NAMESPACE} (OwnNamespace OperatorGroup)
# Admin namespace:    {ADMIN_NAMESPACE} (central AdminConnections and their Secrets)
apiVersion: v1
kind: Namespace
metadata:
  name: {OPERATOR_NAMESPACE}
  labels:
    app.kubernetes.io/part-of: mysql-dba-operator
---
apiVersion: v1
kind: Namespace
metadata:
  name: {ADMIN_NAMESPACE}
  labels:
    app.kubernetes.io/part-of: mysql-dba-operator
---
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: mysql-dba-operator-own
  namespace: {OPERATOR_NAMESPACE}
spec:
  targetNamespaces:
    - {OPERATOR_NAMESPACE}
---
apiVersion: operators.coreos.com/v1alpha1
kind: CatalogSource
metadata:
  name: mysql-dba-operator-catalog
  namespace: {OPERATOR_NAMESPACE}
  annotations:
    openshift.io/required-scc: restricted-v2
spec:
  displayName: MySQL DBA Operator
  publisher: Stephen Cuppett
  sourceType: grpc
  image: {catalog_ref}
  grpcPodConfig:
    securityContextConfig: restricted
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: mysql-dba-operator
  namespace: {OPERATOR_NAMESPACE}
spec:
  channel: alpha
  installPlanApproval: Manual
  name: mysql-dba-operator
  source: mysql-dba-operator-catalog
  sourceNamespace: {OPERATOR_NAMESPACE}
  startingCSV: mysql-dba-operator.v{version}
"""
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(manifest)
    print(f"Wrote OLM install manifest to {out_path}")


if __name__ == "__main__":
    main()
