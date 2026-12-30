#!/usr/bin/env python3
"""Generate structured GitHub Release notes for mysql-dba-operator.

Collects:
  - Digest-pinned GHCR images (manager, bundle, FBC catalog) and upgrade edge
  - Operator changes from git log between the previous tag and HEAD
  - Optional curated per-release migration/breaking notes from docs/release-notes/<tag>.md

Usage:
  python3 hack/generate-release-notes.py \
    --tag v0.4.0 \
    [--prev-tag v0.3.0] \
    [--repo cuppett/mysql-dba-operator] \
    [--manager-ref ghcr.io/...] \
    [--bundle-ref ghcr.io/...] \
    [--catalog-ref ghcr.io/...] \
    [--replaces mysql-dba-operator.v0.3.0] \
    [--migration-notes docs/release-notes/v0.4.0.md] \
    --out dist/release-notes.md
"""
import argparse
import pathlib
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent


def run_git(*args: str, check: bool = True) -> str:
    p = subprocess.run(["git", "-C", str(ROOT), *args], text=True, capture_output=True)
    if check and p.returncode != 0:
        sys.exit(f"git {' '.join(args)} failed: {p.stderr.strip()}")
    return p.stdout.strip()


def find_previous_tag(current_tag: str) -> str:
    tags = [t for t in run_git("tag", "--sort=-v:refname", check=False).splitlines() if t.startswith("v")]
    for t in tags:
        if t != current_tag:
            return t
    return ""


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--tag", required=True)
    ap.add_argument("--prev-tag", default="")
    ap.add_argument("--repo", default="cuppett/mysql-dba-operator")
    ap.add_argument("--manager-ref", default="")
    ap.add_argument("--bundle-ref", default="")
    ap.add_argument("--catalog-ref", default="")
    ap.add_argument("--replaces", default="")
    ap.add_argument("--migration-notes", default="")
    ap.add_argument("--out", required=True)
    args = ap.parse_args()

    tag = args.tag if args.tag.startswith("v") else f"v{args.tag}"
    prev_tag = args.prev_tag or find_previous_tag(tag)

    # Collect operator commits since prev_tag.
    if prev_tag:
        raw_log = run_git("log", f"{prev_tag}..HEAD", "--no-merges", "--format=- %s (`%h`)", check=False)
    else:
        raw_log = run_git("log", "-n", "20", "--no-merges", "--format=- %s (`%h`)", check=False)
    commits = [line for line in raw_log.splitlines() if line]

    notes_path = pathlib.Path(args.migration_notes) if args.migration_notes else (
        ROOT / "docs" / "release-notes" / f"{tag}.md"
    )
    migration_body = notes_path.read_text().strip() if notes_path.exists() else ""

    lines = [f"## MySQL DBA Operator {tag}", ""]

    if args.manager_ref or args.bundle_ref or args.catalog_ref:
        lines.append("### Digest-Pinned GHCR Images")
        if args.manager_ref:
            lines.append(f"- **Manager (`amd64`/`arm64`, Red Hat Hardened Images `hi/static`):** `{args.manager_ref}`")
        if args.bundle_ref:
            lines.append(f"- **OLM Bundle (`registry+v1`):** `{args.bundle_ref}`")
        if args.catalog_ref:
            lines.append(f"- **File-Based Catalog (`amd64`/`arm64`):** `{args.catalog_ref}`")
        lines.append(f"- **Upgrade edge (`replaces`):** `{args.replaces or 'initial release'}`")
        lines.append("")

    lines.append("### Operator Changes")
    if prev_tag:
        lines.append(f"_Changes since `{prev_tag}`:_")
    if commits:
        lines.extend(commits)
    else:
        lines.append("- No operator changes since previous release.")
    lines.append("")

    lines.append("### Upgrade & Migration Notes")
    if migration_body:
        lines.append(migration_body)
    else:
        lines.append(
            "- No breaking operator changes reported for this release. "
            "See [`docs/MIGRATION.md`](https://github.com/"
            f"{args.repo}/blob/main/docs/MIGRATION.md) when upgrading from an earlier API version."
        )
    lines.append("")

    lines.append("### Install on OpenShift (OLM)")
    lines.append("```bash")
    lines.append(
        f"oc apply -f https://github.com/{args.repo}/releases/download/{tag}/mysql-dba-operator-olm-install.yaml"
    )
    lines.append("```")
    lines.append("")
    lines.append("### Install on Kubernetes (plain manifests)")
    lines.append("```bash")
    lines.append(
        f"kubectl apply -f https://github.com/{args.repo}/releases/download/{tag}/mysql-dba-operator-install.yaml"
    )
    lines.append("```")
    lines.append("")

    out_path = pathlib.Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text("\n".join(lines))
    print(f"Wrote release notes for {tag} (prev={prev_tag or 'none'}, commits={len(commits)}) to {out_path}")


if __name__ == "__main__":
    main()
