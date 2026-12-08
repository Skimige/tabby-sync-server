# tabby-sync-server

[English](README.md) | 简体中文

面向 [Tabby](https://github.com/Eugeny/tabby) 终端的自托管配置同步服务端。以单个独立的 Go 二进制文件分发，可直接替代 [tabby-web](https://github.com/Eugeny/tabby-web) 的配置同步功能，无需修改 Tabby 客户端。

## 功能特性

- **零依赖 SQLite 存储**：通过纯 Go 驱动将用户、配置与版本历史保存到本地 SQLite 数据库，启用 WAL（预写式日志）模式，无需 CGO，也无需外部数据库服务。
- **多用户与哈希令牌**：支持多用户，且每个用户可拥有多份配置；仅存储令牌的 SHA-256 哈希值，明文令牌仅在创建或轮换时输出一次。
- **自动版本历史与命令行回滚**：每次配置内容变更时自动保存旧版本快照（每份配置默认保留 50 个版本），可在服务端运行期间查看或恢复被覆盖的配置。
- **相同上传跳过更新**：上传的数据与当前配置完全相同时不更新 `modified_at`，避免客户端出现不必要的重复下载循环。
- **YAML 校验**：默认拒绝无效 YAML 或非映射（mapping）格式的上传内容，防止格式错误的配置导致已同步的客户端出错。
- **直接提供 HTTPS 或配合反向代理**：可直接提供 TLS 1.2+ 服务并在证书续期时自动重新加载，也可运行在反向代理之后并安全记录客户端 IP（默认信任回环地址代理，可通过 `-trust-proxy` 配置）。
- **可验证的发布产物**：GitHub Releases 提供的预编译压缩包附带 SHA-256 校验和与 SLSA（软件制品供应链等级）构建来源证明。

## 安装

### Linux (systemd)

使用 [`deploy/install.sh`](deploy/install.sh) 安装或升级至最新版本：

```sh
curl -fsSL https://raw.githubusercontent.com/Skimige/tabby-sync-server/main/deploy/install.sh | sudo bash
```

如需指定版本标签，或在安装过程中要求验证构建来源证明（需要已完成身份认证的 `gh` 命令行工具）：

```sh
curl -fsSL https://raw.githubusercontent.com/Skimige/tabby-sync-server/main/deploy/install.sh \
  | sudo env VERSION=v1.0.0 VERIFY_ATTESTATION=1 GH_TOKEN="$(gh auth token)" bash
```

首次安装不会自动启动服务；请参阅[部署](#部署)创建用户并启动服务。

### 预编译二进制文件

从 [GitHub Releases](https://github.com/Skimige/tabby-sync-server/releases) 下载适用于 Linux（`amd64`/`arm64`）、macOS（`amd64`/`arm64`）或 Windows（`amd64`）的压缩包。可对照 `SHA256SUMS.txt` 验证校验和，或使用已完成身份认证的 `gh` 命令行工具验证构建来源证明：

```sh
gh attestation verify tabbysync_v1.0.0_linux_amd64.tar.gz --repo Skimige/tabby-sync-server
```

### 通过 Go 安装或从源码构建

```sh
go install github.com/Skimige/tabby-sync-server/cmd/tabbysync@latest
# 或从本地源码目录构建
go build -o tabbysync ./cmd/tabbysync
```

## 快速开始

适用于独立运行（systemd 安装方式请参阅[部署](#部署)）：

1. 创建用户并保存输出的同步令牌：

   ```sh
   tabbysync user add alice
   ```

2. 在 TLS 反向代理后启动服务端（推荐，配置示例见 [`deploy/Caddyfile`](deploy/Caddyfile)），或直接以 HTTPS 模式启动：

   ```sh
   # 运行在 TLS 反向代理之后（默认使用 tabbysync.db）
   tabbysync serve -listen 127.0.0.1:8080

   # 或直接提供 HTTPS 服务
   tabbysync serve -listen :8443 -tls-cert fullchain.pem -tls-key privkey.pem
   ```

   > **注意：** Tabby 强制要求使用 `https://`，会拒绝明文 HTTP 同步地址。如果在局域网中使用自签名证书，请将其添加到各客户端的系统信任证书库中。

3. 在 Tabby 中打开 **Settings → Config sync**（设置 → 配置同步），将 **Sync host**（同步主机）设为 `https://sync.example.com`，将 **Secret sync token**（同步令牌）设为第 1 步保存的令牌。连接成功后，选择 **Upload as a new config**（上传为新配置）或下载已有配置，并启用 **Sync automatically**（自动同步）。

## 命令行与配置

### 命令

```text
tabbysync serve   [flags]                  运行 HTTP(S) 服务端
tabbysync user    add <name>               创建用户并输出同步令牌
tabbysync user    list                     列出用户
tabbysync user    rotate <name>            轮换用户令牌（旧令牌立即失效）
tabbysync user    delete <name>            删除用户及其全部配置
tabbysync config  list [<user>]            列出配置（指定用户或全部用户）
tabbysync config  show <id> [<version>]    输出当前配置或指定历史版本配置
tabbysync config  history <id>             列出指定配置已保存的历史版本
tabbysync config  restore <id> <version>   将指定历史版本恢复为当前配置
tabbysync version                          输出程序版本
```

所有 `user` 与 `config` 子命令均支持在子命令后传入 `-db <path>`（或通过环境变量 `TABBYSYNC_DB` 指定，默认为 `tabbysync.db`），该参数可置于位置参数之前或之后（例如 `tabbysync user add -db data.db alice` 或 `tabbysync user add alice -db data.db`）。这些子命令均可在服务端运行期间安全执行。恢复历史版本时，被替换的当前内容同样会存入版本历史；开启自动同步的客户端会在下一次轮询时（一分钟内）获取恢复后的配置。

### 服务端选项

所有服务端命令行参数均可通过环境变量配置（示例见 [`.env.example`](.env.example)）：

| 参数 | 环境变量 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `-db` | `TABBYSYNC_DB` | `tabbysync.db` | SQLite 数据库路径 |
| `-listen` | `TABBYSYNC_LISTEN` | `:8080` | 监听地址 |
| `-tls-cert` / `-tls-key` | `TABBYSYNC_TLS_CERT` / `TABBYSYNC_TLS_KEY` | *（空）* | 同时设置两项时直接提供 HTTPS 服务 |
| `-history` | `TABBYSYNC_HISTORY` | `50` | 每份配置保留的历史版本数量（`0` 表示禁用历史记录） |
| `-max-body-mb` | `TABBYSYNC_MAX_BODY_MB` | `32` | 最大请求体大小（单位：MiB） |
| `-validate-yaml` | `TABBYSYNC_VALIDATE_YAML` | `true` | 拒绝非 YAML 映射（mapping）格式的上传内容 |
| `-trust-proxy` | `TABBYSYNC_TRUST_PROXY` | `false` | 记录请求日志时信任来自非回环地址代理的 `CF-Connecting-IP`、`X-Real-IP` 和 `X-Forwarded-For` 请求头（回环地址始终受信任） |
| `-log-json` | `TABBYSYNC_LOG_JSON` | `false` | 以 JSON 格式输出结构化日志 |

## 部署

经安全加固的 [`deploy/tabbysync.service`](deploy/tabbysync.service) 服务单元以专用系统用户 `tabbysync` 运行：二进制文件位于 `/opt/tabbysync/tabbysync`（不在 `$PATH` 中），SQLite 数据文件位于 `/opt/tabbysync/data/tabbysync.db`（属主与属组为 `tabbysync:tabbysync`），环境变量配置文件位于 `/etc/tabbysync/tabbysync.env`。

首次通过 systemd 安装后，请检查 `/etc/tabbysync/tabbysync.env`，以 `tabbysync` 身份创建用户（切勿以 `root` 身份执行，否则可能遗留属主为 `root` 的 SQLite WAL 文件与 SHM 共享内存文件，导致服务无法正常运行），然后启动该服务单元：

```sh
sudo -u tabbysync /opt/tabbysync/tabbysync user add alice -db /opt/tabbysync/data/tabbysync.db
sudo systemctl enable --now tabbysync.service
```

服务端收到 `SIGINT`/`SIGTERM` 信号时会平滑关闭，并在 `GET /health` 与 `GET /api/health` 提供无需认证的健康检查接口（SQLite 可访问时返回 `200 ok`，否则返回 `503`）。

## 注意事项

以下限制源于 Tabby 桌面客户端自身机制，无法在服务端解决：

- **最后写入覆盖（Last-write-wins）**：Tabby 不会合并并发修改；如果两台设备在同一同步时间窗口内修改配置，较晚上传的内容会覆盖较早的内容。可使用 `tabbysync config history` 和 `tabbysync config restore` 恢复被覆盖的配置。
- **启动时覆盖**：Tabby 启动时会将上次同步时间戳初始化为 `0`，因此首次同步轮询会下载远端配置，并覆盖尚未上传的离线修改。

## 许可证

MIT — 详见 [`LICENSE`](LICENSE)。
