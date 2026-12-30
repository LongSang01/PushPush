# PushPush

PushPush 是一个轻量、自托管的推送通知平台。通过 HTTP API 发送消息，服务端经 WebSocket 长连接实时下发到 Android 设备。

- **服务端**：Go 编写，内嵌纯 Go SQLite（`modernc.org/sqlite`，无 CGO），编译后为单个二进制文件。
- **管理后台**：Vue 3 编写，预压缩后嵌入服务端二进制，运行时零额外依赖。
- **Android 客户端**：Kotlin 编写，支持 WebSocket 实时接收、离线补拉和可配置的后台保活。

## 目录

- [功能特性](#功能特性)
- [快速开始](#快速开始)
- [配置说明](#配置说明)
- [发送通知](#发送通知)
- [Android 客户端](#android-客户端)
- [生产部署](#生产部署)
- [运维管理](#运维管理)
- [安全设计](#安全设计)
- [开发与目录结构](#开发与目录结构)

## 功能特性

- **HTTP 实时推送**：API Key 鉴权，WebSocket 实时下发，断线重连后自动增量补拉。
- **设备分组隔离**：设备归属单个分组（新配对设备默认进入默认分组），API Key 可绑定多个分组，仅能向绑定的分组推送。
- **管理后台**：设备与分组管理、API Key 管理、扫码配对、快速测试、多分组发送台、历史消息与设备回执查询。
- **回执与统计**：到达、展示、点击、滑掉回执统计，区分 WebSocket 实时与 HTTP 补拉通道，按服务端时钟计算延迟。
- **灵活部署**：支持 Nginx 反向代理或独立 SSL 直连，支持多级子路径挂载与 TLS 证书热重载。
- **轻量运行**：无需 Redis、PostgreSQL 或外部消息队列。

## 快速开始

### 环境要求

- Go 1.26+
- Node.js 20+

### 构建并运行

必须先构建前端后才可以构建后端：

```bash
# 1. 构建前端
cd web
npm install
npm run build

# 2. 编译服务端
cd ../server
go build -o push-server ./cmd/push-server

# 3. 启动服务
./push-server
```

默认监听 `127.0.0.1:8080`，数据目录为 `./data`。

### 初始化管理员

首次启动时，终端会输出一次性初始化码，并写入 `<data_dir>/initial_setup_code`（权限 `0600`）。

浏览器打开 `http://127.0.0.1:8080/admin`，输入初始化码并设置管理员用户名与密码（至少 12 位）。初始化完成后该文件会自动删除。

## 配置说明

通过 `-config` 指定 YAML 配置文件：

```bash
./push-server -config /path/to/config.yml
```

完整配置项：

```yaml
listen: "127.0.0.1:8080" # 监听地址
data_dir: "/opt/pushpush/data" # 数据目录
base_path: "" # 可选：子路径前缀，如 /push
trusted_proxies: # 可选：可信反向代理 IP/CIDR，默认可信本机回环
  - "127.0.0.1"
  - "::1"
# tls_cert: "/path/fullchain.pem" # 可选：与 tls_key 成对配置后启用独立 SSL
# tls_key: "/path/privkey.pem"
# pull_allow_private_targets: false # 可选：为 true 时完全绕过定时拉取的 SSRF IP 黑名单（兼容开关）
# pull_blocked_cidrs:               # 可选：定时拉取 SSRF 黑名单（CIDR 或单个 IP）；不填用下方默认私网黑名单，显式写 [] 表示不拦截
#   - "0.0.0.0/8"
#   - "10.0.0.0/8"
#   - "100.64.0.0/10"
#   - "127.0.0.0/8"
#   - "169.254.0.0/16"
#   - "172.16.0.0/12"
#   - "192.168.0.0/16"
#   - "192.0.0.0/24"
#   - "192.0.2.0/24"
#   - "192.88.99.0/24"
#   - "198.18.0.0/15"
#   - "198.51.100.0/24"
#   - "203.0.113.0/24"
#   - "224.0.0.0/4"
#   - "240.0.0.0/4"
#   - "::/128"
#   - "::1/128"
#   - "100::/64"
#   - "2001:db8::/32"
#   - "fc00::/7"
#   - "fe80::/10"
#   - "ff00::/8"
```

| 字段                   | 默认值                 | 说明                                                    |
| ---------------------- | ---------------------- | ------------------------------------------------------- |
| `listen`               | `127.0.0.1:8080`       | 监听地址（`host:port`）                                 |
| `data_dir`             | `./data`               | SQLite 数据库与运行数据存放目录                         |
| `base_path`            | 空（根路径）           | 子路径挂载前缀，不能为 `/admin`、`/v1` 或 `/healthz`    |
| `trusted_proxies`      | `["127.0.0.1", "::1"]` | 信任其 `X-Forwarded-For` / `X-Real-IP` 的代理地址或网段 |
| `tls_cert` / `tls_key` | 空                     | 证书与私钥路径，需成对填写；填写后启用 HTTPS/WSS        |
| `pull_blocked_cidrs`   | 全部私网/回环/链路本地/CGNAT 等（见上） | 定时拉取 SSRF IP 黑名单，支持 CIDR 或单 IP；修改 `config.yml` 后重启生效；显式写 `[]` 表示不拦截 |
| `pull_allow_private_targets` | `false`          | 为 `true` 时直接绕过 `pull_blocked_cidrs` 黑名单（开启后请自行约束模板 URL） |

配置文件包含敏感路径与权限要求，建议设置 `chmod 600`。更多示例见 `deploy/config/`。

## 定时拉取订阅（GitHub / GitLab Releases 等）

管理后台左侧「拉取订阅」提供三个子页：

- **订阅任务**：选择源模板并填写参数（如 `owner`、`repo` 或 `project`）、标准 5 段 cron（最小间隔 5 分钟）与时区、鉴权 Token（加密权限隔离存储、接口不回显）、拉取限流分组和目标设备分组。默认首次正式运行只记录版本基线、不推送，之后检测到新版本才推送；支持 ETag / Last-Modified 条件请求（304 不解析、不推送，GitHub 304 不占 API 配额）和 `change` / `semver` 两种版本比较模式。支持立即运行、试运行（不推送）、测试推送与最近 50 条运行历史。
- **拉取分组（限流）**：多个订阅可归入同一限流分组（如 GitHub 组、GitLab 组），组内共享每分钟令牌桶、每小时滑动窗口、并发上限与限流冷却。冷却截止时间持久化到 SQLite，重启不丢。
- **源模板（YAML）**：内置 GitHub Releases 与 GitLab Releases 只读模板（可「另存为副本」修改），支持 `http` 与 `script`（内联 JS 或联网导入 JS 库）两类。最简只需 `name` 和 `request.url`，其余（`match`、`extract`、`output`、参数化 `request`、模板变量过滤器、`rate_group`/`rate_limit` 限流规则等）按需配置。

安全限制：拉取默认仅允许 `https://`（调试可在模板设 `request.allow_http: true`，但仍受 IP 限制）；默认拦截回环、内网、链路本地与 `100.64.0.0/10` 地址（含云厂商元数据 IP）并防 DNS Rebinding，不读取系统代理环境变量，重定向最多 3 跳且逐跳校验，响应体上限 1MB，拉取间隔最短 5 分钟。

### 独立本地拉取器 `push-puller`

`push-puller`（`server/cmd/push-puller`）是可单独静态编译的本地拉取二进制，复用服务端同一个 `pull.Engine`（模板执行、cron、限流、版本去重与参数校验均一比一对齐），不监听端口、零业务硬编码。它在本地拉取后通过 API Key 调远端 `POST /v1/send` 推送，**目标设备分组由该 Key 绑定的分组决定**。基线保存在 `data_dir/push.db`：推送返回 2xx 才推进 `last_version`，重试使用稳定幂等键，首次默认只建基线。

```bash
# 构建（交叉编译 ARM64 加 GOOS=linux GOARCH=arm64）
cd server && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o push-puller ./cmd/push-puller

# 凭据加密：支持密码/Token 与 API Key 存放 enc:v1: 密文（AES-256-GCM，默认密钥 PushPush@2026，可用 secret_key 覆盖）
printf '%s' '密码或Key' | ./push-puller -encrypt > password && chmod 600 password

# 常用命令（配置或模板改动后需重启服务生效）
./push-puller -config puller.yml -check             # 校验配置与模板，不联网
./push-puller -config puller.yml -test 任务名 [-push] # 预览（默认不推送）；加 -push 强发测试消息不改基线
./push-puller -config puller.yml -run 任务名         # 手动正式运行一次
./push-puller -config puller.yml -once               # 跑完所有启用任务后退出
```

配置项说明见 `deploy/puller/config.yml.example`（`template_file` 加载外置 YAML，也可用 `template: |` 内联；`api_key` / `auth_token` 支持 `_file`/`_env` 与 `enc:v1:` 密文）。

#### systemd 部署（默认目录 `/opt/pushpuller`）

与服务端 `/opt/pushpush` 的布局一致：二进制、配置、模板、密钥和数据全部放在 `/opt/pushpuller` 一个目录内，不额外创建系统用户。除 systemd 必需的 unit 文件外没有任何外部文件：

```bash
sudo mkdir -p /opt/pushpuller/data
sudo cp server/push-puller /opt/pushpuller/push-puller
sudo cp deploy/puller/config.yml.example /opt/pushpuller/config.yml
sudo cp deploy/puller/github-release.yml.example /opt/pushpuller/github-release.yml
printf '%s\n' 'sk_live_xxxx' | sudo tee /opt/pushpuller/api_key >/dev/null
sudo chmod 0755 /opt/pushpuller/push-puller
sudo chmod 0600 /opt/pushpuller/config.yml /opt/pushpuller/api_key

sudo cp deploy/systemd/push-puller.service /etc/systemd/system/push-puller.service
sudo systemctl daemon-reload
sudo systemctl enable --now push-puller
```

修改配置或模板后执行 `sudo systemctl restart push-puller` 生效。若自定义了 `data_dir`，需同步调整 unit 中的 `ReadWritePaths`。

#### 卸载清理

```bash
sudo systemctl disable --now push-puller
sudo rm -f /etc/systemd/system/push-puller.service
sudo rm -rf /opt/pushpuller
sudo systemctl daemon-reload
```

卸载后无系统用户、`/var/lib`、`/etc` 子目录或 `/usr/local/bin` 残留（若要清理远端推送权限，再到远端后台「API Key」删除对应 Key 即可）。

## 发送通知

在管理后台「API Key」页面创建 Key，并为其选择一个或多个目标分组。完整 Key 仅在创建时显示一次。

```bash
curl -X POST https://push.example.com/v1/send \
  -H "Authorization: Bearer sk_live_xxxx" \
  -H "Content-Type: application/json" \
  -d '{
    "title": "构建完成",
    "body": "release v1.2.3 已发布",
    "priority": 4,
    "tag": "ci-build",
    "click_url": "https://ci.example.com/build/123",
    "idempotency_key": "build-123"
  }'
```

### 请求字段

| 字段              | 说明                                                                              |
| ----------------- | --------------------------------------------------------------------------------- |
| `title`           | 标题，最长 256 字节                                                               |
| `body`            | 正文，最长 8 KB                                                                   |
| `priority`        | 优先级 1–5，默认 3                                                                |
| `tag`             | 折叠标签（相同标签的通知折叠显示），仅限白名单字符                                |
| `click_url`       | 点击通知后打开的链接，须为 `https://`                                             |
| `idempotency_key` | 可选，幂等键（最长 128 字符，按 Key 隔离），也可通过 `Idempotency-Key` 请求头传递 |

### 行为约定

- 目标分组由 API Key 绑定的分组决定，请求体中的 `group_ids` 会被忽略。创建或修改 Key 时至少需要一个有效分组。Key 后续改组只影响新消息，历史消息保留发布时的目标分组快照。
- 请求须携带 `Content-Type: application/json`，请求体不超过 16 KB，不支持 GET 发送。
- 首次成功返回 `202`，响应包含消息 `id`、`seq` 等信息。同一 Key 下重复幂等键返回 `200` 和 `duplicate: true`，不会重复推送。
- 管理后台「API Key → 接入文档」提供 curl、Python 和 JavaScript 示例。

## Android 客户端

包名为 `com.pushpush.app`，支持 Android 8.0（API 26）及以上。

### 构建 Release APK

环境要求：JDK 21、Android SDK Platform 36。SDK 路径通过 `ANDROID_HOME` 环境变量或 `android/local.properties` 中的 `sdk.dir` 配置。

1. 生成签名证书：

```bash
keytool -genkeypair -v \
  -keystore /path/to/pushpush-release.jks \
  -alias pushpush -keyalg RSA -keysize 2048 -validity 10000
```

> **请妥善备份证书与密码**：后续版本必须使用同一证书签名才能覆盖安装。

2. 在 `android/keystore.properties` 中配置签名信息：

```properties
storeFile=/path/to/pushpush-release.jks
storePassword=你的keystore密码
keyAlias=pushpush
keyPassword=你的key密码
```

3. 编译 APK：

```bash
cd android
./gradlew clean assembleRelease
```

产物位于 `android/app/build/outputs/apk/release/app-release.apk`。

### 配对与设置

1. 安装并打开 App，输入服务器地址（Release 包仅允许 `https://`；子路径部署填写到前缀，如 `https://push.example.com/push`）。
2. 在管理后台「设备管理 → 添加设备」获取二维码或配对码（5 分钟内有效，一次性使用），在 App 中扫码或手动输入配对。
3. 授予通知权限，并建议将 App 加入电池优化白名单。国产 ROM 建议同时开启自启动与后台运行权限。
4. App 内支持消息列表查看、优先级颜色标识与点击链接跳转。

### 后台保活

入口位于主界面右上角「设置」，两个开关可独立组合：

- **通知保活**（默认开启）：通过前台服务维持 WSS 长连接，存活率最高。关闭时立即退出前台并移除常驻通知，保留现有连接不断线。
- **无障碍保活**（默认关闭）：跳转系统无障碍设置开启 PushPush。服务仅用于提升后台进程优先级并挂载 1×1 辅助窗口（`TYPE_ACCESSIBILITY_OVERLAY`），不读取屏幕内容、不模拟手势，不需要悬浮窗权限。

未开启通知保活时，客户端通过 WorkManager 低频巡检与非精确闹钟兜底唤醒服务；若服务暂时无法在线，后台任务会直接执行一次 HTTP 同步与回执上报。解绑设备会自动清理闹钟、后台任务和保活状态。

## 生产部署

### 方式一：Nginx 反向代理（推荐）

Nginx 负责终结公网 HTTPS，Go 服务保持监听本机 `127.0.0.1:8080`。

- 参考配置：`deploy/config/nginx.yml.example` 与 `deploy/nginx/root-path.conf.example`（子路径见 `subpath.conf.example`）。
- Nginx 需开启 WebSocket Upgrade、覆盖传递 `X-Real-IP` 与 `X-Forwarded-For`，并设置 `proxy_read_timeout 65m`。
- 建议配置 `default_server` 对未知 `Host` 返回 `444`。
- 在管理后台「系统设置」中将 `public_url` 设置为正式公网地址（如 `https://push.example.com`），确保配对二维码中的地址正确。未配置 `public_url` 时，二维码地址仅允许从 IP 字面量或 `localhost` 形式的 Host 推导。

### 方式二：独立 SSL

直接由服务端处理 TLS（启用后忽略代理头）：

```yaml
listen: "0.0.0.0:443"
tls_cert: "/opt/pushpush/fullchain.pem"
tls_key: "/opt/pushpush/privkey.pem"
data_dir: "/opt/pushpush/data"
```

证书权限示例：

```bash
sudo chown root:pushpush /opt/pushpush/fullchain.pem /opt/pushpush/privkey.pem
sudo chmod 0644 /opt/pushpush/fullchain.pem
sudo chmod 0640 /opt/pushpush/privkey.pem
```

证书更新后会自动热重载，也可发送 `SIGHUP` 或在管理后台点击「重载证书」，不会断开现有连接。

### systemd 运行

将二进制、配置与服务文件部署到 `/opt/pushpush`：

```bash
sudo useradd -r -s /usr/sbin/nologin pushpush
sudo mkdir -p /opt/pushpush/data
sudo cp server/push-server /opt/pushpush/push-server
sudo cp deploy/config/nginx.yml.example /opt/pushpush/config.yml
sudo cp deploy/systemd/pushpush.service /etc/systemd/system/pushpush.service
sudo chown root:root /opt/pushpush/push-server
sudo chmod 0755 /opt/pushpush/push-server
sudo chown root:pushpush /opt/pushpush/config.yml
sudo chmod 0640 /opt/pushpush/config.yml
sudo chown -R pushpush:pushpush /opt/pushpush/data
sudo systemctl daemon-reload
sudo systemctl enable --now pushpush
```

若自定义 `data_dir`，需同步调整 `deploy/systemd/pushpush.service` 中的 `ReadWritePaths` 与 `WorkingDirectory`。

### 子路径部署

以 `https://push.example.com/push/` 为例，在配置中设置 `base_path: "/push"`，并参考 `deploy/nginx/subpath.conf.example`。两种 `proxy_pass` 写法均支持：

| 写法                                 | 行为                                                              |
| ------------------------------------ | ----------------------------------------------------------------- |
| `proxy_pass http://127.0.0.1:8080;`  | 保留前缀，由服务端剥离（推荐）                                    |
| `proxy_pass http://127.0.0.1:8080/;` | 由 Nginx 剥离前缀，需配置 `base_path` 并传递 `X-Forwarded-Prefix` |

子路径下管理后台为 `/push/admin/`，发送接口为 `/push/v1/send`，健康检查为 `/push/healthz`。

## 运维管理

### 重置管理员密码

忘记密码时可执行：

```bash
./push-server reset-admin -config /path/to/config.yml
```

命令会输出一个新的随机密码并清除 TOTP 设置。执行后重启服务以使旧会话失效。

## 安全设计

- **凭证隔离**：推送 API Key（`sk_live_...`）与设备 Token（`dt_...`）权限分离，数据库仅存储 SHA-256 哈希与前缀索引。
- **管理端加固**：密码使用 Argon2id 哈希并限制并发与失败重试；会话 Cookie 使用 `__Host-` 前缀、`HttpOnly`、`SameSite=Strict`；修改密码后注销其它会话。
- **两步验证（TOTP）**：兼容 RFC 6238 标准 HMAC-SHA-1（6 位、30 秒周期），绑定需验证当前密码，启用与登录时间步原子消费、防止重放。
- **请求防护**：CSRF Token 与 Origin/Referer/Sec-Fetch-Site 校验，严格 `Content-Type` 校验，HSTS 与严格 CSP，前端不使用 `v-html`。
- **限流与审计**：按 Key 限流与每日配额、IP 白名单、登录与配对失败限流，完整操作审计日志。

## 开发与目录结构

### 运行测试

```bash
cd server
go test -race ./...
```

### 前端开发

```bash
cd web
npm install
npm run build   # 输出至 server/web/dist
```

前端产物变化后需重新执行 `go build -o push-server ./cmd/push-server` 以重新嵌入二进制。本地开发代理配置见 `web/vite.config.js`。

### 项目结构

```text
pushpush/
├── server/                     # Go 服务端
│   ├── cmd/push-server/        # 程序入口
│   ├── internal/
│   │   ├── app/                # HTTP 路由、WS Hub、鉴权与业务逻辑
│   │   ├── config/             # YAML 配置加载与校验
│   │   ├── store/              # SQLite 存储与审计
│   │   ├── security/           # 哈希、TOTP、限流与 IP 处理
│   │   ├── stats/              # 回执统计与批量落盘
│   │   ├── cert/               # TLS 证书热重载
│   │   └── model/              # 共享数据模型
│   ├── web/                    # go:embed 内嵌入口
│   └── go.mod
├── web/                        # 管理后台源码（Vue 3 + Vite）
├── android/                    # Android 客户端源码
└── deploy/
    ├── config/                 # 服务端配置示例
    ├── nginx/                  # Nginx 配置示例
    └── systemd/                # systemd 服务文件
```
