# ChatMesh

ChatMesh is a peer-to-peer file tool for a handful of machines on a private network. Each machine runs one user-level node process; nodes authenticate each other with certificates and then move files directly between themselves. It is a single static binary built only on the Go standard library, with no central server.

In three sentences:

- Copy a file or directory straight from one machine to another and resume after an interruption; publish once and let several machines fetch it, with later fetchers pulling data from machines that already have it.
- Machines with internet access download on behalf of machines without it, several at once in segments, so their egress bandwidth adds up.
- When two machines cannot reach each other, traffic goes through a machine both can reach; it stays end-to-end encrypted and the relay writes nothing to disk.

## 30-second start

On the first machine (called `nas` here):

```sh
curl -fsSL https://raw.githubusercontent.com/ChatArch/ChatMesh/main/install.sh | sh
chatmesh init --name nas
chatmesh up -d
chatmesh invite          # prints chatmesh1-..., valid for one hour, usable once
```

On the second machine (`gpu1`):

```sh
curl -fsSL https://raw.githubusercontent.com/ChatArch/ChatMesh/main/install.sh | sh
chatmesh join chatmesh1-... --name gpu1
chatmesh up -d
chatmesh peers           # nas should be listed as direct
```

Send a directory over:

```sh
chatmesh send ~/models/asr gpu1 --to /data/models
```

## Terms

| Term | Meaning |
|---|---|
| member | A node holding a certificate that chains back to the root. Only members exchange data. |
| root | The node that ran `init`. Its public key identifies the network, and only it can sign revocations. |
| invite | A one-time admission ticket issued by any member, a string starting with `chatmesh1-`. |
| manifest | A description of a file or directory: path, size, mode and the hash of every block of each file. |
| block | A fixed-size 4 MiB piece of a file, verified by its SHA-256. |
| relay | A third member that forwards bytes between two members that cannot connect directly. |
| helper | A member that downloads part of a URL on behalf of the member that asked for it. |
| egress | How a node reaches the internet: directly, through a proxy, or not at all. |

## Next

- [Install](install.md): one command, or build from source.
- [Quick start](quickstart.md): create a network, invite, join, start on boot.
- [Scenarios](scenarios.md): direct copy, publish/fetch, pooled download, relay.
- [Commands](commands.md) and [Configuration](config.md).
