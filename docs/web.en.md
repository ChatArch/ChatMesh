# Status page

A node can serve a read-only web page that shows the whole network: who is online, which path each pair of machines uses, and what is being transferred. The page has no write operations and no accounts.

## Turning it on

Permanently, in `config.json`:

```json
{ "web": "127.0.0.1:17950" }
```

After a restart the node process also serves the page on that address. The default is empty, meaning off.

For a while:

```sh
chatmesh web                         # default 127.0.0.1:17950
chatmesh web --listen 127.0.0.1:18080
```

This reads from the running local node and stops on Ctrl-C.

To view it from another machine, forward the port over SSH:

```sh
ssh -L 17950:127.0.0.1:17950 nas
# then open http://127.0.0.1:17950/ locally
```

## What it shows

- **Overview**: number of members, number online, root node, this node's name, version.
- **Members**: name, state (up / down / revoked), version, advertised addresses with link speeds, whether it has egress, when it was last heard from.
- **Connection matrix**: rows are observers, columns are peers, and each cell is the observer's path to that peer: direct (address and speed), relayed through whom, or unreachable. The data comes from the link summaries in each node's signed record, so one table shows the connectivity of the whole network, for example which pairs only work through a relay.
- **Transfers and jobs**: send, fetch and download running on or recently finished by this node, with rate, progress and per-source split; and the job summaries other nodes announce.
- **Published content**: the same as `chatmesh ls`.

The page refreshes its data every 5 seconds. Its language follows the browser (Chinese or English) and can be switched by hand. It loads no external resources, so it works on machines without internet access.

## Endpoints

| Path | Content |
|---|---|
| `GET /` | single-page HTML |
| `GET /api/status` | all data the page uses, JSON |
| `GET /healthz` | 200 while the node is healthy |

```sh
curl -s http://127.0.0.1:17950/api/status | jq .
```

## Security {#security}

The page contains member names, private addresses and file names. It binds to loopback by default. If you bind it to a non-loopback address, the node logs a warning at startup; put it behind a reverse proxy with authentication, for example:

```nginx
location /chatmesh/ {
    auth_basic           "chatmesh";
    auth_basic_user_file /etc/nginx/chatmesh.htpasswd;
    proxy_pass           http://127.0.0.1:17950/;
}
```
