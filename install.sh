#!/bin/sh
# Install the chatmesh binary for this machine.
#
#   curl -fsSL https://raw.githubusercontent.com/ChatArch/ChatMesh/main/install.sh | sh
#
# Environment:
#   CHATMESH_VERSION   release to install, e.g. v0.2.0 (default: the latest release)
#   CHATMESH_BIN_DIR   where to put the binary (default: $HOME/.local/bin)
#   CHATMESH_BASE_URL  a plain HTTP directory (mirror) holding the release files
#                      and SHA256SUMS, for machines that cannot reach GitHub
#
# The download is checked against SHA256SUMS. Nothing is started and sudo is
# never used.
set -eu

repo=ChatArch/ChatMesh

say() { printf '%s\n' "$*"; }
die() { printf 'chatmesh install: %s\n' "$*" >&2; exit 1; }

case $(uname -s) in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *) die "unsupported system: $(uname -s)" ;;
esac
case $(uname -m) in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) die "unsupported architecture: $(uname -m)" ;;
esac

fetch() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 2 -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$2" "$1"
  else
    die "need curl or wget"
  fi
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  elif command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 -r "$1" | awk '{print $1}'
  else
    die "need sha256sum, shasum or openssl to check the download"
  fi
}

tmp=$(mktemp -d 2>/dev/null || mktemp -d -t chatmesh)
trap 'rm -rf "$tmp"' EXIT
trap 'exit 1' INT TERM

version=${CHATMESH_VERSION:-}
case $version in
  "" | v*) ;;
  *) version=v$version ;;
esac

if [ -n "${CHATMESH_BASE_URL:-}" ]; then
  base=${CHATMESH_BASE_URL%/}
elif [ -n "$version" ]; then
  base=https://github.com/$repo/releases/download/$version
else
  base=https://github.com/$repo/releases/latest/download
fi

fetch "$base/SHA256SUMS" "$tmp/SHA256SUMS" || die "cannot download $base/SHA256SUMS"

if [ -z "$version" ]; then
  # the newest version listed for this platform
  version=$(sed -n "s/^[0-9a-fA-F]\{64\}[ *]*chatmesh-\(v[0-9][0-9.]*[^ ]*\)-$os-$arch\$/\1/p" "$tmp/SHA256SUMS" |
    awk -F'[.v-]' '{printf "%09d%09d%09d %s\n", $2, $3, $4, $0}' | sort | tail -n 1 | cut -d' ' -f2)
  [ -n "$version" ] || die "$base/SHA256SUMS lists no build for $os/$arch"
fi

name=chatmesh-$version-$os-$arch
want=$(awk -v n="$name" '{f = $2; sub(/^\*/, "", f); if (f == n) { print tolower($1); exit }}' "$tmp/SHA256SUMS")
[ -n "$want" ] || die "$name is not listed in $base/SHA256SUMS"

say "downloading $name"
fetch "$base/$name" "$tmp/$name" || die "cannot download $base/$name"
got=$(sha256_of "$tmp/$name")
[ "$got" = "$want" ] || die "checksum mismatch for $name (expected $want, got $got); nothing was installed"

bindir=${CHATMESH_BIN_DIR:-$HOME/.local/bin}
mkdir -p "$bindir"
cp "$tmp/$name" "$bindir/chatmesh.new"
chmod 755 "$bindir/chatmesh.new"
mv -f "$bindir/chatmesh.new" "$bindir/chatmesh"

say "installed $("$bindir/chatmesh" version 2>/dev/null || echo "$name") as $bindir/chatmesh"
case ":$PATH:" in
  *":$bindir:"*) ;;
  *) say "note: $bindir is not on your PATH; add it, for example: export PATH=\"$bindir:\$PATH\"" ;;
esac
say "next: chatmesh init (first machine) or chatmesh join <invite>, then chatmesh up -d"
