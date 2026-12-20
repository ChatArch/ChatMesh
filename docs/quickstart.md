# 快速上手

下面用四台机器做例子：`nas`、`gpu1`、`gpu2`、`laptop`。管理网是 10.0.0.0/24，`nas`、`gpu1`、`gpu2` 之间另有一条 10.10.0.0/24 的高速存储网。每台都已[安装](install.md)好 `chatmesh`。

## 1. 建网

在第一台机器上：

```sh
chatmesh init --name nas
chatmesh up -d
```

`init` 生成本机的 ed25519 密钥，并签一张给自己的证书，本机成为这个网络的根。`up -d` 在后台启动节点，日志写到 `~/.chatmesh/node.log`；不加 `-d` 则在前台运行，日志打到终端。

名字只能用字母、数字和 `-_.`，最长 32 个字符；不给 `--name` 时取主机名的第一段。

## 2. 邀请

每台要加入的机器需要一个邀请。在任意一台已在运行的成员上：

```sh
chatmesh invite              # 默认 1 小时有效
chatmesh invite --ttl 24h    # 有效期更长
```

输出是一行 `chatmesh1-...`。里面有根公钥、签发节点的地址和一个随机密钥；签发节点只保存密钥的哈希，用过一次即作废。把这一行用你信任的方式（SSH 会话、内部聊天）带到新机器上。

!!! note
    新机器入网时要连上签发节点，所以签发节点要在运行，而且新机器能拨通它的地址。设了 `no_inbound` 的节点不能签发邀请。

## 3. 入网

在新机器上：

```sh
chatmesh join chatmesh1-... --name gpu1
chatmesh up -d
```

`join` 连签发节点，核对对方确实在这个网络的证书链上，出示邀请里的密钥，拿回自己的证书和成员表。之后 `up -d` 启动节点，它会在几秒内连上其他成员。

对 `gpu2`、`laptop` 重复第 2、3 步。`laptop` 经常换网络、不接受入站连接，入网时加 `--no-inbound`：

```sh
chatmesh join chatmesh1-... --name laptop --no-inbound
```

## 4. 看状态

```sh
chatmesh peers
```

```text
NAME    ID                STATE                  PATH                            LAST SEEN
nas     3f2a9c0d1e4b5a67  self                   -                               (this node)
gpu1    a81c44e09b2f7d13  direct (dialed)        direct 10.10.0.11 (10000 Mb/s)  2s ago
gpu2    5d0e7f61c2a39b84  direct (dialed)        direct 10.10.0.12 (10000 Mb/s)  1s ago
laptop  c47b2e18f05d9a36  direct (inbound link)  direct 10.0.0.31 (1000 Mb/s)    3s ago
```

实际输出在 `PATH` 后还有一列 `ADDRESSES`，列出对端通告的全部地址，这里省略。

`STATE` 说明连接从哪边建立；`PATH` 说明数据实际走哪条路径：直连时给出对端地址和链路速率，中转时是 `relay via <名字>`。`chatmesh status` 显示进行中的传输、每个对端的收发字节数和中转统计。两者都可加 `--json`。

## 5. 开机自启

```sh
chatmesh service install
```

Linux 上它写入 `~/.config/systemd/user/chatmesh.service`，执行 `systemctl --user daemon-reload` 和 `enable --now`。用户级服务默认只在用户登录时运行；如果命令提示 linger 未开启，执行它给出的那一行：

```sh
sudo loginctl enable-linger $USER
```

macOS 上它写入 `~/Library/LaunchAgents/io.chatarch.chatmesh.plist` 并加载。

如果之前用 `up -d` 起了节点，`service install` 会先把它停掉。之后用 `chatmesh service status` 查看，用 `chatmesh service uninstall` 撤销；在服务管理下重启节点用 `systemctl --user restart chatmesh`。

## 6. 传第一份文件

```sh
chatmesh send ~/datasets/eval gpu1 --to /data/datasets
```

接下来可以看[场景](scenarios.md)。

## 在一台机器上试多个节点

每个节点的全部状态都在 `$CHATMESH_HOME`（默认 `~/.chatmesh`）里。用不同的目录和端口就能在一台机器上起几个节点，适合先试一下：

```sh
export CHATMESH_HOME=/tmp/cm-a
chatmesh init --name alpha --listen 127.0.0.1:18001
chatmesh up -d
inv=$(chatmesh invite)

CHATMESH_HOME=/tmp/cm-b chatmesh join "$inv" --name beta --listen 127.0.0.1:18002
CHATMESH_HOME=/tmp/cm-b chatmesh up -d
CHATMESH_HOME=/tmp/cm-b chatmesh peers
```

用完后分别 `chatmesh down` 并删掉两个目录。
