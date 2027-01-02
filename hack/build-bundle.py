#!/usr/bin/env python3
"""Generate an SDK-free registry+v1 OLM bundle compatible with classic OLM and OLM v1.

Usage:
  python3 hack/build-bundle.py VERSION MANAGER_IMAGE@sha256:... [OUT_DIR] [REPLACES_CSV]

Reads:
  - config/crd/bases/mysql.apps.cuppett.dev_*.yaml (all five CRDs)
  - config/rbac/role.yaml (manager-role and metrics-auth-role ClusterRoles)
  - config/rbac/leader_election_role.yaml (namespace Role)
  - config/assets/mysql-dba-operator-icon.png
"""
import base64
import datetime
import json
import pathlib
import re
import shutil
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
REPO_URL = "https://github.com/cuppett/mysql-dba-operator"
PKG = "mysql-dba-operator"
CHANNELS = "alpha"
DEFAULT_CHANNEL = "alpha"
OPERATOR_NAMESPACE = "mysql-dba-operator-system"
ADMIN_NAMESPACE = "mysql-dba-operator-admin"
SA_NAME = "mysql-dba-operator-controller-manager"

CRDS = [
    ("adminconnections.mysql.apps.cuppett.dev", "v2alpha1", "AdminConnection"),
    ("connections.mysql.apps.cuppett.dev", "v2alpha1", "Connection"),
    ("databases.mysql.apps.cuppett.dev", "v2alpha1", "Database"),
    ("databaseusers.mysql.apps.cuppett.dev", "v2alpha1", "DatabaseUser"),
    ("ownershipgrants.mysql.apps.cuppett.dev", "v2alpha1", "OwnershipGrant"),
]


def yq_json_docs(path: pathlib.Path):
    out = subprocess.check_output(["yq", "-o=json", ".", str(path)], text=True)
    dec = json.JSONDecoder()
    docs = []
    idx = 0
    n = len(out)
    while idx < n:
        while idx < n and out[idx].isspace():
            idx += 1
        if idx >= n:
            break
        obj, end = dec.raw_decode(out, idx)
        docs.append(obj)
        idx = end
    return docs


def main():
    if len(sys.argv) not in (3, 4, 5):
        sys.exit("usage: build-bundle.py VERSION MANAGER_IMAGE@sha256:... [OUT_DIR] [REPLACES_CSV]")

    version = sys.argv[1].lstrip("v")
    manager_img = sys.argv[2]
    out = pathlib.Path(sys.argv[3]) if len(sys.argv) >= 4 else ROOT / "dist" / "bundle"
    replaces = sys.argv[4] if len(sys.argv) == 5 else ""

    if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.]+)?", version):
        sys.exit(f"invalid semver version: {version}")
    if "@sha256:" not in manager_img:
        sys.exit(f"manager image must be digest-pinned: {manager_img}")

    rbac_path = ROOT / "config" / "rbac" / "role.yaml"
    leader_path = ROOT / "config" / "rbac" / "leader_election_role.yaml"
    icon_path = ROOT / "config" / "assets" / "mysql-dba-operator-icon.png"
    crd_paths = sorted((ROOT / "config" / "crd" / "bases").glob("mysql.apps.cuppett.dev_*.yaml"))
    for p in (rbac_path, leader_path, icon_path):
        if not p.exists():
            sys.exit(f"missing required input {p}; run `make manifests` first")
    if len(crd_paths) != len(CRDS):
        sys.exit(f"expected {len(CRDS)} CRDs in config/crd/bases, found {len(crd_paths)}")

    cluster_rules = []
    for doc in yq_json_docs(rbac_path):
        if doc.get("kind") == "ClusterRole":
            cluster_rules.extend(doc.get("rules") or [])
    namespace_rules = []
    for doc in yq_json_docs(leader_path):
        if doc.get("kind") == "Role":
            namespace_rules.extend(doc.get("rules") or [])
    if not cluster_rules:
        sys.exit("expected ClusterRole rules in config/rbac/role.yaml")
    if not namespace_rules:
        sys.exit("expected Role rules in config/rbac/leader_election_role.yaml")

    icon_b64 = base64.b64encode(icon_path.read_bytes()).decode("ascii")

    if out.exists():
        shutil.rmtree(out)
    (out / "manifests").mkdir(parents=True)
    (out / "metadata").mkdir(parents=True)

    for crd in crd_paths:
        shutil.copy2(crd, out / "manifests" / crd.name)

    # Ship the manager egress NetworkPolicy with the bundle so OLM applies it
    # too (the plain install gets it via config/default). Strip the namespace:
    # OLM places bundle manifests in the CSV's target namespace.
    pol_path = ROOT / "config" / "network-policy" / "manager-egress-policy.yaml"
    if not pol_path.exists():
        sys.exit(f"missing required input {pol_path}")
    policies = [d for d in yq_json_docs(pol_path) if d and d.get("kind") == "NetworkPolicy"]
    if len(policies) != 1:
        sys.exit(f"expected 1 NetworkPolicy in {pol_path}, found {len(policies)}")
    pol = policies[0]
    pol.setdefault("metadata", {}).pop("namespace", None)
    (out / "manifests" / "mysql-dba-operator-networkpolicy.json").write_text(json.dumps(pol, indent=2) + "\n")

    csv_name = f"{PKG}.v{version}"

    alm_examples = [
        {
            "apiVersion": "mysql.apps.cuppett.dev/v2alpha1",
            "kind": "AdminConnection",
            "metadata": {"name": "db1", "namespace": ADMIN_NAMESPACE},
            "spec": {
                "host": "db1.example.com",
                "adminUser": {"secretKeyRef": {"name": "mysql-admin", "key": "username"}},
                "adminPassword": {"secretKeyRef": {"name": "mysql-admin", "key": "password"}},
                "allowedNamespaces": ["tenant1"],
            },
        },
        {
            "apiVersion": "mysql.apps.cuppett.dev/v2alpha1",
            "kind": "Database",
            "metadata": {"name": "orders", "namespace": "tenant1"},
            "spec": {
                "adminConnection": {"name": "db1", "namespace": ADMIN_NAMESPACE},
                "name": "orders",
                "characterSet": "utf8mb4",
                "reclaimPolicy": {"data": "Retain", "binding": "Retain"},
            },
        },
        {
            "apiVersion": "mysql.apps.cuppett.dev/v2alpha1",
            "kind": "DatabaseUser",
            "metadata": {"name": "orders-app", "namespace": "tenant1"},
            "spec": {
                "adminConnection": {"name": "db1", "namespace": ADMIN_NAMESPACE},
                "username": "orders_app",
                "authentication": {
                    "secretRef": {"name": "orders-app-password", "key": "password"},
                    "generate": {"length": 20},
                },
                "databasePermissions": [
                    {"name": "orders", "grants": ["SELECT", "INSERT", "UPDATE", "DELETE"]},
                ],
            },
        },
        {
            "apiVersion": "mysql.apps.cuppett.dev/v2alpha1",
            "kind": "Connection",
            "metadata": {"name": "orders-app", "namespace": "tenant1"},
            "spec": {
                "adminConnection": {"name": "db1", "namespace": ADMIN_NAMESPACE},
                "databaseUser": "orders-app",
                "database": "orders",
            },
        },
    ]

    labels = {
        "control-plane": "controller-manager",
        "app.kubernetes.io/name": PKG,
    }

    csv_description = (
        "## About MySQL DBA Operator\n\n"
        "The MySQL DBA Operator provisions and reconciles individual databases, database "
        "users, grants and connection Secrets inside MySQL and MariaDB servers that already "
        "exist. It does not provision database servers. Ownership of every server-side object "
        "is tracked in a control database (`zz_dba_operator`) on the server itself, so names "
        "created here are never overridden, commandeered or inadvertently removed by another "
        "namespace or cluster.\n\n"
        "## Features and Usage\n\n"
        "- **Existing servers, no webhook:** point an `AdminConnection` at a MySQL/MariaDB "
        "server (a central one in `" + ADMIN_NAMESPACE + "` may serve other namespaces via "
        "`allowedNamespaces`), then declare `Database`, `DatabaseUser` and `Connection` "
        "resources. Validation is CEL in the CRD schema plus conditions written by the "
        "reconciler; no admission webhook or cert-manager is required.\n"
        "- **Ownership ledger with tombstones:** every object the operator creates is recorded "
        "with its cluster, namespace and UID. `spec.reclaimPolicy` chooses independently "
        "whether the server object is deleted or retained and whether the name is kept bound "
        "to its namespace.\n"
        "- **Explicit adoption:** pre-existing (brownfield) databases and users can be adopted "
        "on purpose (`adopt: true`), observed first and recorded, never reset on first pass.\n"
        "- **Synthesized connection Secrets:** a `Connection` writes the host, port, database, "
        "username, password and URI an application needs, and the operator never logs "
        "credentials or secrets.\n"
        "- **Least privilege:** the manager reads Secrets live with a metadata-only cache, "
        "watches only the namespaces it is scoped to, and runs in its own namespace apart "
        "from `" + ADMIN_NAMESPACE + "`. Human-facing roles (`app-team`, `viewer`, "
        "`adminconnection-editor`) are shipped unbound.\n\n"
        "## Prerequisites\n\n"
        "1. A MySQL (8.4, 9.7) or MariaDB (10.11, 11.4, 11.8, 12.3) server reachable from "
        "the cluster, with an administrative account whose Secrets live in the admin "
        f"namespace `{ADMIN_NAMESPACE}`.\n"
        f"2. The admin namespace `{ADMIN_NAMESPACE}` (created by the release install manifest) "
        "must differ from the operator's own namespace.\n"
        f"3. See the [Installation Guide]({REPO_URL}/blob/main/docs/INSTALL.md) and "
        f"[Operations Guide]({REPO_URL}/blob/main/docs/OPERATIONS.md) for complete setup steps.\n"
    )

    csv = {
        "apiVersion": "operators.coreos.com/v1alpha1",
        "kind": "ClusterServiceVersion",
        "metadata": {
            "name": csv_name,
            "annotations": {
                "alm-examples": json.dumps(alm_examples),
                "capabilities": "Basic Install",
                "categories": "Database",
                "containerImage": manager_img,
                "createdAt": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
                "description": "Manages MySQL/MariaDB databases, users, grants and connection Secrets inside existing database servers.",
                "operatorframework.io/suggested-namespace": OPERATOR_NAMESPACE,
                "operators.operatorframework.io/builder": "mysql-dba-operator-hack",
                "repository": REPO_URL,
                "support": "Stephen Cuppett",
            },
        },
        "spec": {
            "version": version,
            "displayName": "MySQL DBA Operator",
            "description": csv_description,
            "icon": [
                {
                    "base64data": icon_b64,
                    "mediatype": "image/png",
                }
            ],
            "keywords": ["mysql", "mariadb", "database", "dba", "provisioning"],
            "links": [
                {"name": "Repository", "url": REPO_URL},
                {"name": "Installation Guide", "url": f"{REPO_URL}/blob/main/docs/INSTALL.md"},
                {"name": "Operations Guide", "url": f"{REPO_URL}/blob/main/docs/OPERATIONS.md"},
            ],
            "maintainers": [
                {"name": "Stephen Cuppett", "email": "steve@cuppett.com"},
            ],
            "maturity": "alpha",
            "provider": {"name": "Stephen Cuppett", "url": REPO_URL},
            "installModes": [
                {"type": "OwnNamespace", "supported": True},
                {"type": "SingleNamespace", "supported": False},
                {"type": "MultiNamespace", "supported": False},
                {"type": "AllNamespaces", "supported": True},
            ],
            "install": {
                "strategy": "deployment",
                "spec": {
                    "permissions": [
                        {
                            "serviceAccountName": SA_NAME,
                            "rules": namespace_rules,
                        }
                    ],
                    "clusterPermissions": [
                        {
                            "serviceAccountName": SA_NAME,
                            "rules": cluster_rules,
                        }
                    ],
                    "deployments": [
                        {
                            "name": SA_NAME,
                            "spec": {
                                "replicas": 1,
                                "selector": {"matchLabels": labels},
                                "template": {
                                    "metadata": {
                                        "labels": labels,
                                        "annotations": {
                                            "openshift.io/required-scc": "restricted-v2",
                                        },
                                    },
                                    "spec": {
                                        "serviceAccountName": SA_NAME,
                                        "securityContext": {
                                            "runAsNonRoot": True,
                                            "seccompProfile": {"type": "RuntimeDefault"},
                                        },
                                        "containers": [
                                            {
                                                "name": "manager",
                                                "image": manager_img,
                                                "command": ["/manager"],
                                                "args": [
                                                    "--leader-elect",
                                                    "--metrics-bind-address=:8443",
                                                    f"--admin-namespace={ADMIN_NAMESPACE}",
                                                    "--health-probe-bind-address=:8081",
                                                ],
                                                "env": [
                                                    {
                                                        "name": "NAMESPACE",
                                                        "valueFrom": {
                                                            "fieldRef": {"fieldPath": "metadata.namespace"}
                                                        },
                                                    },
                                                ],
                                                "ports": [
                                                    {"name": "health", "containerPort": 8081, "protocol": "TCP"},
                                                    {"name": "metrics", "containerPort": 8443, "protocol": "TCP"},
                                                ],
                                                "livenessProbe": {
                                                    "httpGet": {"path": "/healthz/live", "port": 8081},
                                                    "initialDelaySeconds": 15,
                                                    "periodSeconds": 20,
                                                },
                                                "readinessProbe": {
                                                    "httpGet": {"path": "/readyz", "port": 8081},
                                                    "initialDelaySeconds": 5,
                                                    "periodSeconds": 10,
                                                },
                                                "resources": {
                                                    "requests": {"cpu": "10m", "memory": "32Mi"},
                                                },
                                                "securityContext": {
                                                    "allowPrivilegeEscalation": False,
                                                    "readOnlyRootFilesystem": True,
                                                    "capabilities": {"drop": ["ALL"]},
                                                },
                                            }
                                        ],
                                    },
                                },
                            },
                        }
                    ],
                },
            },
            "customresourcedefinitions": {
                "owned": [
                    {
                        "name": "adminconnections.mysql.apps.cuppett.dev",
                        "version": "v2alpha1",
                        "kind": "AdminConnection",
                        "displayName": "Admin Connection",
                        "description": "A MySQL/MariaDB server the operator may provision objects in.",
                        "specDescriptors": [
                            {
                                "path": "host",
                                "displayName": "Host",
                                "description": "Database server hostname (ignored when endpointConfigMap is set).",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "port",
                                "displayName": "Port",
                                "description": "Database server port, defaulting to 3306.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:number"],
                            },
                            {
                                "path": "allowedNamespaces",
                                "displayName": "Allowed Namespaces",
                                "description": "Namespaces (or trailing-* prefixes) permitted to use this central AdminConnection.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "defaultReclaimPolicy.data",
                                "displayName": "Default Reclaim Policy (Data)",
                                "description": "Retain leaves databases and accounts on the server; Delete drops them.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                        ],
                        "statusDescriptors": [
                            {
                                "path": "conditions",
                                "displayName": "Conditions",
                                "description": "Current lifecycle and validation conditions.",
                                "x-descriptors": ["urn:alm:descriptor:io.kubernetes.conditions"],
                            },
                            {
                                "path": "serverFlavor",
                                "displayName": "Server Flavor",
                                "description": "Detected server flavor (MySQL or MariaDB).",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "controlDatabase",
                                "displayName": "Control Database",
                                "description": "Schema holding the ownership ledger on this server.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                        ],
                    },
                    {
                        "name": "databases.mysql.apps.cuppett.dev",
                        "version": "v2alpha1",
                        "kind": "Database",
                        "displayName": "Database",
                        "description": "A database provisioned inside an AdminConnection's server.",
                        "specDescriptors": [
                            {
                                "path": "adminConnection.name",
                                "displayName": "Admin Connection",
                                "description": "The AdminConnection identifying the server this database lives on.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "name",
                                "displayName": "Database Name",
                                "description": "Name of the database (mutually exclusive with baseName).",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "baseName",
                                "displayName": "Base Name",
                                "description": "Prefix for a generated database name (mutually exclusive with name).",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "characterSet",
                                "displayName": "Character Set",
                                "description": "Character set for the database, validated against the server.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "reclaimPolicy.data",
                                "displayName": "Reclaim Policy (Data)",
                                "description": "Retain leaves the database on the server; Delete drops it.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                        ],
                        "statusDescriptors": [
                            {
                                "path": "conditions",
                                "displayName": "Conditions",
                                "description": "Current lifecycle and validation conditions.",
                                "x-descriptors": ["urn:alm:descriptor:io.kubernetes.conditions"],
                            },
                            {
                                "path": "name",
                                "displayName": "Effective Name",
                                "description": "The database name in use on the server.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "characterSet",
                                "displayName": "Applied Character Set",
                                "description": "The character set observed on the server.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                        ],
                    },
                    {
                        "name": "databaseusers.mysql.apps.cuppett.dev",
                        "version": "v2alpha1",
                        "kind": "DatabaseUser",
                        "displayName": "Database User",
                        "description": "A database account and its grants on an AdminConnection's server.",
                        "specDescriptors": [
                            {
                                "path": "adminConnection.name",
                                "displayName": "Admin Connection",
                                "description": "The AdminConnection identifying the server this account lives on.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "username",
                                "displayName": "Username",
                                "description": "Account name (mutually exclusive with baseName).",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "host",
                                "displayName": "Host",
                                "description": "Host part of the account, as in 'username'@'host' (default %).",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "databasePermissions",
                                "displayName": "Database Permissions",
                                "description": "Databases and the privileges granted on each.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "tlsOptions.required",
                                "displayName": "TLS Requirement",
                                "description": "Whether connections for this account must use TLS.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                        ],
                        "statusDescriptors": [
                            {
                                "path": "conditions",
                                "displayName": "Conditions",
                                "description": "Current lifecycle and validation conditions.",
                                "x-descriptors": ["urn:alm:descriptor:io.kubernetes.conditions"],
                            },
                            {
                                "path": "username",
                                "displayName": "Effective Username",
                                "description": "The account name in use on the server.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                        ],
                    },
                    {
                        "name": "connections.mysql.apps.cuppett.dev",
                        "version": "v2alpha1",
                        "kind": "Connection",
                        "displayName": "Connection",
                        "description": "Connection details synthesized into a Secret for an application.",
                        "specDescriptors": [
                            {
                                "path": "databaseUser",
                                "displayName": "Database User",
                                "description": "The DatabaseUser resource the application connects as.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "database",
                                "displayName": "Database",
                                "description": "The Database resource the application connects to.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "secretName",
                                "displayName": "Secret Name",
                                "description": "Name of the Secret to write (defaults to the Connection's name).",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                        ],
                        "statusDescriptors": [
                            {
                                "path": "conditions",
                                "displayName": "Conditions",
                                "description": "Current lifecycle and validation conditions.",
                                "x-descriptors": ["urn:alm:descriptor:io.kubernetes.conditions"],
                            },
                            {
                                "path": "secretName",
                                "displayName": "Secret Name",
                                "description": "The Secret carrying the connection details.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                        ],
                    },
                    {
                        "name": "ownershipgrants.mysql.apps.cuppett.dev",
                        "version": "v2alpha1",
                        "kind": "OwnershipGrant",
                        "displayName": "Ownership Grant",
                        "description": "Authorization for brownfield adoption or lease-aware takeover of an ownership-ledger name.",
                        "specDescriptors": [
                            {
                                "path": "serverRef.name",
                                "displayName": "Admin Connection",
                                "description": "The AdminConnection whose server holds the ledger row.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "namespace",
                                "displayName": "Namespace",
                                "description": "Namespace authorized to claim the name.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "resource",
                                "displayName": "Resource Kind",
                                "description": "Database or DatabaseUser.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "name",
                                "displayName": "Name",
                                "description": "Server-side database or account name.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                            {
                                "path": "action",
                                "displayName": "Action",
                                "description": "Adopt or Takeover.",
                                "x-descriptors": ["urn:alm:descriptor:com.tectonic.ui:text"],
                            },
                        ],
                        "statusDescriptors": [
                            {
                                "path": "conditions",
                                "displayName": "Conditions",
                                "description": "Current lifecycle and validation conditions.",
                                "x-descriptors": ["urn:alm:descriptor:io.kubernetes.conditions"],
                            },
                        ],
                    },
                ]
            },
            "relatedImages": [{"name": "manager", "image": manager_img}],
        },
    }
    if replaces:
        csv["spec"]["replaces"] = replaces

    (out / "manifests" / f"{PKG}.clusterserviceversion.yaml").write_text(json.dumps(csv, indent=2) + "\n")

    annotations = {
        "operators.operatorframework.io.bundle.mediatype.v1": "registry+v1",
        "operators.operatorframework.io.bundle.manifests.v1": "manifests/",
        "operators.operatorframework.io.bundle.metadata.v1": "metadata/",
        "operators.operatorframework.io.bundle.package.v1": PKG,
        "operators.operatorframework.io.bundle.channels.v1": CHANNELS,
        "operators.operatorframework.io.bundle.channel.default.v1": DEFAULT_CHANNEL,
        "com.redhat.openshift.versions": "v4.18",
    }
    (out / "metadata" / "annotations.yaml").write_text(json.dumps({"annotations": annotations}, indent=2) + "\n")

    arch_labels = {
        "operatorframework.io/arch.amd64": "supported",
        "operatorframework.io/arch.arm64": "supported",
        "operatorframework.io/os.linux": "supported",
    }
    oci_labels = {
        "org.opencontainers.image.source": REPO_URL,
        "org.opencontainers.image.title": f"{PKG}-bundle",
        "org.opencontainers.image.version": f"v{version}",
        "org.opencontainers.image.description": f"OLM registry+v1 bundle for {PKG}",
    }
    all_labels = {**annotations, **arch_labels, **oci_labels}
    containerfile = (
        "FROM scratch\n"
        + "".join(f'LABEL {k}="{v}"\n' for k, v in all_labels.items())
        + "COPY manifests /manifests\nCOPY metadata /metadata\n"
    )
    (out / "Containerfile").write_text(containerfile)
    print(f"Generated OLM bundle {csv_name} at {out} ({len(CRDS)} CRDs)")


if __name__ == "__main__":
    main()
