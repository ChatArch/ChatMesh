# 命令参考

```text
chatmesh <命令> [参数] [选项]
```

选项可以写在位置参数前面、中间或后面；`--` 之后的内容一律当作位置参数。除 `init`、`invite`、`join`、`up`、`service`、`version` 外，其他命令都通过状态目录里的控制套接字（`ctl.sock`）和本机正在运行的节点对话，节点没在运行时会提示先 `chatmesh up -d`。

所有命令都使用 `$CHATMESH_HOME` 指向的状态目录，默认 `~/.chatmesh`。

## 总览

| 命令 | 作用 |
|---|---|
| [`init`](#init) | 建一个新网络，本机为根 |
| [`invite`](#invite) | 签发一次性邀请 |
| [`join`](#join) | 凭邀请入网 |
| [`up`](#up) | 运行节点 |
| [`down`](#down) | 停止节点 |
| [`service`](#service) | 安装、卸载、查看开机自启服务 |
| [`peers`](#peers) | 成员及到每个成员的路径 |
| [`send`](#send) | 把文件或目录送到一台成员 |
| [`publish`](#publish) | 发布一份清单 |
| [`ls`](#ls) | 列出已发布的清单 |
| [`fetch`](#fetch) | 取一份已发布的清单 |
| [`download`](#download) | 由有出口的成员合力下载一个 URL |
| [`status`](#status) | 本节点、进行中的传输和任务、流量计数 |
| [`cancel`](#cancel) | 停止一个传输或下载任务 |
| [`revoke`](#revoke) | 吊销成员（仅根节点） |
| [`web`](#web) | 临时打开只读状态网页 |
| [`upgrade`](#upgrade) | 从网内或 GitHub 取新版本并替换本机二进制 |
| [`version`](#version) | 显示版本 |

## 建网与入网

### init

```text
chatmesh init [--name N] [--listen ADDR] [--advertise A,B] [--no-inbound]
```

生成本机密钥，建立一个新网络，本机成为根。状态目录里已有密钥或成员表时拒绝执行。

| 选项 | 默认 | 说明 |
|---|---|---|
| `--name` | 主机名第一段 | 节点名，字母、数字、`-_.`，最长 32 |
| `--listen` | `:17946` | 监听地址 |
| `--advertise` | 各网卡的 IPv4 地址 | 别的成员拨本机用的地址，逗号分隔，如 `10.0.0.10:17946,10.10.0.10:17946` |
| `--no-inbound` | 关 | 不监听，只往外连 |

这些选项写进 `config.json`，之后可以直接改文件，见[配置参考](config.md)。

### invite

```text
chatmesh invite [--ttl 1h]
```

打印一个一次性邀请 `chatmesh1-...`。任何成员都能签发；设了 `no_inbound` 的节点不能签发（新机器要能连上签发者）。`--ttl` 接受 Go 的时长写法，如 `30m`、`24h`。

### join

```text
chatmesh join <邀请> [--name N] [--listen ADDR] [--advertise A,B] [--no-inbound]
```

凭邀请入网。签发节点必须正在运行。选项同 `init`。成功后用 `chatmesh up -d` 启动节点。

## 节点

### up

```text
chatmesh up [-d]
```

运行节点。不加 `-d` 在前台运行，日志打到标准错误；加 `-d` 转到后台，日志追加到 `node.log`，等节点就绪后返回。节点已在运行时报错。已安装开机自启服务时，`up -d` 会提示改用 `systemctl --user` 管理。

### down

```text
chatmesh down
```

让节点退出并等待最多 10 秒。

### service

```text
chatmesh service install|uninstall|status
```

| 子命令 | Linux | macOS |
|---|---|---|
| `install` | 写 `~/.config/systemd/user/chatmesh.service`（`ExecStart=<本程序> up`，`Restart=on-failure`），`daemon-reload`，`enable --now` | 写 `~/Library/LaunchAgents/io.chatarch.chatmesh.plist` 并加载 |
| `uninstall` | 停止、禁用并删除单元文件 | 卸载并删除 plist |
| `status` | 显示服务状态 | 显示服务状态 |

- `CHATMESH_HOME` 不是默认值时，服务里会带上 `Environment=CHATMESH_HOME=...`。
- `install` 前若有 `up -d` 起的节点在跑，先把它停掉。
- Linux 上 linger 未开启时打印一行 `sudo loginctl enable-linger $USER` 供你执行；命令本身不调用 sudo。

## 查看

### peers

```text
chatmesh peers [--json]
```

列出所有成员：名字、ID、连接状态、路径、最近一次联系。

| `STATE` | 含义 |
|---|---|
| `self` | 本机 |
| `direct (dialed)` | 本机拨通了对方 |
| `direct (inbound link)` | 对方拨入并把连接留给本机使用 |
| `relay via <名字>` | 经该成员中转 |
| `down` | 不可达 |

`PATH` 列给出数据实际走的路径，如 `direct 10.10.0.11 (10000 Mb/s)` 或 `relay via nas`。`--json` 输出每个成员的完整记录，其中 `path_addr`、`path_speed`（Mb/s，0 表示未知）、`rtt_ms` 对应所选路径。

### status

```text
chatmesh status [--json]
```

显示本节点的名字、ID、版本、运行时长、监听地址、出口方式、状态目录、接收中的传输、本机发起的下载任务和中转统计。每个对端的 `WIRE` 统计直连链路的全部流量，含 TLS。`DATA` 统计文件数据，并在每条 `https-connect` 连接关闭后计入转发的应用 TLS 字节。

### web

```text
chatmesh web [--listen 127.0.0.1:17950]
```

临时起一个只读状态网页，连本机节点读数据，Ctrl-C 结束。常驻的网页用配置项 `web`。详见[状态网页](web.md)。

## 传输

### send

```text
chatmesh send <路径> <成员> [--to DIR] [--timeout 10m]
```

把本机的文件或目录送到一台成员，数据只在两端之间走。命令阻塞并显示进度，完成后打印耗时和平均速率。

| 选项 | 默认 | 说明 |
|---|---|---|
| `--to` | 对方的 `~/chatmesh-inbox` | 对方机器上的目标目录；相对路径以对方家目录为起点 |
| `--timeout` | 配置项 `stall_timeout`（10 分钟） | 没有任何进展且对方不可达超过这么久就以失败结束 |

### publish

```text
chatmesh publish <路径>
```

为文件或目录生成清单并公布给所有成员。数据不复制，直接从原文件供块，所以发布后不要改动或移走这些文件。打印清单 ID；跳过的符号链接和特殊文件会单独报数。

### ls

```text
chatmesh ls [--json]
```

列出全网已发布的清单，新的在前：名称、大小、文件数、ID 前 16 位、发布时间、持有者。持有者后面的 `(partial)` 表示只有部分块，`(down)` 表示当前不可达。

### fetch

```text
chatmesh fetch <名称|ID> [--to DIR] [--timeout 10m]
```

从所有持有者并发取一份清单。参数可以是名称、完整 ID 或至少 6 位的 ID 前缀；同名时取最新的。`--to` 默认是 `~/chatmesh-inbox`。完成后打印从每个来源各取了多少。

### download

```text
chatmesh download <URL> [--to PATH] [--sha256 HEX] [--seg 16MiB] [--conns 4]
```

| 选项 | 默认 | 说明 |
|---|---|---|
| `--to` | `~/chatmesh-inbox/<URL 文件名>` | 目标文件；给的是已有目录时放到目录里 |
| `--sha256` | 无 | 期望的 SHA-256；不符时删除文件并报错 |
| `--seg` | `16MiB` | 段大小，接受 `KiB`、`MiB`、`GiB`（及 `k`、`m`、`g`）后缀 |
| `--conns` | `4` | 每个帮手对源站的并行连接数 |

网络里当前没有任何成员有出口时直接报错。过程见[合力下载](scenarios.md#download)。

### cancel

```text
chatmesh cancel <ID>
```

停止一个正在进行的传输（ID 至少 6 位前缀，见 `status`）或下载任务。

## 管理

### revoke

```text
chatmesh revoke <名字|ID>
```

吊销一个成员。只有根节点能执行。吊销记录由根签名，随 gossip 扩散；被吊销的节点之后无法再与任何成员建立连接。

### upgrade

```text
chatmesh upgrade [版本] [--restart]
chatmesh upgrade --from-github [版本] [--all-platforms] [--restart]
```

| 用法 | 说明 |
|---|---|
| `upgrade` | 在网内已发布的构建里找比本机新的版本（按语义版本比较），取回并替换本机二进制 |
| `upgrade v0.2.0` | 取指定版本 |
| `--from-github [版本]` | 经合力下载从 GitHub Release 取本机平台的二进制和 `SHA256SUMS`，校验后发布到网内，再替换自己；不给版本取最新 |
| `--all-platforms` | 和 `--from-github` 一起用：四个平台的构建都取来发布 |
| `--restart` | 替换后重启本机节点（服务管理下用 `systemctl --user restart`） |

不带 `--restart` 时，正在运行的节点继续用旧代码，直到你重启它。详见[升级与分发](upgrade.md)。

### version

```text
chatmesh version
```

```text
chatmesh v0.2.0 (go1.23.4, linux/amd64)
```

## 环境变量

| 变量 | 作用 |
|---|---|
| `CHATMESH_HOME` | 状态目录，默认 `~/.chatmesh` |
| `CHATMESH_HTTPS_PEERS`、`CHATMESH_HTTPS_HOSTS` | 出口节点启动时读取，见[应用的 HTTPS 出口](config.md#https-connect) |
| `CHATMESH_VERSION`、`CHATMESH_BIN_DIR`、`CHATMESH_BASE_URL` | 只供 `install.sh` 使用，见[安装](install.md) |
