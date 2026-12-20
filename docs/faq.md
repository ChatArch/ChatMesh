# 常见问题与排错

先看两样东西：`chatmesh peers`（谁可达、走哪条路）和节点日志（`up -d` 时在 `~/.chatmesh/node.log`，systemd 下用 `journalctl --user -u chatmesh`）。

## 命令报 “no node is running”

命令要连本机节点的控制套接字。先 `chatmesh up -d`。如果节点在跑却仍然报错，检查两边的 `CHATMESH_HOME` 是否一致：systemd 服务和你的 shell 可能用了不同的状态目录。

## 入网失败

- **邀请过期或已用过。** 邀请默认 1 小时有效，只能用一次。在签发节点上重新 `chatmesh invite`。
- **连不上签发者。** 新机器要能拨通邀请里的某个地址。在新机器上试 `nc -vz 10.0.0.10 17946`。地址不对时，在签发节点上用 `advertise` 写明正确地址，重启后重新签发邀请。
- **签发者没在运行。** `invite` 只写文件，入网时签发节点必须在运行。
- **签发者设了 `no_inbound`。** 这样的节点不能签发邀请，换一台能接受入站的成员签发。

## 防火墙

节点默认监听 TCP 17946。放行这个端口的入站连接（来源限定为成员机器）后，双方都能拨出：

```sh
sudo ufw allow from 10.0.0.0/24 to any port 17946 proto tcp comment chatmesh-peer
```

不放行也能工作，只是这台机器只能主动连别人，见下一节。

## 机器不接受入站连接

只要两台中有一台能拨通另一台，就能互相收发：拨出的一方会把连接留给对方使用，`peers` 里对方显示 `direct (inbound link)`。两台都不接受入站时自动走中转，显示 `relay via <名字>`；这时要求网里有第三台两边都能连上。明确不想监听的机器（笔记本、临时机）在 `init` / `join` 时加 `--no-inbound`。

## 一直显示 relay，明明能直连

- 查对方通告的地址是否正确：`chatmesh peers --json` 里的地址列表。容器、VPN 网卡的地址可能被通告出去却不可达；用 `advertise` 写明。
- 查 `config.json` 里有没有遗留的 `deny`。
- 直连恢复后，节点会在下一轮重试时切回直连，不用重启。

## 走了慢的那张网卡

`peers` 的 `PATH` 列显示实际路径。速率未知（macOS、虚拟网卡读不到 `speed`）的地址分值为 0，可能排不到前面。用 `prefer` 写明想走的网段并重启节点：

```json
{ "prefer": ["10.10.0.0/24"] }
```

## 合力下载时帮手全部报 EOF {#tls-eof}

现象：源站在浏览器里能打开，`curl` 有时也行，但帮手的每个请求都在 TLS 握手时以 `EOF` 失败。

原因：新版 Go 默认在 TLS 握手里加入后量子混合密钥交换，ClientHello 因此变大，分成两个 TCP 包发送。某些网络出口上的设备（防火墙、透明代理）会丢弃这种连接。ChatMesh 的下载客户端因此只提供 X25519 和 P-256 两种传统密钥交换，ClientHello 能放进一个包。如果你在其他 Go 程序里遇到同样的现象，原因多半相同。

节点之间的连接不受这个限制，因为内网路径上通常没有这类设备。

## 没有成员被当作出口

`download` 报 “no member has internet access (egress) right now”：

- `egress` 默认 `auto`，节点启动时探测一次外网，失败就记为 `none`。日志里有 `egress probe to ... failed`。`chatmesh status` 显示当前的出口方式。
- 探测地址在你的网络里不可达时，设 `egress_probe`，或直接写 `"egress": "direct"`。
- 节点不读 `HTTP_PROXY` / `HTTPS_PROXY` 环境变量。要经代理，写 `"egress": "proxy:http://10.0.0.5:3128"`。
- 改完重启节点。

## 源站不支持分段下载

命令会说明原因（例如服务器不接受 Range 请求，或不给出文件大小），然后改由一个帮手整文件代下，速度就是那一个帮手的出口速度。

## 传输卡住不动

- `chatmesh status` 看传输状态，`chatmesh ls` 看持有者是否 `(down)`。
- 所有持有者都不可达且没有进展超过 `stall_timeout`（默认 10 分钟）后，传输自动以失败结束，已收的块保留。想更早放弃就 `chatmesh cancel <ID>`。

## 对方报 “peer runs an older protocol, upgrade it”

对方还在跑 0.1.0。0.2.0 起节点记录要签名，两个版本不能互通。按[升级与分发](upgrade.md#protocol)里的步骤把整网升到同一版本。

## 在一台机器上起多个节点

用不同的 `CHATMESH_HOME` 和 `--listen` 端口，见[快速上手](quickstart.md)末尾。状态目录路径很长时，控制套接字会放到系统临时目录，这是正常的。

## 删除了状态目录

密钥丢了，这台机器就不再是成员。重新 `join` 一次即可；旧身份在其他成员那里会一直显示为 `down`，需要时由根节点 `chatmesh revoke` 掉。
