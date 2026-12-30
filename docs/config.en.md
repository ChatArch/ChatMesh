# Configuration

Each node's configuration is `$CHATMESH_HOME/config.json` (default `~/.chatmesh/config.json`). `init` and `join` write `name`, `listen`, `advertise` and `no_inbound`; every other key falls back to its default when absent. Changes take effect when the node restarts (`chatmesh down && chatmesh up -d`, or `systemctl --user restart chatmesh`).

An example:

```json
{
  "name": "gpu1",
  "listen": ":17946",
  "advertise": ["10.10.0.11:17946", "10.0.0.11:17946"],
  "prefer": ["10.10.0.0/24"],
  "egress": "proxy:http://10.0.0.5:3128",
  "rate_limit": 52428800,
  "web": "127.0.0.1:17950"
}
```

## Identity and listening

| Key | Type | Default | Meaning |
|---|---|---|---|
| `name` | string | first label of the host name | node name; written into the member certificate at join time, so do not edit it by hand later |
| `listen` | string | `":17946"` | TCP listen address |
| `advertise` | list of strings | IPv4 addresses of all interfaces | `host:port` addresses other members dial. If `listen` names a specific address, that is the default; loopback and link-local addresses are never advertised automatically |
| `no_inbound` | bool | `false` | do not listen, only dial out. Such a node advertises no address and cannot issue invites |

## Network paths

| Key | Type | Default | Meaning |
|---|---|---|---|
| `prefer` | list of CIDRs | empty | peer addresses inside these networks are tried first when choosing a path, earlier entries first. See [Choosing among several networks](network.md#multi-nic) |
| `deny` | list of strings | empty | member names or IDs this node neither dials nor accepts directly; they are reached only through a relay. Useful for simulating a broken link without root access |
| `links` | integer | `conns + 4` | parked connections kept at each member this node can dial; see [Connections used in both directions](network.md#parked) |

## Transfers

| Key | Type | Default | Meaning |
|---|---|---|---|
| `conns` | integer | `4` | parallel connections per source when fetching |
| `rate_limit` | integer (bytes/s) | unlimited | upload cap for serving blocks to others |
| `block_size` | integer (bytes) | `4194304` (4 MiB) | block size for new manifests. It is recorded in each manifest, so nodes need not agree |
| `inbox` | string | `~/chatmesh-inbox` | target directory for `send` and `fetch` without `--to` |
| `stall_timeout` | duration | `"10m"` | a fetch fails after no holder has been reachable and nothing has progressed for this long; received blocks are kept. `--timeout` overrides it per command |
| `fsync` | bool | `true` | after all blocks of a file verify, `fsync` it before reporting completion. Turning it off is slightly faster, but a power loss right after a transfer can leave a file incomplete yet marked complete |
| `path_retry_ms` | integer (ms) | `60000` | While a peer is reached over a path that is not the best one, how often the better addresses are retried |

## Egress and downloads {#egress}

| Key | Type | Default | Meaning |
|---|---|---|---|
| `egress` | string | `"auto"` | how this node reaches the internet; decides whether it can help with pooled downloads |
| `egress_probe` | URL | built-in address | address probed in `auto` mode |
| `lease_ms` | integer (ms) | `30000` | lease length for download segments |

Values of `egress`:

| Value | Meaning |
|---|---|
| `auto` | at startup, send one HEAD request to `egress_probe` (5-second timeout): success means `direct`, failure means `none` |
| `direct` | reach the internet directly |
| `proxy:<url>` | reach the internet through an HTTP proxy, e.g. `proxy:http://10.0.0.5:3128` |
| `none` | never download for others |

`auto` probes only once, at startup. If the machine's internet access changes, restart the node or set `direct` / `none` explicitly. If the built-in probe address is unreachable on your network, set `egress_probe` to an address whose reachability means "internet works".

## HTTPS egress for applications {#https-connect}

An application can use a directly connected peer's internet connection while handling login, HTTP requests, byte ranges and file writes itself. Upgrade the requesting node and the egress node to 0.3.0 or later. Other 0.2.x nodes can keep running. The existing `chatmesh download` workflow is unchanged.

This feature is off by default. Check that `chatmesh status` reports `direct` egress on the exit node. Find the requesting node's full ID with `chatmesh peers`. Set both environment variables **on the egress node process**, then restart that node. An empty list denies all requests.

| Environment variable | Example value | Matching rules |
|---|---|---|
| `CHATMESH_HTTPS_PEERS` | `0123456789abcdef` | Comma-separated IDs of members that may request a connection. Use all 16 lowercase hex digits for each ID |
| `CHATMESH_HTTPS_HOSTS` | `cdn.example.org,media.example.org` | Comma-separated ASCII domains. Each entry includes the domain and its subdomains. Omit wildcards, trailing dots and ports |

The egress node checks all IPv4 answers and connects only to a public address from that lookup on TCP port 443. The two nodes must connect directly. Each node can handle up to 32 connections across both roles. Each stream lasts at most 10 minutes.

### Opening a connection

Send one line of JSON to the requesting node's Unix control socket `ctl.sock` (mode `0600`). Set `peer` to the egress member's name or ID. The `https-connect` operation is available only through this socket.

```json
{"cmd":"https-connect","peer":"gpu1","host":"edge.cdn.example.org"}
```

Read the entire response line before sending any data. After `{"type":"connected"}`, start TLS on the same socket using `host` as the server name. Verify the server certificate before sending HTTP requests. On `type=error` or disconnect, close the socket. The application decides whether to retry.

The egress node sees the hostname, destination IP and traffic volume. With correctly verified TLS, the URL path, query string, cookies and content remain encrypted in transit through that node. This operation creates no download job and stores no URL in job records.

## Status page and upgrades

| Key | Type | Default | Meaning |
|---|---|---|---|
| `web` | string | empty (off) | address on which the node process also serves the read-only status page, e.g. `"127.0.0.1:17950"`. A non-loopback address triggers a warning in the log. See [Status page](web.md) |
| `release_url` | URL | GitHub Releases | URL prefix `upgrade --from-github` downloads builds from; may point to a mirror |

## Debugging

| Key | Type | Default | Meaning |
|---|---|---|---|
| `gossip_ms` | integer (ms) | `5000` | interval between state pushes to members. A member not heard from for about three intervals counts as stale |

## Other files in the state directory

| Path | Content |
|---|---|
| `key` | node private key (ed25519 seed, hex, mode 0600) |
| `members.json` | member certificates and revocations |
| `invites.json` | unused invites issued here (hashes of the secrets only) |
| `manifests/` | manifests this node holds |
| `parts/` | block bitmaps of unfinished transfers |
| `jobs/` | download job state |
| `upgrades/` | builds fetched by `upgrade` |
| `node.log` | log of `up -d` |
| `ctl.sock` | control socket; placed in the system temp directory if the path would be too long |
