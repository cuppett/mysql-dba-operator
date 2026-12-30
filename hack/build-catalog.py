#!/usr/bin/env python3
"""Build and validate a multi-arch File-Based Catalog (FBC) for mysql-dba-operator.

Usage:
  # Discover the latest CSV in an existing FBC catalog image (prints empty string if none):
  python3 hack/build-catalog.py --prev-csv --previous-catalog ghcr.io/cuppett/mysql-dba-operator-catalog:latest --version 0.2.0

  # Build/update the FBC catalog directory + Containerfile and validate with opm:
  python3 hack/build-catalog.py --version 0.2.0 --bundle-ref ghcr.io/cuppett/mysql-dba-operator-bundle@sha256:... --out-dir dist/catalog [--previous-catalog ...] [--opm /path/to/opm] [--container-tool docker]
"""
import argparse
import json
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile

ROOT = pathlib.Path(__file__).resolve().parent.parent
PKG = "mysql-dba-operator"
CHANNEL = "alpha"
REPO_URL = "https://github.com/cuppett/mysql-dba-operator"
OPM_IMAGE = "quay.io/operator-framework/opm@sha256:b32d3891616662620da08d7f0ec42c2e69fa2de43427dc975d35b12f7a969a0f"


def yq_json_docs(text: str):
    out = subprocess.check_output(["yq", "-o=json", "."], input=text, text=True)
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


def extract_previous_configs(catalog_ref: str, dest: pathlib.Path, tool: str) -> bool:
    if not catalog_ref:
        return False
    pull = subprocess.run([tool, "pull", catalog_ref], capture_output=True, text=True)
    if pull.returncode != 0:
        return False
    cid = subprocess.check_output([tool, "create", catalog_ref], text=True).strip()
    try:
        dest.mkdir(parents=True, exist_ok=True)
        subprocess.check_call([tool, "cp", f"{cid}:/configs/.", str(dest)])
    finally:
        subprocess.run([tool, "rm", cid], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    return (dest / PKG / "index.yaml").exists()


def find_previous_csv(index_path: pathlib.Path, target_version: str) -> str:
    if not index_path.exists():
        return ""
    docs = yq_json_docs(index_path.read_text())
    target_csv = f"{PKG}.v{target_version}"
    for doc in docs:
        if doc.get("schema") == "olm.channel" and doc.get("name") == CHANNEL:
            entries = doc.get("entries") or []
            # If re-publishing the same version, preserve its own replaces pointer.
            for entry in entries:
                if entry.get("name") == target_csv:
                    return entry.get("replaces", "")
            # Otherwise find the channel head (an entry not replaced by any other entry).
            replaced = {e.get("replaces") for e in entries if e.get("replaces")}
            heads = [e["name"] for e in entries if e.get("name") and e["name"] not in replaced]
            if heads:
                return heads[-1]
            if entries:
                return entries[-1].get("name", "")
    return ""


def upsert_catalog(index_path: pathlib.Path, version: str, rendered_bundle_yaml: str, replaces: str):
    docs = yq_json_docs(index_path.read_text())
    csv_name = f"{PKG}.v{version}"
    bundle_docs = yq_json_docs(rendered_bundle_yaml)
    if not bundle_docs:
        sys.exit("opm render produced no documents")

    # Remove any existing bundle doc for this exact CSV (idempotent rebuild)
    filtered = [
        d for d in docs
        if not (d.get("schema") == "olm.bundle" and d.get("name") == csv_name)
    ]

    channel_doc = None
    for d in filtered:
        if d.get("schema") == "olm.channel" and d.get("name") == CHANNEL:
            channel_doc = d
            break

    entry = {"name": csv_name}
    if replaces:
        entry["replaces"] = replaces

    if channel_doc is None:
        channel_doc = {
            "schema": "olm.channel",
            "package": PKG,
            "name": CHANNEL,
            "entries": [entry],
        }
        filtered.append(channel_doc)
    else:
        entries = [e for e in (channel_doc.get("entries") or []) if e.get("name") != csv_name]
        entries.append(entry)
        channel_doc["entries"] = entries

    filtered.extend(bundle_docs)

    yaml_parts = []
    for d in filtered:
        part = subprocess.check_output(["yq", "-P", "-o=yaml", "."], input=json.dumps(d), text=True).strip()
        yaml_parts.append(part)
    index_path.write_text("---\n" + "\n---\n".join(yaml_parts) + "\n")


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--version", required=True)
    p.add_argument("--bundle-ref", default="")
    p.add_argument("--out-dir", default=str(ROOT / "dist" / "catalog"))
    p.add_argument("--previous-catalog", default="")
    p.add_argument("--opm", default="opm")
    p.add_argument("--container-tool", default="docker")
    p.add_argument("--prev-csv", action="store_true", help="Print previous channel head CSV and exit")
    args = p.parse_args()

    version = args.version.lstrip("v")
    if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.]+)?", version):
        sys.exit(f"invalid semver version: {version}")

    if args.prev_csv:
        with tempfile.TemporaryDirectory() as td:
            cfg_dir = pathlib.Path(td) / "configs"
            if extract_previous_configs(args.previous_catalog, cfg_dir, args.container_tool):
                print(find_previous_csv(cfg_dir / PKG / "index.yaml", version))
            else:
                print("")
        return

    if "@sha256:" not in args.bundle_ref:
        sys.exit(f"--bundle-ref must be digest-pinned: {args.bundle_ref}")

    out = pathlib.Path(args.out_dir)
    if out.exists():
        shutil.rmtree(out)
    configs_dir = out / "configs"
    pkg_dir = configs_dir / PKG
    pkg_dir.mkdir(parents=True)
    index_path = pkg_dir / "index.yaml"

    replaces = ""
    if extract_previous_configs(args.previous_catalog, configs_dir, args.container_tool):
        replaces = find_previous_csv(index_path, version)
    else:
        icon_path = ROOT / "config" / "assets" / "mysql-dba-operator-icon.png"
        readme_path = ROOT / "README.md"
        init_yaml = subprocess.check_output(
            [
                args.opm, "init", PKG,
                f"--default-channel={CHANNEL}",
                f"--description={readme_path}",
                f"--icon={icon_path}",
                "-o", "yaml",
            ],
            text=True,
        )
        index_path.write_text(init_yaml)

    rendered = subprocess.check_output([args.opm, "render", args.bundle_ref, "-o", "yaml"], text=True)
    upsert_catalog(index_path, version, rendered, replaces)

    subprocess.check_call([args.opm, "validate", str(configs_dir)])

    containerfile = f"""FROM {OPM_IMAGE}
ENTRYPOINT ["/bin/opm"]
CMD ["serve", "/configs", "--cache-dir=/tmp/cache"]
ADD configs /configs
RUN ["/bin/opm", "serve", "/configs", "--cache-dir=/tmp/cache", "--cache-only"]
LABEL operators.operatorframework.io.index.configs.v1=/configs \\
      org.opencontainers.image.source="{REPO_URL}" \\
      org.opencontainers.image.title="{PKG}-catalog" \\
      org.opencontainers.image.version="v{version}" \\
      org.opencontainers.image.description="Multi-arch File-Based Catalog (FBC) for mysql-dba-operator"
"""
    (out / "Containerfile").write_text(containerfile)
    print(f"Generated validated FBC catalog for {PKG}.v{version} (replaces={replaces or 'none'}) at {out}")


if __name__ == "__main__":
    main()