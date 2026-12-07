#!/usr/bin/env python3
"""Create and verify deterministic sound OCI packages."""
import argparse
import subprocess
import hashlib
import io
import json
import os
import base64
import tarfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SOUNDS = ROOT / "assets/sounds"
REPOSITORY = "ghcr.io/guilhem/nabos-sounds"


def sha(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def build(output, sounds=SOUNDS, repository=REPOSITORY):
    output = Path(output)
    output.mkdir(parents=True, exist_ok=True)
    sounds = Path(sounds)
    if not sounds.is_dir():
        raise ValueError(f"sound source is not a directory: {sounds}")
    tarbuf = io.BytesIO()
    with tarfile.open(fileobj=tarbuf, mode="w", format=tarfile.PAX_FORMAT) as tar:
        for path in sorted(sounds.rglob("*")):
            if path.is_symlink():
                raise ValueError(f"symlink is not allowed in sound source: {path}")
            if not path.is_file():
                continue
            info = tar.gettarinfo(str(path), arcname=path.relative_to(sounds).as_posix())
            info.uid = info.gid = 0
            info.uname = info.gname = ""
            info.mtime = 0
            info.mode = 0o755 if path.stat().st_mode & 0o111 else 0o644
            info.pax_headers = {}
            with path.open("rb") as source:
                tar.addfile(info, source)
    # Python may use either zlib or zlib-ng, which emit different bitstreams.
    # Use GNU gzip's encoder and suppress host/time-dependent headers.
    compressed = subprocess.run(["gzip", "-n", "-9", "-c"], input=tarbuf.getvalue(),
                                stdout=subprocess.PIPE, check=True,
                                env={k: v for k, v in os.environ.items() if k != "GZIP"}).stdout
    layer = {"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": sha(compressed), "size": len(compressed)}
    notice = (ROOT / "NOTICE").read_bytes()
    config = json.dumps({"created": "1970-01-01T00:00:00Z", "architecture": "unknown", "os": "unknown", "config": {"Labels": {"org.opencontainers.image.licenses": "GPL-3.0-only (NabOS project only; see NOTICE)", "org.opencontainers.image.notice": base64.b64encode(notice).decode(), "org.opencontainers.image.source": "https://github.com/guilhem/nabos", "org.opencontainers.image.description": "Sound assets from PyNab commit f24d3e1f7c65f7011e49b55c0e9736f3c13434b7; see NOTICE for attribution and scope."}}, "rootfs": {"type": "layers", "diff_ids": [sha(tarbuf.getvalue())]}}, sort_keys=True, separators=(",", ":")).encode()
    config_desc = {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": sha(config), "size": len(config)}
    manifest = json.dumps({"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json", "config": config_desc, "layers": [layer]}, sort_keys=True, separators=(",", ":")).encode()
    (output / "layer.tar.gz").write_bytes(compressed)
    (output / "config.json").write_bytes(config)
    (output / "manifest.json").write_bytes(manifest)
    (output / "lock.json").write_text(json.dumps({"repository": repository, "manifestDigest": sha(manifest), "layerDigest": layer["digest"], "layerSize": layer["size"]}, indent=2) + "\n")


def layout(package_dir, layout_dir, tag):
    """Wrap the exact OCI manifest bytes in an OCI image-layout directory."""
    package_dir, layout_dir = Path(package_dir), Path(layout_dir)
    lock = json.loads((package_dir / "lock.json").read_text())
    digest = lock["manifestDigest"].removeprefix("sha256:")
    layout_dir.mkdir(parents=True, exist_ok=True)
    blobs = layout_dir / "blobs/sha256"
    blobs.mkdir(parents=True, exist_ok=True)
    config = (package_dir / "config.json").read_bytes()
    manifest = (package_dir / "manifest.json").read_bytes()
    layer = (package_dir / "layer.tar.gz").read_bytes()
    for data, expected in ((config, json.loads(manifest)["config"]["digest"]),
                           (layer, lock["layerDigest"]), (manifest, lock["manifestDigest"])):
        actual = sha(data)
        if actual != expected:
            raise ValueError(f"digest mismatch: expected {expected}, got {actual}")
        (blobs / actual.removeprefix("sha256:")).write_bytes(data)
    (layout_dir / "oci-layout").write_text('{"imageLayoutVersion":"1.0.0"}\n')
    index = {"schemaVersion": 2, "manifests": [{"mediaType": "application/vnd.oci.image.manifest.v1+json",
             "digest": lock["manifestDigest"], "size": len(manifest),
             "annotations": {"org.opencontainers.image.ref.name": tag}}]}
    (layout_dir / "index.json").write_text(json.dumps(index, sort_keys=True, separators=(",", ":")) + "\n")


def verify():
    import tempfile
    with tempfile.TemporaryDirectory() as tmp:
        build(tmp)
        expected = json.loads((ROOT / "soundpack/lock.json").read_text())
        actual = json.loads((Path(tmp) / "lock.json").read_text())
        if expected != actual:
            raise SystemExit(f"lock metadata differs: expected {expected}, got {actual}")


def main():
    parser = argparse.ArgumentParser()
    sub = parser.add_subparsers(dest="command", required=True)
    b = sub.add_parser("build"); b.add_argument("--output", required=True)
    b.add_argument("--sounds", type=Path, default=SOUNDS)
    b.add_argument("--repository", default=REPOSITORY)
    l = sub.add_parser("layout"); l.add_argument("--package", required=True); l.add_argument("--output", required=True); l.add_argument("--tag", required=True)
    sub.add_parser("verify")
    args = parser.parse_args()
    if args.command == "build": build(args.output, args.sounds, args.repository)
    elif args.command == "layout": layout(args.package, args.output, args.tag)
    else: verify()

if __name__ == "__main__":
    main()