# Changelog

## 0.3.0

- Added an opt-in `https-connect` request on the local control socket.
  An authorized application can reach approved hosts on public IPv4 TCP
  port 443 through a directly connected peer. The application handles TLS,
  HTTP and file assembly. Only the requesting and egress nodes need an
  upgrade from 0.2.x. The pooled download protocol is unchanged.

## 0.2.1

- Python wheels that carry only the binary: `pip install chatmesh-cli`,
  `uv tool install chatmesh-cli` or `pipx install chatmesh-cli` put the
  `chatmesh` command on PATH (Linux and macOS, amd64 and arm64). Built by
  `scripts/build-wheels.py` in the release workflow, attached to the GitHub
  release and published to PyPI.

## 0.2.0

Nodes of 0.1.0 and 0.2.0 do not talk to each other (protocol 2): upgrade all
nodes. State written by 0.1.0 (key, members.json, config.json, manifests,
parts) loads unchanged; no node has to join again.

Path selection
- Each advertised address carries its network (CIDR) and link speed (read
  from `/sys/class/net/<if>/speed` on Linux).
- Dialing ranks a member's addresses: `prefer` list, then same network by
  speed, then routed addresses; ties by measured connect time. The next
  address starts after 250 ms; the best one that connects wins.
- Transfers use only the best path in the pool; a better address that failed
  is retried every 60 s and links move back to it.
- `chatmesh peers` shows the path in use (`direct 192.0.2.24 (10000 Mb/s)`
  or `relay via <name>`); `--json` adds `path_addr`, `path_speed`, `rtt_ms`.

Fixes
- `upgrade` on the node that published (or already holds) the build uses its
  own copy after checking it against the manifest.
- `upgrade` picks the highest semantic version above the running one.
- `upgrade --restart` restarts the node on the new binary (through systemd or
  launchd when the service runs it).
- `chatmesh service install|uninstall|status`: systemd user unit on Linux,
  launch agent on macOS.
- Gossip records are signed by their owner (ed25519) and checked by every
  receiver; unsigned or forged records are dropped and logged. The manifest
  index is part of the signed record.
- A broken link makes the node check the member at once; a node killed with
  `kill -9` is marked down within seconds instead of ~30 s.
- `fetch`/`send` give up after `stall_timeout` (default 10 min, `--timeout`)
  with no reachable holder and no progress; received blocks are kept.
- Received files are flushed to disk (`fsync`) before a transfer is reported
  done (`fsync: false` turns it off).

Status page
- `web` in config.json (e.g. `127.0.0.1:17950`) or `chatmesh web`: a
  read-only page with members, a connection matrix from every node's signed
  record, transfers, tasks and the catalog; `/api/status` gives the JSON.

Distribution
- GitHub Releases for linux/darwin × amd64/arm64 with `SHA256SUMS`;
  `install.sh` (also from a mirror directory with `CHATMESH_BASE_URL`).
- `chatmesh upgrade --from-github [version] [--all-platforms]` downloads a
  release through the network's download helpers, publishes it and upgrades;
  `release_url` points at a mirror.
- `go install github.com/ChatArch/ChatMesh/cmd/chatmesh@latest` reports its
  module version.
- `scripts/install.sh` is now `scripts/push-install.sh`; the build-host
  sync script is `scripts/sync-build-host.sh` and takes the host and
  directory from `CHATMESH_BUILD_HOST` and `CHATMESH_BUILD_DIR`.

## 0.1.0

First release: membership with invites and a certificate chain, direct and
parked links, relays, send/publish/fetch with block sharing, cooperative
HTTP downloads, upgrade through the network.
