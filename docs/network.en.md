# Network paths

ChatMesh uses TCP only, port 17946 by default. Data between two members takes one of three routes: a connection this node dialed, a connection the peer dialed and left behind, or a relay through a third member. When the machines share several networks, the fastest direct address is chosen.

## Direct connections

Each node announces its addresses (`advertise`) to everyone with the member list. To talk to a member, a node dials one of its addresses, runs the TLS handshake and checks the member certificate, then keeps the connection in its pool for that member. A connection carries one request at a time; parallel transfers use separate TCP connections and do not block each other.

## Connections used in both directions {#parked}

Many machines accept no inbound connections, because a firewall blocks them or `no_inbound` is set. So after a node reaches a member, it "parks" some connections at that member (`links`, default `conns + 4`). The member puts them into its own pool and uses them as if it had dialed them itself.

As long as one of two machines can dial the other, both can send requests:

| A accepts inbound | B accepts inbound | Result |
|---|---|---|
| yes | yes | both dial out, `direct (dialed)` |
| yes | no | B dials A; A uses the connections B parked, and shows `direct (inbound link)` |
| no | no | no direct path; relay |

Parked connections that drop are re-dialed.

## Relay

When two members cannot connect directly, a node picks a member that reaches both and asks it to relay.

```mermaid
flowchart LR
    A[laptop] -->|authenticated link| R[nas]
    R -->|authenticated link| B[gpu2]
    A -.->|inner end-to-end TLS| B
```

- The relay splices two authenticated connections and copies bytes; it writes nothing to disk.
- The two ends run a complete TLS handshake and member check inside the relayed stream, so the relay sees only ciphertext and cannot impersonate either end.
- Candidate relays are ordered with the last one that worked first; if one fails the next is tried. If the relay disappears during a transfer, block requests are retried over a new relayed link and the transfer continues.
- Relays do not chain. While relayed, nodes keep retrying the direct path; once it works, idle relayed connections are closed and new requests go direct.
- The `relay:` line of `chatmesh status` counts the relaying this node has done for others.

To cut the direct path between two machines for a test, put `"deny": ["gpu2"]` into one machine's `config.json` and restart its node; no firewall change is needed.

## Choosing among several networks {#multi-nic}

Two machines are often connected by both a 1 Gb/s management network and a 10 Gb/s storage network. ChatMesh deterministically picks the direct path with the highest link speed, falls back to the next one if it breaks, and shows the path in use in `peers`.

**Where link speeds come from.** At startup the node enumerates its interfaces and records each IPv4 address with its network and speed. On Linux the speed comes from `/sys/class/net/<if>/speed` (Mb/s; bonds and bridges use the same file); unreadable or non-positive values count as 0 (unknown). On other systems the speed is always 0. Every advertised address carries its network and speed.

**How peer addresses are ranked.** Each address of a member gets a score:

1. addresses inside a `prefer` network come first, earlier list entries first;
2. next, addresses on the same network as one of this node's interfaces, scored min(local interface speed, advertised peer speed), higher first;
3. other addresses (different network, routed) come last;
4. ties are broken by the most recently measured TCP connect time, shorter first.

**How dialing works.** Addresses are tried in order; if one has not connected within 250 ms, the next is dialed in parallel. Among the connections that succeed, the best-ranked one wins, with 100 ms of grace for a better address to catch up.

**Afterwards.** The pool records the local and remote address of every connection. When the pool holds connections on a better path, transfers use only the best tier. A maintenance loop tries better addresses every 60 seconds and, on success, closes idle connections on the worse path. Inbound connections are scored by the local interface their source address belongs to.

Example: `gpu1` has 10.0.0.11 (1000 Mb/s) and 10.10.0.11 (10000 Mb/s), and `nas` is on both networks. `nas` picks 10.10.0.11; unplug the storage network and the next dial falls back to 10.0.0.11; plug it back in and the path switches back within 60 seconds.

```sh
chatmesh peers
```

```text
NAME  ID                STATE            PATH                            LAST SEEN
gpu1  a81c44e09b2f7d13  direct (dialed)  direct 10.10.0.11 (10000 Mb/s)  1s ago
```

Interfaces with unknown speed (on macOS, or many virtual interfaces) score 0. Use `prefer` to name the network you want:

```json
{ "prefer": ["10.10.0.0/24"] }
```

## How fast a vanished node is noticed

Every node pushes its state to all members every 5 seconds (`gossip_ms`). When a read or write on a connection to a member fails or the peer closes it, the node marks the member suspect and probes it at once (dial plus ping); if that fails, the member is marked `down` and the other members are told. After a machine is killed with `kill -9` or loses power, the other nodes usually mark it `down` within 10 seconds.
