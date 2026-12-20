#!/bin/sh
# Copy the matching chatmesh binary from dist/ to ~/.local/bin/chatmesh on a
# host, optionally join a network with an invite, optionally start the node.
# Usage: scripts/push-install.sh <ssh-host> [invite] [--up] [-- extra join flags]
#   e.g. scripts/push-install.sh gpu1 chatmesh1-... --up -- --name gpu1
# (install.sh at the repository root installs from GitHub Releases instead.)
# Nothing is started unless --up is given.
set -eu
[ $# -ge 1 ] || { echo "usage: $0 <ssh-host> [invite] [--up] [-- join flags]" >&2; exit 2; }
host=$1; shift
invite=""
up=0
while [ $# -gt 0 ]; do
  case $1 in
    --up) up=1; shift ;;
    --) shift; break ;;
    *) invite=$1; shift ;;
  esac
done
cd "$(dirname "$0")/.."
ssh_() { ssh -T -o BatchMode=yes "$host" "$@"; }

uname_s=$(ssh_ uname -s | tr 'A-Z' 'a-z')
case $(ssh_ uname -m) in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "unsupported architecture on $host" >&2; exit 1 ;;
esac
bin=$(ls -t dist/chatmesh-*-"$uname_s"-"$arch" 2>/dev/null | head -n 1 || true)
[ -n "$bin" ] || { echo "no dist/chatmesh-*-$uname_s-$arch; run scripts/build.sh first" >&2; exit 1; }

echo "installing $bin on $host"
ssh_ 'mkdir -p ~/.local/bin'
scp -q -o BatchMode=yes "$bin" "$host":.local/bin/chatmesh.new
ssh_ 'chmod 755 ~/.local/bin/chatmesh.new && mv ~/.local/bin/chatmesh.new ~/.local/bin/chatmesh && ~/.local/bin/chatmesh version'

if [ -n "$invite" ]; then
  # shellcheck disable=SC2029
  ssh_ "~/.local/bin/chatmesh join '$invite' $*"
fi
if [ "$up" = 1 ]; then
  ssh_ '~/.local/bin/chatmesh up -d'
fi
