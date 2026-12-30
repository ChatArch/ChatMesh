# ChatMesh

[English](README.md) · [文档](https://arch.gh.wzhecnu.cn/ChatMesh/)

ChatMesh 是内网里几台机器之间的对等文件工具。每台机器跑一个用户级节点，节点之间凭邀请和证书链互相认证，之后可以：

- 两台之间直接传文件或目录，断了接着传（`send`）；
- 一台发布、多台各取一份，后取的从先取完的机器那里拿数据（`publish` / `fetch`）；
- 让能上外网的成员分段合力下载一个 URL，几台的出口带宽叠加（`download`）；
- 两台连不上时经一台共同的邻居中转，端到端加密，中转机不落盘。

没有中心服务器。单个静态二进制，只用 Go 标准库，支持 Linux 和 macOS（amd64、arm64）。

自行管理下载的应用可以通过本机 Unix 控制套接字请求 [`https-connect`](https://arch.gh.wzhecnu.cn/ChatMesh/config/#https-connect)。直连的对端提供到指定域名的网络出口，应用负责 TLS 握手和服务器证书校验。此功能默认关闭。

## 安装

```sh
curl -fsSL https://raw.githubusercontent.com/ChatArch/ChatMesh/main/install.sh | sh
```

或者用 Go 1.23 以上：

```sh
go install github.com/ChatArch/ChatMesh/cmd/chatmesh@latest
```

用 Python 工具装（wheel 里只有这个二进制；PyPI 包名是 `chatmesh-cli`，命令仍是 `chatmesh`）：

```sh
uv tool install chatmesh-cli    # 或 pipx install chatmesh-cli、pip install --user chatmesh-cli
```

## 上手

```sh
chatmesh init --name nas && chatmesh up -d       # 第一台：建网
chatmesh invite                                  # 第一台：打印 chatmesh1-...
chatmesh join chatmesh1-... --name gpu1          # 第二台：凭邀请入网
chatmesh up -d                                   # 第二台：启动节点
chatmesh peers                                   # 任一台：看谁可达
chatmesh send ~/models/asr gpu1 --to /data       # 在 nas 上：把目录传给 gpu1
```

## 命令

| 命令 | 作用 |
|---|---|
| `init`、`invite`、`join` | 建网、签发一次性邀请、凭邀请入网 |
| `up [-d]`、`down` | 启动和停止节点 |
| `service install\|uninstall\|status` | 开机自启（systemd 用户单元、launchd） |
| `peers`、`status` | 成员与路径；传输、任务和流量 |
| `send <路径> <成员>` | 传给一台成员 |
| `publish <路径>`、`ls`、`fetch <名称\|ID>` | 一发多收 |
| `download <URL>` | 经有外网的成员合力下载 |
| `cancel <ID>` | 停止传输或下载 |
| `revoke <名字\|ID>` | 吊销成员（仅根节点） |
| `web` | 只读状态网页 |
| `upgrade` | 从网内或 GitHub 取新版本替换本机二进制 |
| `version` | 显示版本 |

完整的命令和配置说明、网络路径、安全模型见文档站：<https://arch.gh.wzhecnu.cn/ChatMesh/>。

## 许可

MIT，见 [LICENSE](LICENSE)。
