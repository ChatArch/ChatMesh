#!/bin/sh
# Copy the source tree to a build host over SSH (build outputs and .git stay here).
# Usage: CHATMESH_BUILD_HOST=<ssh-host> CHATMESH_BUILD_DIR=<remote dir> scripts/sync-build-host.sh
#   CHATMESH_BUILD_DIR is relative to the remote home unless it starts with /.
set -eu
host=${CHATMESH_BUILD_HOST:?set CHATMESH_BUILD_HOST to the ssh host that builds}
dir=${CHATMESH_BUILD_DIR:?set CHATMESH_BUILD_DIR to the source directory on that host}
case $dir in
  "~/"*) dir=${dir#"~/"} ;;
esac
cd "$(dirname "$0")/.."
# shellcheck disable=SC2029
ssh -T -o BatchMode=yes "$host" "mkdir -p '$dir'"
rsync -az --delete \
  --exclude .git --exclude dist/ --exclude .tmp/ --exclude site/ --exclude '*.test' --exclude /chatmesh \
  -e "ssh -T -o BatchMode=yes" \
  ./ "$host:$dir/"
