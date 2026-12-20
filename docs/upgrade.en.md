# Upgrades and releases

## Release assets

Every `v*` tag produces four binaries and a checksum file on GitHub Releases:

```text
chatmesh-v0.2.0-linux-amd64
chatmesh-v0.2.0-linux-arm64
chatmesh-v0.2.0-darwin-amd64
chatmesh-v0.2.0-darwin-arm64
SHA256SUMS
```

Both `install.sh` and `chatmesh upgrade` look for files by these names.

## Upgrading inside the network

Machines in the network do not each need to reach GitHub. One machine gets the new build and publishes it; the others take it from the network.

### One machine gets it from GitHub

```sh
chatmesh upgrade --from-github            # latest
chatmesh upgrade --from-github v0.2.0     # a specific version
```

This fetches this platform's binary and `SHA256SUMS` from the release with a [pooled download](scenarios.md#download), so the machine needs no egress of its own as long as some member has it. After verification it publishes the build to the network and replaces its own binary. With `--all-platforms` it fetches and publishes the builds for all four platforms, which suits a network that mixes Linux and macOS, x86 and ARM.

If GitHub is unreachable, point the `release_url` config key at a mirror with the same layout as the release download URLs.

### The others take it from the network

```sh
chatmesh upgrade
```

It looks in `chatmesh ls` for single-file manifests named `chatmesh-<version>-<this os>-<this arch>`, picks one newer than the running binary by semantic version, fetches it and atomically replaces the binary (writes `<path>.new`, then renames). A version can be given: `chatmesh upgrade v0.2.0`.

A machine that already holds the build (for example the one that just published it) uses its local file instead of fetching.

### Restarting

Replacing the binary does not affect the running node, which keeps the old code until restarted:

```sh
chatmesh upgrade --restart                # restart the local node right after replacing
# or by hand
chatmesh down && chatmesh up -d
systemctl --user restart chatmesh         # with the boot service installed
```

`--restart` waits for the old process to exit before starting the new one; under systemd it uses `systemctl --user restart`.

### Your own builds

You can publish binaries you built yourself, as long as the file names follow the scheme above:

```sh
scripts/build.sh linux/amd64 linux/arm64
chatmesh publish dist/chatmesh-v0.2.1-linux-amd64
chatmesh publish dist/chatmesh-v0.2.1-linux-arm64
# on the other machines
chatmesh upgrade v0.2.1 --restart
```

## Protocol version {#protocol}

The protocol between nodes is versioned. Version 0.2.0 signs node records and bumps the protocol version; when a 0.2.0 node meets a 0.1.0 node the handshake fails with a clear `peer runs an older protocol, upgrade it` instead of silently losing contact.

To move from 0.1.0 to 0.2.0, distribute the new binary while every node still runs 0.1.0, then restart them all:

```sh
# on one machine: download the 0.2.0 binaries by hand and publish them (0.1.0 publish works)
chatmesh publish chatmesh-v0.2.0-linux-amd64
# on every machine: the 0.1.0 upgrade command needs the version spelled out
chatmesh upgrade v0.2.0
# on the publishing machine: the 0.1.0 upgrade refuses a build the node already holds, so replace the binary directly
cp chatmesh-v0.2.0-linux-amd64 ~/.local/bin/chatmesh.new && mv ~/.local/bin/chatmesh.new ~/.local/bin/chatmesh
# once all are replaced, restart each node
chatmesh down && chatmesh up -d
```

## Maintainers: cutting a release

1. Set the `VERSION` file to the new version (e.g. `0.2.1`), update `CHANGELOG.md`, merge to `main`.
2. Tag and push: `git tag v0.2.1 && git push origin v0.2.1`.
3. The release workflow builds the four platforms, writes `SHA256SUMS` and creates the release. From then on `install.sh` installs this version by default.
