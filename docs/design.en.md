# Design and protocol

This page is for people who want to read the code or debug a problem. Day-to-day use does not need it.

## Choices

- **A few machines, everyone knows everything.** The target is a handful to a few dozen machines. Each node keeps the state of every member and syncs it by periodic pushes; there is no DHT and no coordinator. Any machine can go offline without affecting the rest.
- **One static binary, Go standard library only.** No third-party dependencies; cross-compile and copy. Upgrades inside the network use ChatMesh's own transfers.
- **User-level process.** No root, no changes to system networking; one TCP port, and even that is optional.
- **No copies.** Publishing and sending read blocks straight from the original files; receivers write straight into the target.

## Processes

`chatmesh up` is the long-running node. The other subcommands are its clients: they send one JSON request over the unix socket `ctl.sock` in the state directory and receive log lines, progress events and a final result. `init`, `invite` and `join` read and write the state directory directly, without the node.

## Wire format

Every connection between nodes is TLS 1.3 and carries frames:

```text
+--------------------------+-----------------------------+----------------------+
| 4-byte length, big-endian | JSON envelope {t,err,n,body} | n raw bytes (optional) |
+--------------------------+-----------------------------+----------------------+
```

`t` is the message type and `body` its JSON content. When `n` is non-zero, `n` raw bytes (block data, a download segment) follow the envelope. A connection carries one request at a time; the side sending requests is that connection's "client".

The first frame after the handshake is HELLO, in which both sides exchange and check member certificate chains; see [Security model](security.md#tls).

| Type | Purpose |
|---|---|
| `join` | a new node presents the invite secret and receives its certificate and the member list |
| `gossip` | push node records, member certificates, revocations |
| `park` | hand this connection to the peer as its client connection |
| `ping` | liveness probe |
| `manifest` | get a manifest by ID |
| `have` | ask which blocks of a manifest the peer holds (bitmap) |
| `get` | get one block |
| `offer` | used by `send`: ask the peer to fetch a manifest from us |
| `fstatus` | progress of a receive on the peer's side |
| `dl.claim`, `dl.probe`, `dl.seg`, `dl.fail` | pooled download: claim, report probe result, take and upload a segment, report a failure |
| `https-connect` | Request [HTTPS egress](config.md#https-connect). After the `connected` frame the connection carries a bidirectional byte stream |
| `relay`, `relayed` | ask for a relay; the relay tells the target a relayed link is arriving |

## Spreading member state

Every 5 seconds each node pushes its own signed record, plus the other records it knows, to all members. A record contains the name, addresses (with network and link speed), a summary of the path to each member, held manifests, download jobs it owns, version, egress and an increasing sequence number. Receivers accept only records with a valid signature and a newer sequence number. A member not heard from for about three push intervals counts as stale.

Connection errors do not wait for the next round: the node probes that member at once, marks it `down` on failure and pushes a round immediately.

## Data model

- Files are cut into fixed-size blocks, 4 MiB by default, each with its SHA-256.
- Manifest: `{name, created, block_size, files: [{path, size, mode, blocks: [hash...]}]}`; the manifest ID is the SHA-256 of its canonical JSON.
- A publisher stores only the manifest and the source path and reads blocks by (file, offset) on demand.
- A receiver creates the target files up front, writes every verified block at its offset, and records progress in a bitmap at `parts/<manifest ID>.json`. When all blocks are in, it checks each file, calls `fsync` (config `fsync`, on by default), deletes the bitmap and reports completion. After a restart it continues from the bitmap.
- A node that is still receiving serves the blocks it already has.

Version 0.1.0 skipped `fsync` on completion to save a wait in benchmarks; the cost was that a power loss right after a transfer could leave a file incomplete yet marked complete. Version 0.2.0 turns `fsync` back on by default; benchmarks switch it off in the config.

## Fetch scheduling

The receiver asks all online members for their bitmaps every second and keeps track of which block is where. Blocks with identical content (same hash) are fetched once. It opens `conns` connections per source and pulls blocks in parallel; concurrent receivers start at different positions in the file so they do not all chase the same blocks. A block that fails verification is fetched again from another source.

If no source is reachable and nothing has progressed for `stall_timeout`, the receive fails and the bitmap is kept.

## Pooled download

The owner (the node that started the job) is the single keeper of the job; the job index spreads through gossip:

1. Members with egress see the job and claim it from the owner (`dl.claim`).
2. The first helper probes size, Range support and ETag with HEAD/Range requests and reports to the owner (`dl.probe`); the owner splits the file into segments of `--seg`.
3. Helpers repeatedly take a segment (with a lease, 30 s by default, renewed while data flows), download it with an HTTP/1.1 Range request and upload it to the owner as it arrives (`dl.seg`).
4. The owner writes at offsets; segments whose lease expires or that a helper reports as failed (`dl.fail`) are handed out again.
5. When everything is in, the owner computes the SHA-256 and compares it if asked.

If the server does not support Range, one helper streams the whole file. Helpers use HTTP/1.1 only, so each Range request gets its own TCP connection, and TLS offers only the classical X25519 and P-256 key exchanges; see the [FAQ](faq.md#tls-eof) for why.

## Relay

When a node cannot reach a member directly, it picks a member that it reaches directly and that reports reaching the target directly, and sends it a `relay` request. The relay dials the target, sends `relayed` to announce the source, then splices the two connections and copies bytes both ways. The ends run a new TLS handshake and HELLO over that byte stream. The relay does not parse the content and writes nothing to disk.

## Tests

`go test ./...` runs unit and integration tests. The integration tests (`itest/`) start four nodes on one machine (separate state directories and ports, two of them without inbound connections) and an embedded HTTP server standing in for the origin (Range support, rate limits, Range switchable off). They cover: mutual visibility and rejection of non-members, direct copy and resume, publish/fetch, pooled download and helper loss, automatic relay and relay loss, path choice across several networks, and status page data.
