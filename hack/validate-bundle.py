#!/usr/bin/env python3
"""Validate generated registry+v1 OLM bundle against community-operators-prod requirements.

Usage:
  python3 hack/validate-bundle.py [BUNDLE_DIR]
"""
import json
import pathlib
import sys

PKG = "mysql-dba-operator"
EXPECTED_CRDS = {
    "adminconnections.mysql.apps.cuppett.dev": "AdminConnection",
    "connections.mysql.apps.cuppett.dev": "Connection",
    "databases.mysql.apps.cuppett.dev": "Database",
    "databaseusers.mysql.apps.cuppett.dev": "DatabaseUser",
    "ownershipgrants.mysql.apps.cuppett.dev": "OwnershipGrant",
}
MAX_ICON_BYTES = 10 * 1024


def main():
    bundle_dir = pathlib.Path(sys.argv[1]) if len(sys.argv) > 1 else pathlib.Path("dist/bundle")
    csv_path = bundle_dir / "manifests" / f"{PKG}.clusterserviceversion.yaml"
    ann_path = bundle_dir / "metadata" / "annotations.yaml"
    cf_path = bundle_dir / "Containerfile"

    for p in (csv_path, ann_path, cf_path):
        if not p.exists():
            sys.exit(f"missing bundle artifact: {p}")

    csv = json.loads(csv_path.read_text())
    ann = json.loads(ann_path.read_text())["annotations"]
    cf = cf_path.read_text()

    errors = []

    # Required CSV metadata annotations
    csv_ann = csv["metadata"].get("annotations") or {}
    for key in (
        "alm-examples",
        "capabilities",
        "categories",
        "containerImage",
        "createdAt",
        "description",
        "operatorframework.io/suggested-namespace",
        "repository",
        "support",
    ):
        if not csv_ann.get(key):
            errors.append(f"CSV missing annotation {key}")

    # Required 3-section description ordering for community-operators-prod
    desc = csv["spec"].get("description") or ""
    for heading in ("## About", "## Features and Usage", "## Prerequisites"):
        if heading not in desc:
            errors.append(f"CSV spec.description missing required section {heading!r}")

    # Provider must name the author, not "Community".
    provider = (csv["spec"].get("provider") or {}).get("name") or ""
    if provider != "Stephen Cuppett":
        errors.append(f"CSV spec.provider.name is {provider!r}, want 'Stephen Cuppett'")
    if csv_ann.get("support") != "Stephen Cuppett":
        errors.append(f"CSV support annotation is {csv_ann.get('support')!r}, want 'Stephen Cuppett'")

    # Icon: PNG, small enough for OperatorHub, and present
    icons = csv["spec"].get("icon") or []
    if not icons:
        errors.append("CSV missing spec.icon")
    for icon in icons:
        if icon.get("mediatype") != "image/png":
            errors.append(f"CSV icon mediatype is {icon.get('mediatype')!r}, want image/png")
        size = len(icon.get("base64data") or "") * 3 // 4
        if size == 0:
            errors.append("CSV icon has no data")
        if size > MAX_ICON_BYTES:
            errors.append(f"CSV icon is {size} bytes, over the {MAX_ICON_BYTES} byte OperatorHub limit")

    # Exactly the five CRDs, each with descriptors.
    manifests_dir = bundle_dir / "manifests"
    shipped = sorted(p.name for p in manifests_dir.glob("mysql.apps.cuppett.dev_*.yaml"))
    if len(shipped) != len(EXPECTED_CRDS):
        errors.append(f"bundle ships {len(shipped)} CRDs, want {len(EXPECTED_CRDS)}: {shipped}")
    owned = (csv["spec"].get("customresourcedefinitions") or {}).get("owned") or []
    got = {c.get("name"): c.get("kind") for c in owned}
    if got != EXPECTED_CRDS:
        errors.append(f"CSV owned CRDs are {got}, want {EXPECTED_CRDS}")
    for crd in owned:
        if not crd.get("specDescriptors") or not crd.get("statusDescriptors"):
            errors.append(f"CSV owned CRD {crd.get('name')} missing specDescriptors or statusDescriptors")

    # The manager egress NetworkPolicy must be bundled and select the manager pod.
    pol_path = manifests_dir / "mysql-dba-operator-networkpolicy.json"
    if not pol_path.exists():
        errors.append("bundle does not ship the manager NetworkPolicy")
    else:
        pol = json.loads(pol_path.read_text())
        sel = ((pol.get("spec") or {}).get("podSelector") or {}).get("matchLabels") or {}
        tmpl_labels = ((csv["spec"]["install"]["spec"]["deployments"][0]["spec"]["template"]["metadata"] or {}).get("labels")) or {}
        if sel != {"control-plane": "controller-manager"} or not sel.items() <= tmpl_labels.items():
            errors.append(f"NetworkPolicy podSelector {sel} does not match the CSV manager pod labels {tmpl_labels}")

    # The manager image must be digest-pinned in containerImage and the deployment.
    if "@sha256:" not in csv_ann.get("containerImage", ""):
        errors.append(f"containerImage is not digest-pinned: {csv_ann.get('containerImage')}")
    related = csv["spec"].get("relatedImages") or []
    if not related:
        errors.append("CSV spec.relatedImages is empty")
    for img in related:
        if "@sha256:" not in img.get("image", ""):
            errors.append(f"relatedImage {img.get('name')} is not digest-pinned: {img.get('image')}")

    # Security invariant: zero bind/escalate/wildcards in CSV permissions
    install_spec = csv["spec"]["install"]["spec"]
    for scope_key in ("permissions", "clusterPermissions"):
        for perm in install_spec.get(scope_key) or []:
            for rule in perm.get("rules") or []:
                for field in ("apiGroups", "resources", "verbs"):
                    vals = rule.get(field) or []
                    if "*" in vals:
                        errors.append(f"CSV {scope_key} contains wildcard in {field}: {rule}")
                for bad_verb in ("bind", "escalate"):
                    if bad_verb in (rule.get("verbs") or []):
                        errors.append(f"CSV {scope_key} contains forbidden verb {bad_verb}: {rule}")

    # Deployment must pass the admin namespace and read its own from the Downward API.
    deployments = install_spec.get("deployments") or []
    if len(deployments) != 1:
        errors.append(f"CSV has {len(deployments)} deployments, want 1")
    else:
        container = deployments[0]["spec"]["template"]["spec"]["containers"][0]
        args = container.get("args") or []
        if not any(a.startswith("--admin-namespace=") for a in args):
            errors.append("CSV deployment manager args do not set --admin-namespace")
        env_names = [e.get("name") for e in container.get("env") or []]
        if "NAMESPACE" not in env_names:
            errors.append("CSV deployment manager has no NAMESPACE env from the Downward API")

    # Bundle annotations & arch/OS labels
    if not ann.get("com.redhat.openshift.versions"):
        errors.append("metadata/annotations.yaml missing com.redhat.openshift.versions")
    for lbl in (
        'com.redhat.openshift.versions="',
        'operatorframework.io/arch.amd64="supported"',
        'operatorframework.io/arch.arm64="supported"',
        'operatorframework.io/os.linux="supported"',
    ):
        if lbl not in cf:
            errors.append(f"Bundle Containerfile missing required label {lbl}")

    if errors:
        for e in errors:
            print(f"ERROR: {e}", file=sys.stderr)
        sys.exit(1)

    print(f"Bundle validation PASSED ({csv['metadata']['name']}, {len(related)} digest-pinned relatedImages)")


if __name__ == "__main__":
    main()
