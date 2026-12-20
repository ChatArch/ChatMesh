# FAQ and troubleshooting

Start with two things: `chatmesh peers` (who is reachable, over which path) and the node log (`~/.chatmesh/node.log` with `up -d`, `journalctl --user -u chatmesh` under systemd).

## Commands say "no node is running"

Commands talk to the local node over its control socket. Run `chatmesh up -d` first. If the node is running and the error persists, check that both sides use the same `CHATMESH_HOME`: the systemd service and your shell may point at different state directories.

## Joining fails

- **The invite expired or was used.** Invites last 1 hour by default and work once. Run `chatmesh invite` again on the issuer.
- **The issuer is unreachable.** The new machine must be able to dial one of the addresses in the invite. Try `nc -vz 10.0.0.10 17946` from the new machine. If the address is wrong, set `advertise` on the issuer, restart it, and issue a new invite.
- **The issuer is not running.** `invite` only writes a file; the issuing node must be running when the new machine joins.
- **The issuer has `no_inbound`.** Such a node cannot issue invites; use a member that accepts inbound connections.

## Firewall

A node listens on TCP 17946 by default. Allow inbound connections to that port from the member machines and both sides can dial:

```sh
sudo ufw allow from 10.0.0.0/24 to any port 17946 proto tcp comment chatmesh-peer
```

It works without that too, but then this machine can only dial out; see the next question.

## A machine accepts no inbound connections

As long as one of two machines can dial the other, both can send and receive: the dialing side leaves connections for the other to use, and `peers` on the other side shows `direct (inbound link)`. If neither accepts inbound connections, traffic is relayed automatically (`relay via <name>`), which needs a third member that both can reach. Machines that should never listen (laptops, temporary machines) use `--no-inbound` with `init` / `join`.

## It stays on relay although a direct path exists

- Check the addresses the peer advertises: the address list in `chatmesh peers --json`. Addresses of container or VPN interfaces may be advertised but unreachable; set `advertise` explicitly.
- Check `config.json` for a leftover `deny`.
- Once the direct path works, the node switches back on its next retry; no restart is needed.

## Traffic uses the slow interface

The `PATH` column of `peers` shows the path in use. Addresses with unknown speed (macOS, virtual interfaces without a readable `speed`) score 0 and may rank low. Name the network you want with `prefer` and restart the node:

```json
{ "prefer": ["10.10.0.0/24"] }
```

## Every helper fails with EOF in a pooled download {#tls-eof}

Symptom: the origin opens fine in a browser, `curl` sometimes works too, but every helper request fails with `EOF` during the TLS handshake.

Cause: recent Go versions add a post-quantum hybrid key exchange to the TLS handshake by default, which makes the ClientHello large enough to span two TCP packets. Some devices on the way out of a network (firewalls, transparent proxies) drop such connections. ChatMesh's download client therefore offers only the classical X25519 and P-256 key exchanges, which keeps the ClientHello in one packet. If you see the same symptom in another Go program, the cause is probably the same.

Connections between nodes are not restricted this way, since private network paths rarely have such devices.

## No member counts as having egress

`download` reports "no member has internet access (egress) right now":

- `egress` defaults to `auto`: the node probes the internet once at startup and records `none` if that fails. The log says `egress probe to ... failed`; `chatmesh status` shows the current egress mode.
- If the probe address is unreachable on your network, set `egress_probe`, or simply `"egress": "direct"`.
- The node ignores the `HTTP_PROXY` / `HTTPS_PROXY` environment variables. To use a proxy, set `"egress": "proxy:http://10.0.0.5:3128"`.
- Restart the node after changing these.

## The origin does not support segmented downloads

The command says why (for example, the server rejects Range requests or does not report the file size), then one helper downloads the whole file, at that helper's egress speed.

## A transfer does not move

- `chatmesh status` shows the transfer state; `chatmesh ls` shows whether holders are `(down)`.
- Once no holder is reachable and nothing has progressed for `stall_timeout` (10 minutes by default), the transfer fails on its own and keeps the blocks received. To give up sooner, run `chatmesh cancel <id>`.

## The peer reports "peer runs an older protocol, upgrade it"

The other node still runs 0.1.0. From 0.2.0 on, node records are signed and the two versions cannot talk to each other. Bring the whole network to one version as described in [Upgrades and releases](upgrade.md#protocol).

## Several nodes on one machine

Use different `CHATMESH_HOME` directories and `--listen` ports; see the end of the [Quick start](quickstart.md). With a long state directory path the control socket moves to the system temp directory; that is expected.

## The state directory was deleted

Without its key the machine is no longer a member. Join again; the old identity stays `down` on the other members, and the root can `chatmesh revoke` it if you like.
