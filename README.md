# ChatMesh

[中文](README.zh-CN.md) · [Documentation](https://arch.gh.wzhecnu.cn/ChatMesh/)

ChatMesh is a peer-to-peer file tool for a small group of machines on a private network. Each machine runs one user-level node; nodes authenticate each other through an invite/certificate chain and then:

- copy files or directories directly between two machines, resuming after interruptions (`send`);
- publish once and let many machines fetch, with later fetchers pulling from earlier ones (`publish` / `fetch`);
- download a URL through the members that have internet access, in parallel segments, so their egress bandwidth adds up (`download`);
- relay through a common neighbour when two machines cannot connect, end-to-end encrypted, with nothing written on the relay.

There is no central server. ChatMesh is a single static binary built only on the Go standard library, for Linux and macOS (amd64, arm64).

Applications that handle their own downloads can use [`https-connect`](https://arch.gh.wzhecnu.cn/ChatMesh/en/config/#https-connect) on the local Unix control socket. A directly connected peer provides the network path to an approved host. The application performs TLS and verifies the server certificate. This feature is off by default.

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/ChatArch/ChatMesh/main/install.sh | sh
```

or, with Go 1.23+:

```sh
go install github.com/ChatArch/ChatMesh/cmd/chatmesh@latest
```

With Python tooling (the wheel carries only the binary; the PyPI package is `chatmesh-cli`, the command is `chatmesh`):

```sh
uv tool install chatmesh-cli    # or: pipx install chatmesh-cli, pip install --user chatmesh-cli
```

## Quick start

```sh
chatmesh init --name nas && chatmesh up -d       # first machine: create the network
chatmesh invite                                  # first machine: prints chatmesh1-...
chatmesh join chatmesh1-... --name gpu1          # second machine: join with the invite
chatmesh up -d                                   # second machine: start the node
chatmesh peers                                   # either machine: see who is reachable
chatmesh send ~/models/asr gpu1 --to /data       # from nas: copy a directory to gpu1
```

## Commands

| Command | Purpose |
|---|---|
| `init`, `invite`, `join` | create a network, issue a one-time invite, join with it |
| `up [-d]`, `down` | run and stop the node |
| `service install\|uninstall\|status` | start the node on boot (systemd user unit, launchd) |
| `peers`, `status` | members and paths; transfers, jobs and traffic |
| `send <path> <peer>` | copy to one member |
| `publish <path>`, `ls`, `fetch <name\|id>` | one-to-many distribution |
| `download <url>` | pooled download through members with egress |
| `cancel <id>` | stop a transfer or download |
| `revoke <name\|id>` | revoke a member (root only) |
| `web` | read-only status page |
| `upgrade` | replace this binary with a newer build from the network or GitHub |
| `version` | print the version |

Full reference, configuration, network paths and the security model: <https://arch.gh.wzhecnu.cn/ChatMesh/>.

## License

MIT. See [LICENSE](LICENSE).
