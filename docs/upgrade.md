# 升级与分发

## 发布产物

每个 `v*` 标签在 GitHub Releases 上产生四个二进制和一份校验和：

```text
chatmesh-v0.2.0-linux-amd64
chatmesh-v0.2.0-linux-arm64
chatmesh-v0.2.0-darwin-amd64
chatmesh-v0.2.0-darwin-arm64
SHA256SUMS
```

`install.sh` 和 `chatmesh upgrade` 都按这个命名找文件。

## 网内升级

网络里的机器不必各自去 GitHub 下载。一台机器拿到新构建并发布，其余机器从网内取。

### 一台机器从 GitHub 取

```sh
chatmesh upgrade --from-github            # 最新版本
chatmesh upgrade --from-github v0.2.0     # 指定版本
```

它通过[合力下载](scenarios.md#download)从 Release 取本机平台的二进制和 `SHA256SUMS`，所以本机没有外网出口也行，只要网里有一台有。校验通过后把构建 `publish` 到网内，再替换本机二进制。加 `--all-platforms` 则四个平台的构建都取来发布，适合网里混有 Linux 和 macOS、x86 和 ARM 的情况。

GitHub 不可达时，用配置项 `release_url` 指向一个镜像，目录结构与 Release 下载地址相同。

### 其余机器从网内取

```sh
chatmesh upgrade
```

它在 `chatmesh ls` 里找名为 `chatmesh-<版本>-<本机系统>-<本机架构>` 的单文件清单，按语义版本挑比本机新的，取回后原子替换本机二进制（先写 `<路径>.new` 再改名）。也可以给出版本：`chatmesh upgrade v0.2.0`。

持有该构建的机器（例如刚发布它的那台）升级时直接用本地文件，不再取回。

### 重启

替换二进制不影响正在运行的节点，它继续用旧代码。重启后才用新版本：

```sh
chatmesh upgrade --restart                # 替换后立即重启本机节点
# 或者手动
chatmesh down && chatmesh up -d
systemctl --user restart chatmesh         # 装了开机自启服务时
```

`--restart` 会等旧进程退出再起新的；在 systemd 管理下改用 `systemctl --user restart`。

### 自己构建的版本

也可以发布自己构建的二进制，只要文件名符合上面的命名：

```sh
scripts/build.sh linux/amd64 linux/arm64
chatmesh publish dist/chatmesh-v0.2.1-linux-amd64
chatmesh publish dist/chatmesh-v0.2.1-linux-arm64
# 其他机器
chatmesh upgrade v0.2.1 --restart
```

## 协议版本 {#protocol}

节点之间的协议带版本号。0.2.0 起节点记录要签名，协议版本加了一；0.2.0 节点遇到 0.1.0 节点时，握手会明确报错 `peer runs an older protocol, upgrade it`，而不是静默连不上。

从 0.1.0 升到 0.2.0，趁所有节点都还在跑 0.1.0 时完成分发，最后统一重启：

```sh
# 一台机器：手动下载 0.2.0 各平台二进制，发布到网内（0.1.0 的 publish 即可）
chatmesh publish chatmesh-v0.2.0-linux-amd64
# 其余每台机器：0.1.0 的 upgrade 需要写明版本
chatmesh upgrade v0.2.0
# 发布的那台：0.1.0 的 upgrade 会拒绝本机已持有的构建，直接覆盖二进制
cp chatmesh-v0.2.0-linux-amd64 ~/.local/bin/chatmesh.new && mv ~/.local/bin/chatmesh.new ~/.local/bin/chatmesh
# 全部替换后，逐台重启
chatmesh down && chatmesh up -d
```

## 维护者：发一个版本

1. 把 `VERSION` 文件改成新版本号（如 `0.2.1`），更新 `CHANGELOG.md`，合并到 `main`。
2. 打标签并推送：`git tag v0.2.1 && git push origin v0.2.1`。
3. Release 工作流构建四个平台、生成 `SHA256SUMS` 并创建 Release。之后 `install.sh` 默认就会装这个版本。
