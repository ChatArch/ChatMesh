# Quick start

The examples use four machines: `nas`, `gpu1`, `gpu2` and `laptop`. The management network is 10.0.0.0/24; `nas`, `gpu1` and `gpu2` also share a fast storage network, 10.10.0.0/24. `chatmesh` is already [installed](install.md) on each.

## 1. Create the network

On the first machine:

```sh
chatmesh init --name nas
chatmesh up -d
```

`init` generates the node's ed25519 key and signs a certificate for itself; this node becomes the root of the network. `up -d` starts the node in the background and logs to `~/.chatmesh/node.log`. Without `-d` the node runs in the foreground and logs to the terminal.

Names may contain letters, digits and `-_.`, up to 32 characters. Without `--name` the first label of the host name is used.

## 2. Invite

Every machine that joins needs an invite. On any running member:

```sh
chatmesh invite              # valid for 1 hour
chatmesh invite --ttl 24h    # longer
```

The output is one line, `chatmesh1-...`. It carries the root public key, the issuing node's addresses and a random secret. The issuer stores only a hash of the secret and forgets it after one use. Carry the line to the new machine over a channel you trust (an SSH session, internal chat).

!!! note
    The new machine connects to the issuing node to join, so the issuer must be running and reachable at one of its addresses. A node with `no_inbound` set cannot issue invites.

## 3. Join

On the new machine:

```sh
chatmesh join chatmesh1-... --name gpu1
chatmesh up -d
```

`join` connects to the issuer, checks that it is on this network's certificate chain, presents the secret, and receives its own certificate and the member list. `up -d` then starts the node, which connects to the other members within a few seconds.

Repeat steps 2 and 3 for `gpu2` and `laptop`. The laptop moves between networks and accepts no inbound connections, so it joins with `--no-inbound`:

```sh
chatmesh join chatmesh1-... --name laptop --no-inbound
```

## 4. Check

```sh
chatmesh peers
```

```text
NAME    ID                STATE                  PATH                            LAST SEEN
nas     3f2a9c0d1e4b5a67  self                   -                               (this node)
gpu1    a81c44e09b2f7d13  direct (dialed)        direct 10.10.0.11 (10000 Mb/s)  2s ago
gpu2    5d0e7f61c2a39b84  direct (dialed)        direct 10.10.0.12 (10000 Mb/s)  1s ago
laptop  c47b2e18f05d9a36  direct (inbound link)  direct 10.0.0.31 (1000 Mb/s)    3s ago
```

The real output has one more column, `ADDRESSES`, after `PATH`: every address the peer advertises. It is left out here.

`STATE` says which side opened the connection; `PATH` says where data actually flows: for a direct path the peer address and link speed, for a relayed one `relay via <name>`. `chatmesh status` shows running transfers, bytes per peer and relay counters. Both accept `--json`.

## 5. Start on boot

```sh
chatmesh service install
```

On Linux this writes `~/.config/systemd/user/chatmesh.service` and runs `systemctl --user daemon-reload` and `enable --now`. A user service normally runs only while the user is logged in; if the command reports that lingering is off, run the line it prints:

```sh
sudo loginctl enable-linger $USER
```

On macOS it writes and loads `~/Library/LaunchAgents/io.chatarch.chatmesh.plist`.

If a node started with `up -d` is running, `service install` stops it first. Use `chatmesh service status` to check and `chatmesh service uninstall` to undo. Under systemd, restart the node with `systemctl --user restart chatmesh`.

## 6. First transfer

```sh
chatmesh send ~/datasets/eval gpu1 --to /data/datasets
```

Continue with [Scenarios](scenarios.md).

## Several nodes on one machine

All state of a node lives in `$CHATMESH_HOME` (default `~/.chatmesh`). With separate directories and ports you can run several nodes on one machine to try things out:

```sh
export CHATMESH_HOME=/tmp/cm-a
chatmesh init --name alpha --listen 127.0.0.1:18001
chatmesh up -d
inv=$(chatmesh invite)

CHATMESH_HOME=/tmp/cm-b chatmesh join "$inv" --name beta --listen 127.0.0.1:18002
CHATMESH_HOME=/tmp/cm-b chatmesh up -d
CHATMESH_HOME=/tmp/cm-b chatmesh peers
```

Afterwards run `chatmesh down` for each and delete both directories.
