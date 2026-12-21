# Install

ChatMesh is a single static binary with no runtime dependencies. Builds exist for Linux and macOS on amd64 and arm64. Installing needs no root and starts nothing.

## Install script

```sh
curl -fsSL https://raw.githubusercontent.com/ChatArch/ChatMesh/main/install.sh | sh
```

The script:

1. detects the OS and architecture;
2. downloads `chatmesh-<version>-<os>-<arch>` and `SHA256SUMS` from the latest GitHub Release (or the one named by `CHATMESH_VERSION`);
3. checks the SHA-256, writes `chatmesh.new`, then renames it to `chatmesh`;
4. prints the installed version, and a hint if the install directory is not on `PATH`.

Environment variables:

| Variable | Default | Effect |
|---|---|---|
| `CHATMESH_VERSION` | latest release | version to install, e.g. `v0.2.0` |
| `CHATMESH_BIN_DIR` | `$HOME/.local/bin` | install directory |
| `CHATMESH_BASE_URL` | GitHub Releases | download from somewhere else, see below |

For example, a pinned version into `/opt/bin`:

```sh
curl -fsSL https://raw.githubusercontent.com/ChatArch/ChatMesh/main/install.sh \
  | CHATMESH_VERSION=v0.2.0 CHATMESH_BIN_DIR=/opt/bin sh
```

### Machines that cannot reach GitHub

Put the release binaries and `SHA256SUMS` into any HTTP directory, keeping the file names, and point the script at it:

```sh
# on a machine that has the files
python3 -m http.server 8000 --directory ./chatmesh-release

# on the target machine (install.sh can be served from the same directory)
curl -fsSL http://10.0.0.10:8000/install.sh | CHATMESH_BASE_URL=http://10.0.0.10:8000 sh
```

Once one member is running, the simpler route for the remaining machines is to install any version and then pull newer builds from inside the network with `chatmesh upgrade`; see [Upgrades and releases](upgrade.md).

## pip / uv / pipx

The PyPI package is `chatmesh-cli` (the name `chatmesh` belongs to an unrelated project); the installed command is `chatmesh`. The wheel carries the same static binary as the release, no Python code and no dependencies, for Linux and macOS on amd64 and arm64.

```sh
uv tool install chatmesh-cli
# or
pipx install chatmesh-cli
pip install --user chatmesh-cli
```

A machine that cannot reach PyPI but has a mirror configured uses the same commands. You can also download the `.whl` for your platform from the GitHub release, copy it over and run `pip install ./chatmesh_cli-*.whl`.

Upgrade with the same tool (`uv tool upgrade chatmesh-cli`, `pip install -U chatmesh-cli`). `chatmesh upgrade` also works: it replaces the binary file itself, after which the version pip records no longer matches.

## go install

With Go 1.23 or later:

```sh
go install github.com/ChatArch/ChatMesh/cmd/chatmesh@latest
```

The binary lands in `$(go env GOPATH)/bin`. `chatmesh version` reports the version from the Go module information.

## Build from source

```sh
git clone https://github.com/ChatArch/ChatMesh.git
cd ChatMesh
go build -o chatmesh ./cmd/chatmesh      # this platform
scripts/build.sh                         # static cross builds into dist/chatmesh-<version>-<os>-<arch>
```

`scripts/build.sh linux/arm64 darwin/arm64` builds only the listed targets.

## Firewall

A node listens on TCP 17946 by default. To let other members dial in, allow inbound connections to that port from the other machines on the network, for example with UFW:

```sh
sudo ufw allow from 10.0.0.0/24 to any port 17946 proto tcp comment chatmesh-peer
```

It also works without that: the node dials out to the other members and leaves those connections for them to use; see [Network paths](network.md).

## Uninstall

```sh
chatmesh service uninstall   # if you installed the boot service
chatmesh down
rm ~/.local/bin/chatmesh
rm -r ~/.chatmesh            # key, member list, manifests, logs; the machine stops being a member
```
