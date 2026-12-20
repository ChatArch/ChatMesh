# ChatMesh

ChatMesh 是给少数几台内网机器用的对等文件工具。每台机器跑一个用户级节点进程，节点之间凭证书互相认证，然后直接传文件。它是一个静态二进制，只依赖 Go 标准库，没有中心服务器。

三句话说清楚：

- 两台机器之间直接传文件或目录，断了接着传；一台发布、多台各取一份，后取的会从先取完的机器那里拿数据。
- 能上外网的机器替不能上外网的机器下载，几台一起分段下，出口带宽叠加。
- 两台机器连不上时，自动经一台都能连上的机器中转，端到端加密，中转机不落盘。

## 30 秒上手

第一台机器（这里叫 `nas`）：

```sh
curl -fsSL https://raw.githubusercontent.com/ChatArch/ChatMesh/main/install.sh | sh
chatmesh init --name nas
chatmesh up -d
chatmesh invite          # 打印一串 chatmesh1-...，一小时内有效，只能用一次
```

第二台机器（`gpu1`）：

```sh
curl -fsSL https://raw.githubusercontent.com/ChatArch/ChatMesh/main/install.sh | sh
chatmesh join chatmesh1-... --name gpu1
chatmesh up -d
chatmesh peers           # 应该看到 nas，状态为 direct
```

传一个目录过去：

```sh
chatmesh send ~/models/asr gpu1 --to /data/models
```

## 几个词

| 词 | 含义 |
|---|---|
| 成员（member） | 持有一张能回溯到根的证书的节点。只有成员之间能互传数据。 |
| 根（root） | 执行 `init` 建网的那个节点。它的公钥就是这个网络的标识，吊销只能由它签。 |
| 邀请（invite） | 任一成员签发的一次性入网凭据，形如 `chatmesh1-...`。 |
| 清单（manifest） | 一份文件或目录的描述：每个文件的路径、大小、权限和每一块的哈希。 |
| 块（block） | 文件按 4 MiB 切成的定长片段，以 SHA-256 校验。 |
| 中转（relay） | 两台连不上的成员借第三台转发字节。 |
| 帮手（helper） | 在合力下载里替发起者下载一部分内容的成员。 |
| 出口（egress） | 节点访问外网的方式：直连、经代理，或没有。 |

## 接下来

- [安装](install.md)：一行命令装好，或从源码构建。
- [快速上手](quickstart.md)：建网、邀请、入网、开机自启。
- [场景](scenarios.md)：直传、一发多收、合力下载、中转。
- [命令参考](commands.md) 和 [配置参考](config.md)。
