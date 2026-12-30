# Commands

```text
chatmesh <command> [arguments] [options]
```

Options may come before, between or after positional arguments; everything after `--` is positional. Apart from `init`, `invite`, `join`, `up`, `service` and `version`, commands talk to the running node through the control socket (`ctl.sock`) in the state directory; if no node is running they ask you to run `chatmesh up -d` first.

Every command uses the state directory named by `$CHATMESH_HOME`, default `~/.chatmesh`.

## Overview

| Command | Purpose |
|---|---|
| [`init`](#init) | create a new network with this node as root |
| [`invite`](#invite) | issue a one-time invite |
| [`join`](#join) | join a network with an invite |
| [`up`](#up) | run the node |
| [`down`](#down) | stop the node |
| [`service`](#service) | install, remove or inspect the boot service |
| [`peers`](#peers) | members and the path to each |
| [`send`](#send) | send a file or directory to one member |
| [`publish`](#publish) | publish a manifest |
| [`ls`](#ls) | list published manifests |
| [`fetch`](#fetch) | fetch a published manifest |
| [`download`](#download) | download a URL through members with egress |
| [`status`](#status) | this node, running transfers and jobs, traffic counters |
| [`cancel`](#cancel) | stop a transfer or download job |
| [`revoke`](#revoke) | revoke a member (root only) |
| [`web`](#web) | serve the read-only status page for a while |
| [`upgrade`](#upgrade) | get a newer build from the network or GitHub and replace this binary |
| [`version`](#version) | print the version |

## Creating and joining

### init

```text
chatmesh init [--name N] [--listen ADDR] [--advertise A,B] [--no-inbound]
```

Generates the node key and creates a new network with this node as root. Refuses to run if the state directory already holds a key or member list.

| Option | Default | Meaning |
|---|---|---|
| `--name` | first label of the host name | node name: letters, digits, `-_.`, up to 32 characters |
| `--listen` | `:17946` | listen address |
| `--advertise` | IPv4 addresses of all interfaces | addresses other members dial, comma separated, e.g. `10.0.0.10:17946,10.10.0.10:17946` |
| `--no-inbound` | off | do not listen; only dial out |

These go into `config.json`, which you can edit later; see [Configuration](config.md).

### invite

```text
chatmesh invite [--ttl 1h]
```

Prints a one-time invite, `chatmesh1-...`. Any member can issue one, except a node with `no_inbound` (the new machine must be able to connect to the issuer). `--ttl` takes a Go duration such as `30m` or `24h`.

### join

```text
chatmesh join <invite> [--name N] [--listen ADDR] [--advertise A,B] [--no-inbound]
```

Joins the network. The issuing node must be running. Options as for `init`. Afterwards start the node with `chatmesh up -d`.

## The node

### up

```text
chatmesh up [-d]
```

Runs the node. Without `-d` it stays in the foreground and logs to standard error; with `-d` it moves to the background, appends its log to `node.log`, and returns once the node is ready. Fails if a node is already running. If the boot service is installed, `up -d` tells you to use `systemctl --user` instead.

### down

```text
chatmesh down
```

Asks the node to exit and waits up to 10 seconds.

### service

```text
chatmesh service install|uninstall|status
```

| Subcommand | Linux | macOS |
|---|---|---|
| `install` | writes `~/.config/systemd/user/chatmesh.service` (`ExecStart=<this binary> up`, `Restart=on-failure`), runs `daemon-reload` and `enable --now` | writes and loads `~/Library/LaunchAgents/io.chatarch.chatmesh.plist` |
| `uninstall` | stops, disables and removes the unit | unloads and removes the plist |
| `status` | shows the service state | shows the service state |

- If `CHATMESH_HOME` is not the default, the unit carries `Environment=CHATMESH_HOME=...`.
- `install` stops a node started with `up -d` first.
- On Linux, if lingering is off, it prints `sudo loginctl enable-linger $USER` for you to run; it never calls sudo itself.

## Inspecting

### peers

```text
chatmesh peers [--json]
```

Lists every member: name, ID, connection state, path, last contact.

| `STATE` | Meaning |
|---|---|
| `self` | this node |
| `direct (dialed)` | this node dialed the peer |
| `direct (inbound link)` | the peer dialed in and left the connection for this node to use |
| `relay via <name>` | relayed through that member |
| `down` | unreachable |

The `PATH` column shows where data actually flows, e.g. `direct 10.10.0.11 (10000 Mb/s)` or `relay via nas`. `--json` prints the full record per member; `path_addr`, `path_speed` (Mb/s, 0 = unknown) and `rtt_ms` describe the chosen path.

### status

```text
chatmesh status [--json]
```

Shows the node's name, ID, version, uptime, listen address, egress mode, state directory, incoming transfers, local download jobs and relay counters. For each peer, `WIRE` counts all traffic on direct links including TLS. `DATA` counts file payload and adds the application's TLS bytes when each `https-connect` stream closes.

### web

```text
chatmesh web [--listen 127.0.0.1:17950]
```

Serves the read-only status page from the running node's data until you press Ctrl-C. For a permanent page use the `web` config key. See [Status page](web.md).

## Transfers

### send

```text
chatmesh send <path> <member> [--to DIR] [--timeout 10m]
```

Sends a local file or directory to one member; data flows only between the two. The command blocks, shows progress, and prints the elapsed time and average rate.

| Option | Default | Meaning |
|---|---|---|
| `--to` | the peer's `~/chatmesh-inbox` | target directory on the peer; relative paths start at the peer's home |
| `--timeout` | config key `stall_timeout` (10 minutes) | fail after this long with no progress and no reachable peer |

### publish

```text
chatmesh publish <path>
```

Builds a manifest for a file or directory and announces it to all members. Nothing is copied; blocks are served from the original files, so do not change or move them after publishing. Prints the manifest ID and the number of skipped symlinks or special files.

### ls

```text
chatmesh ls [--json]
```

Lists published manifests, newest first: name, size, file count, first 16 characters of the ID, publication time, holders. `(partial)` after a holder means it has only some blocks; `(down)` means it is unreachable right now.

### fetch

```text
chatmesh fetch <name|id> [--to DIR] [--timeout 10m]
```

Fetches a published manifest from all holders in parallel. The argument is a name, a full ID, or an ID prefix of at least 6 characters; for duplicate names the newest wins. `--to` defaults to `~/chatmesh-inbox`. Prints how much came from each source.

### download

```text
chatmesh download <url> [--to PATH] [--sha256 HEX] [--seg 16MiB] [--conns 4]
```

| Option | Default | Meaning |
|---|---|---|
| `--to` | `~/chatmesh-inbox/<file name from URL>` | target file; an existing directory gets the file inside it |
| `--sha256` | none | expected SHA-256; on mismatch the file is deleted and the command fails |
| `--seg` | `16MiB` | segment size; accepts `KiB`, `MiB`, `GiB` (and `k`, `m`, `g`) suffixes |
| `--conns` | `4` | parallel connections each helper opens to the server |

Fails at once if no member currently has egress. See [Pooled download](scenarios.md#download).

### cancel

```text
chatmesh cancel <id>
```

Stops a running transfer (ID prefix of at least 6 characters, see `status`) or download job.

## Administration

### revoke

```text
chatmesh revoke <name|id>
```

Revokes a member. Only the root node can do this. The revocation is signed by the root and spreads through gossip; the revoked node can no longer connect to any member.

### upgrade

```text
chatmesh upgrade [version] [--restart]
chatmesh upgrade --from-github [version] [--all-platforms] [--restart]
```

| Form | Meaning |
|---|---|
| `upgrade` | look for a published build newer than this one (semantic version order), fetch it and replace this binary |
| `upgrade v0.2.0` | a specific version |
| `--from-github [version]` | fetch this platform's binary and `SHA256SUMS` from the GitHub release with a pooled download, verify, publish to the network, then replace this binary; latest if no version given |
| `--all-platforms` | with `--from-github`: fetch and publish the builds for all four platforms |
| `--restart` | restart the local node afterwards (under systemd via `systemctl --user restart`) |

Without `--restart` the running node keeps the old code until you restart it. See [Upgrades and releases](upgrade.md).

### version

```text
chatmesh version
```

```text
chatmesh v0.2.0 (go1.23.4, linux/amd64)
```

## Environment variables

| Variable | Effect |
|---|---|
| `CHATMESH_HOME` | state directory, default `~/.chatmesh` |
| `CHATMESH_HTTPS_PEERS`, `CHATMESH_HTTPS_HOSTS` | read by the egress node at startup. See [HTTPS egress for applications](config.md#https-connect) |
| `CHATMESH_VERSION`, `CHATMESH_BIN_DIR`, `CHATMESH_BASE_URL` | used only by `install.sh`; see [Install](install.md) |
