#!/usr/bin/env python3
"""Wrap the release binaries in dist/ as Python wheels, one per platform.

The wheel holds nothing but the chatmesh binary (installed as a script) and
metadata, so `pip install chatmesh-cli`, `uv tool install chatmesh-cli` or
`pipx install chatmesh-cli` put the same static binary on PATH that the
GitHub release ships. There is no Python code and no dependency.

Usage: scripts/build-wheels.py [version]   (default: the VERSION file)
Reads  dist/chatmesh-v<version>-<os>-<arch>, writes dist/wheels/*.whl.
Standard library only.
"""
import base64
import hashlib
import sys
import zipfile
from pathlib import Path

NAME = "chatmesh-cli"
DIST = "chatmesh_cli"
ROOT = Path(__file__).resolve().parent.parent

# Go builds are static (CGO_ENABLED=0): one Linux binary serves glibc and musl.
PLATFORMS = {
    "linux-amd64": "manylinux_2_17_x86_64.manylinux2014_x86_64.musllinux_1_1_x86_64",
    "linux-arm64": "manylinux_2_17_aarch64.manylinux2014_aarch64.musllinux_1_1_aarch64",
    "darwin-amd64": "macosx_11_0_x86_64",
    "darwin-arm64": "macosx_11_0_arm64",
}


def record_line(name: str, data: bytes) -> str:
    digest = base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=").decode()
    return f"{name},sha256={digest},{len(data)}"


def build(version: str, plat: str, tag: str, out: Path) -> Path:
    binary = ROOT / "dist" / f"chatmesh-v{version}-{plat}"
    if not binary.is_file():
        raise SystemExit(f"missing {binary}; run scripts/build.sh first")
    readme = (ROOT / "README.md").read_text(encoding="utf-8")
    info = f"{DIST}-{version}.dist-info"
    metadata = "\n".join([
        "Metadata-Version: 2.1",
        f"Name: {NAME}",
        f"Version: {version}",
        "Summary: Peer-to-peer file sharing and pooled downloads for a small group of machines (the chatmesh binary)",
        "Home-page: https://github.com/ChatArch/ChatMesh",
        "License: MIT",
        "Project-URL: Documentation, https://arch.gh.wzhecnu.cn/ChatMesh/",
        "Project-URL: Source, https://github.com/ChatArch/ChatMesh",
        "Project-URL: Issues, https://github.com/ChatArch/ChatMesh/issues",
        "Classifier: License :: OSI Approved :: MIT License",
        "Classifier: Programming Language :: Go",
        "Classifier: Topic :: System :: Networking",
        "Requires-Python: >=3.7",
        "Description-Content-Type: text/markdown",
        "",
        readme,
    ]).encode()
    wheel = "\n".join([
        "Wheel-Version: 1.0",
        "Generator: chatmesh build-wheels",
        "Root-Is-Purelib: false",
        *[f"Tag: py3-none-{t}" for t in tag.split(".")],
        "",
    ]).encode()
    files = [
        (f"{DIST}-{version}.data/scripts/chatmesh", binary.read_bytes(), 0o755),
        (f"{info}/METADATA", metadata, 0o644),
        (f"{info}/WHEEL", wheel, 0o644),
        (f"{info}/LICENSE", (ROOT / "LICENSE").read_bytes(), 0o644),
    ]
    record = "\n".join([record_line(n, d) for n, d, _ in files] + [f"{info}/RECORD,,", ""]).encode()
    files.append((f"{info}/RECORD", record, 0o644))

    path = out / f"{DIST}-{version}-py3-none-{tag}.whl"
    with zipfile.ZipFile(path, "w", zipfile.ZIP_DEFLATED) as z:
        for name, data, mode in files:
            zi = zipfile.ZipInfo(name, date_time=(2020, 1, 1, 0, 0, 0))
            zi.compress_type = zipfile.ZIP_DEFLATED
            zi.external_attr = (0o100000 | mode) << 16
            z.writestr(zi, data)
    return path


def main() -> None:
    version = sys.argv[1] if len(sys.argv) > 1 else (ROOT / "VERSION").read_text().strip()
    version = version.lstrip("v")
    out = ROOT / "dist" / "wheels"
    out.mkdir(parents=True, exist_ok=True)
    for plat, tag in PLATFORMS.items():
        print(build(version, plat, tag, out))


if __name__ == "__main__":
    main()
