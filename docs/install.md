# 安装

ChatMesh 是单个静态二进制，没有运行时依赖。提供 Linux 和 macOS 的 amd64、arm64 四种构建。安装不需要 root，也不会启动任何进程。

## 安装脚本

```sh
curl -fsSL https://raw.githubusercontent.com/ChatArch/ChatMesh/main/install.sh | sh
```

脚本做的事：

1. 识别系统和架构；
2. 从 GitHub Releases 取最新版本（或 `CHATMESH_VERSION` 指定的版本）的 `chatmesh-<版本>-<系统>-<架构>` 和 `SHA256SUMS`；
3. 校验 SHA-256，先写到 `chatmesh.new`，再改名为 `chatmesh`；
4. 打印装好的版本；如果安装目录不在 `PATH` 里，提示怎么加。

可用的环境变量：

| 变量 | 默认 | 作用 |
|---|---|---|
| `CHATMESH_VERSION` | 最新 Release | 指定版本，如 `v0.2.0` |
| `CHATMESH_BIN_DIR` | `$HOME/.local/bin` | 安装目录 |
| `CHATMESH_BASE_URL` | GitHub Releases | 从别的地址下载，见下一节 |

例如装到 `/opt/bin` 并固定版本：

```sh
curl -fsSL https://raw.githubusercontent.com/ChatArch/ChatMesh/main/install.sh \
  | CHATMESH_VERSION=v0.2.0 CHATMESH_BIN_DIR=/opt/bin sh
```

### 连不上 GitHub 的机器

把 Release 里的二进制和 `SHA256SUMS` 放进任意一个 HTTP 目录（文件名保持不变），再让脚本从那里取：

```sh
# 在一台能访问的机器上，临时开一个目录
python3 -m http.server 8000 --directory ./chatmesh-release

# 在目标机器上（install.sh 本身也可以从同一个目录取）
curl -fsSL http://10.0.0.10:8000/install.sh | CHATMESH_BASE_URL=http://10.0.0.10:8000 sh
```

网络里已经有一台装好的成员后，其余机器更简单的办法是先装任意一个版本，再用 `chatmesh upgrade` 从网内取新版本，见[升级与分发](upgrade.md)。

## go install

有 Go 1.23 或更新版本时：

```sh
go install github.com/ChatArch/ChatMesh/cmd/chatmesh@latest
```

二进制在 `$(go env GOPATH)/bin`。`chatmesh version` 显示的版本取自 Go 的模块信息。

## 从源码构建

```sh
git clone https://github.com/ChatArch/ChatMesh.git
cd ChatMesh
go build -o chatmesh ./cmd/chatmesh      # 本机平台
scripts/build.sh                         # 静态交叉构建到 dist/chatmesh-<版本>-<系统>-<架构>
```

`scripts/build.sh linux/arm64 darwin/arm64` 只构建列出的平台。

## 防火墙

节点默认监听 TCP 17946。要让别的成员拨入本机，放行这个端口的入站连接，来源限定为内网其他成员即可。例如 UFW：

```sh
sudo ufw allow from 10.0.0.0/24 to any port 17946 proto tcp comment chatmesh-peer
```

不放行也能用：本机会主动连向其他成员，并把连接留给对方使用，见[网络路径](network.md)。

## 卸载

```sh
chatmesh service uninstall   # 如果装过开机自启
chatmesh down
rm ~/.local/bin/chatmesh
rm -r ~/.chatmesh            # 密钥、成员表、清单和日志；删掉后本机就不再是成员
```
