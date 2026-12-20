# Scenarios

The examples use the four machines from the [Quick start](quickstart.md): `nas`, `gpu1`, `gpu2` and `laptop`.

## Direct copy: send

```sh
chatmesh send ~/models/asr gpu1 --to /data/models
```

```text
asr  1.2 GiB / 3.4 GiB   35.3%  109.0 MiB/s  running
sent asr (3.4 GiB) to gpu1:/data/models in 32.1s (108.6 MiB/s)
```

What happens: this node builds a manifest for `~/models/asr` (not announced to other members) and hands it to `gpu1`; `gpu1` pulls the blocks from this node, checks each block's SHA-256 and writes it at its offset in the target file. Data flows only between the two machines; the other members' traffic counters stay at zero.

- Target: `--to` is a directory on `gpu1`. Without it, files go to the peer's `~/chatmesh-inbox`; a relative path is taken from the peer's home directory. Missing directories are created.
- The sender copies nothing; blocks are read straight from the original files.
- Interruptions: the receiver records finished blocks in a bitmap under `~/.chatmesh/parts/`. When the receiving node restarts, unfinished transfers continue on their own and finished blocks are not sent again.
- Symlinks and special files are skipped.
- Speed: on a 1 Gb/s link a 3.4 GiB transfer ran at 109 MiB/s, on par with raw TCP over the same link. When two machines share several networks, ChatMesh picks the one with the highest link speed; see [Network paths](network.md).

If no holder is reachable and nothing has progressed for longer than `stall_timeout` (10 minutes by default; override per command with `--timeout`), the transfer fails with a message saying why, and the blocks received so far are kept.

## One to many: publish and fetch

Publish on `nas`:

```sh
chatmesh publish ~/release/pack.tar
```

```text
published pack.tar: 1.9 GiB in 1 file(s), id 9c41d2e0a7b3f856...
```

The manifest reaches all members within seconds through the periodic state exchange between members (gossip). Any member can list it:

```sh
chatmesh ls
```

```text
NAME      SIZE     FILES  ID                PUBLISHED    HOLDERS
pack.tar  1.9 GiB  1      9c41d2e0a7b3f856  12-20 10:15  nas
```

Fetch it on `gpu1`, `gpu2` and `laptop`:

```sh
chatmesh fetch pack.tar --to /data
```

```text
fetched pack.tar (1.9 GiB) into /data in 18.4s
from: nas 1.1 GiB, gpu2 0.8 GiB
```

- The argument is a name, a full ID, or an ID prefix of at least 6 characters. If several manifests share a name, the newest wins; use the ID for an older one. Without `--to`, files go to `~/chatmesh-inbox`.
- The receiver refreshes the set of holders every second and pulls blocks from several holders in parallel (4 connections per source by default, config key `conns`).
- A node that is still receiving serves the blocks it already has, so when several machines fetch at once the load spreads among them and the publisher's network port is not the only bottleneck.
- After the publisher goes offline, the others can still fetch as long as one complete holder is online. The `HOLDERS` column marks `(partial)` and `(down)`.

## Pooled download: download {#download}

`gpu1` has no internet access; `nas` and `gpu2` do:

```sh
# on gpu1
chatmesh download https://example.org/weights/model.bin \
  --sha256 0f3a...e9 --to /data/model.bin
```

```text
downloaded /data/model.bin (3.6 GiB) in 2m48s
sha256 0f3a...e9
helpers: nas 1.9 GiB, gpu2 1.7 GiB
```

```mermaid
sequenceDiagram
    participant O as gpu1 (owner)
    participant H as nas / gpu2 (helpers)
    participant S as origin server
    H->>O: claim the job
    O->>H: one segment (16 MiB, 30 s lease)
    H->>S: HTTP Range request
    S-->>H: segment data
    H-->>O: forward while downloading
    Note over O: write at offset, hash the whole file at the end
```

- The node that runs the command owns the job; it is not a central server. The job is announced through gossip, and members with egress claim it. The first helper probes the file size and whether the server supports Range requests; the owner then splits the file into segments (`--seg`, 16 MiB by default).
- Each helper repeatedly takes a segment from the owner, downloads it through its own egress and streams it to the owner as it arrives. A segment comes with a 30-second lease that is renewed while data flows; if a helper drops out, its lease expires and the segment goes to another helper. `--conns` sets the parallel connections each helper opens to the server (default 4).
- If the owner has egress itself, it also works as a helper.
- If the server does not support Range, the command says so and one helper streams the whole file instead.
- At the end the SHA-256 of the whole file is printed. With `--sha256` it is compared, and on a mismatch the job fails and the file is deleted.
- Egress bandwidth adds up: in one test a single helper reached 11.1 MB/s and two helpers together 22.0 MB/s.

How a node decides whether it has egress, and how to use a proxy, is described under the [`egress`](config.md#egress) key.

## Relay

When two members cannot connect directly (a firewall in between, neither accepts inbound connections, or `deny` cuts the link on purpose), ChatMesh finds a member that both can reach and relays through it. No command is needed.

```mermaid
flowchart LR
    laptop -- TLS link --> nas
    nas -- TLS link --> gpu2
    laptop -. end-to-end TLS, nas sees ciphertext only .-> gpu2
```

- The relay copies bytes between two authenticated connections and writes nothing to disk. The two ends run their own TLS session inside the relayed stream, so the relay sees only ciphertext.
- `chatmesh peers` shows `relay via nas`.
- If the relay goes away in the middle of a transfer, the link moves to another usable relay and the transfer continues.
- While relayed, nodes keep retrying the direct path; once it works, new requests use it.
- Relays do not chain: the relay must reach both ends directly.

Connection details are in [Network paths](network.md).
