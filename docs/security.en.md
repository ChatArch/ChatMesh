# Security model

ChatMesh is meant for a small set of machines that belong to one person or one team. It authenticates members, encrypts traffic between them and checks file integrity. File operations rely on mutual trust. [HTTPS egress for applications](config.md#https-connect) has additional controls by member ID and domain.

## Identity

- Every node has an ed25519 key in `~/.chatmesh/key` (mode 0600).
- The node ID is the first 8 bytes of the SHA-256 of the public key, written as 16 hex characters.
- A network is identified by the root's public key.

## Member certificate chain

A member certificate holds the certified public key, a name, the issue time, the issuer's public key and the issuer's signature. The root signs one for itself. Any member can sign a certificate for a new member and hands over its own chain with it, so every member's chain leads back to the root step by step.

```mermaid
flowchart LR
    root["nas (root, self-signed)"] --> gpu1
    root --> gpu2
    gpu1 --> laptop
```

A node is a member if and only if every signature in its chain is valid, the top of the chain is the root, and no node on the chain is revoked.

## Invites

`chatmesh invite` produces: the root public key, the issuing node's ID and addresses, a 16-byte random secret and an expiry time (1 hour by default). The issuer keeps only the SHA-256 of the secret, in `invites.json`.

To join, the new node connects to the issuer over TLS, first checks that the issuer is on this network's chain (the root public key), then presents the secret. If the secret matches and has not expired, the issuer signs a certificate for the new node's key and deletes the invite.

Until it is used, an invite string works like a password: whoever holds it can join. Pass it only over trusted channels and keep its lifetime short.

## Revocation

```sh
chatmesh revoke laptop     # on the root node only
```

The revocation is signed by the root, spreads to all members through gossip, and is stored in each member's `members.json`. The revoked node's chain becomes invalid, and so does **every chain that passes through it**: revoking `gpu1` in the picture above also removes `laptop`. Downstream nodes you want to keep must join again.

The root key is the only key that can sign revocations. Back up `~/.chatmesh/key`; if it is lost, the network keeps running but nobody can be revoked any more.

## Connection authentication (TLS) {#tls}

- Every connection between nodes is TLS 1.3. Each side presents a TLS certificate self-signed with its own ed25519 key.
- The first frame after the handshake (HELLO) exchanges member certificate chains. The other side must pass three checks: the public key in the TLS certificate equals the one in the member certificate; the chain leads to this network's root; nobody on the chain is revoked. If any check fails, the connection is closed at once.
- A non-member may only send a join request, and the reply it gets reveals nothing about the network.
- Over a relay, the two ends repeat the full TLS handshake and these checks inside the relayed stream; the relay sees only ciphertext.

## Signed node records

Each node periodically pushes its own record to all members: name, addresses, reachability, link information, version, the manifests it holds, and an increasing sequence number. The node signs the record with its key, and members passing it on keep the signature. Receivers verify the signature and accept only records with a higher sequence number than they already have; records without a valid signature are dropped and logged.

So a member can describe itself truthfully or not, but it cannot forge another member's addresses, reachability or holdings.

## Data integrity

- A manifest's ID is the SHA-256 of its canonical JSON, and the manifest lists the SHA-256 of every block.
- The receiver checks every block before writing it; a block that fails is discarded and fetched again from another source. A holder that serves bad data only slows things down; it cannot get bad data into the file.
- For pooled downloads the owner hashes the whole file at the end; with `--sha256` the hash is compared and the file deleted on mismatch.

## Known limits

- `https-connect` checks membership, the destination name and its resolved addresses at connection time. The egress node does not inspect the TLS server name or HTTP requests inside the stream. Several sites may share an IP, so authorize only trusted requesting nodes.
- **Members trust each other fully.** Any member can use `send` to write files onto another member, into any directory the receiving user can write. Only add machines you are willing to give that power.
- Any member can issue invites; there is no restriction on who may invite.
- Published manifests are visible to and fetchable by every member. There is no per-file access control.
- Data on disk is not encrypted; the key file is protected by file permissions only.
- The status page has no authentication; see [Status page](web.md#security).
- In a pooled download, helpers verify the origin server's HTTPS certificate as usual, but the owner cannot verify that the bytes a helper forwards really came from the origin. Give `--sha256` to guard against faulty or untrusted helpers.
- Revocations spread through gossip. A member that has not yet received a revocation (because it was offline, say) still accepts the revoked node.
