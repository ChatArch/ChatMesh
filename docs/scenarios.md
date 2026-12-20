# 场景

例子沿用[快速上手](quickstart.md)里的四台机器：`nas`、`gpu1`、`gpu2`、`laptop`。

## 两机直传：send

```sh
chatmesh send ~/models/asr gpu1 --to /data/models
```

```text
asr  1.2 GiB / 3.4 GiB   35.3%  109.0 MiB/s  running
sent asr (3.4 GiB) to gpu1:/data/models in 32.1s (108.6 MiB/s)
```

过程：本机为 `~/models/asr` 生成一份清单（不向其他成员公布），把清单交给 `gpu1`；`gpu1` 按清单向本机逐块拉取，每块校验 SHA-256 后按偏移直接写进目标文件。数据只在这两台之间走，其他成员的流量计数为零。

- 目标目录：`--to` 给出 `gpu1` 上的目录。省略时是对方的 `~/chatmesh-inbox`；相对路径以对方的家目录为起点。目录不存在会自动创建。
- 发送端不复制数据，块直接从原文件读出。
- 中断与续传：接收端把已完成的块记在 `~/.chatmesh/parts/` 的位图里。接收端节点重启后，未完成的传输自动接着进行，已收的块不再重传。
- 符号链接和特殊文件会被跳过。
- 速度：在千兆链路上，一次 3.4 GiB 的传输跑到 109 MiB/s，与同一链路上的裸 TCP 相当。机器之间有多条网络时，ChatMesh 会选链路速率最高的那条，见[网络路径](network.md)。

所有持有者都不可达且没有任何进展超过 `stall_timeout`（默认 10 分钟，可用 `--timeout` 临时改）时，传输以失败结束，错误信息写明原因，已收的块保留。

## 一发多收：publish 和 fetch

在 `nas` 上发布：

```sh
chatmesh publish ~/release/pack.tar
```

```text
published pack.tar: 1.9 GiB in 1 file(s), id 9c41d2e0a7b3f856...
```

清单随成员间的状态同步（gossip）在几秒内传到所有成员。任一成员都能看到：

```sh
chatmesh ls
```

```text
NAME      SIZE     FILES  ID                PUBLISHED    HOLDERS
pack.tar  1.9 GiB  1      9c41d2e0a7b3f856  12-20 10:15  nas
```

在 `gpu1`、`gpu2`、`laptop` 上各自取：

```sh
chatmesh fetch pack.tar --to /data
```

```text
fetched pack.tar (1.9 GiB) into /data in 18.4s
from: nas 1.1 GiB, gpu2 0.8 GiB
```

- 参数可以是名称、完整 ID 或至少 6 位的 ID 前缀。同名的多份以最新发布的为准；要取旧的就用 ID。`--to` 省略时放进 `~/chatmesh-inbox`。
- 接收端每秒刷新一次持有者集合，同时向多个持有者并发拉块（每个来源默认 4 条连接，配置项 `conns`）。
- 正在接收的节点也会把已经收完的块提供给别人，所以几台同时取时，数据会在它们之间分摊，发布者的网口不是唯一瓶颈。
- 发布者下线后，只要还有一台完整持有者在线，其余机器照样能取。`ls` 的 `HOLDERS` 列标出 `(partial)` 和 `(down)`。

## 合力下载：download {#download}

`gpu1` 不能上外网，`nas` 和 `gpu2` 可以：

```sh
# 在 gpu1 上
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
    participant O as gpu1（发起者）
    participant H as nas / gpu2（帮手）
    participant S as 源站
    H->>O: 认领任务
    O->>H: 分一段（16 MiB，30 秒租约）
    H->>S: HTTP Range 请求
    S-->>H: 这一段的数据
    H-->>O: 边下边转发
    Note over O: 按偏移写盘，最后算整文件 SHA-256
```

- 发起者是任务的属主，不是中心服务器。任务随 gossip 公布，有出口的成员主动来认领。第一个帮手先探测文件大小和源站是否支持 Range，属主据此切段（`--seg`，默认 16 MiB）。
- 帮手循环向属主领一段，用自己的出口下载，边下边传给属主；每段带 30 秒租约，传输中续租。帮手掉线后租约过期，那一段重新分给别的帮手。`--conns` 是每个帮手对源站的并行连接数（默认 4）。
- 属主自己有出口时也作为帮手参与。
- 源站不支持 Range 时，命令说明原因，改由一个帮手整文件流式代下。
- 完成后打印整文件 SHA-256。给了 `--sha256` 就核对，不符时任务失败并删除文件。
- 几台机器的出口带宽会叠加：一次测试中单个帮手 11.1 MB/s，两个帮手合计 22.0 MB/s。

节点怎么判断自己有没有出口，以及怎么走代理，见配置项 [`egress`](config.md#egress)。

## 中转

两台成员直连不上（中间有防火墙、两边都不接受入站、或用 `deny` 人为断开）时，ChatMesh 自动找一台两边都能直连的成员中转，不需要任何命令。

```mermaid
flowchart LR
    laptop -- TLS 链路 --> nas
    nas -- TLS 链路 --> gpu2
    laptop -. 端到端 TLS（nas 只看到密文） .-> gpu2
```

- 中转机只在两条已认证的连接之间复制字节，不写盘；两端在中转流里再建立一层自己的 TLS，中转机看到的只有密文。
- `chatmesh peers` 里显示为 `relay via nas`。
- 中转机在传输中途下线，会改走另一台可用的中转机，传输继续。
- 走中转期间，节点会定期重试直连；直连恢复后，新的请求改走直连。
- 不支持多级中转：中转机必须能同时直连两端。

详细的连接方式见[网络路径](network.md)。
