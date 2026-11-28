# gomail-api

轻量级高可用 Go SMTP 邮件中继 API：有界内存队列、并发工作池、主备故障自动切换与半开熔断、收件人隔离分批投递、指数退避重试。

面向内网部署，由上游网关负责鉴权与访问控制；本服务接收告警/通知请求并通过 SMTP 可靠送达。

## 快速开始

准备配置文件 `config.json`（参考 [`config-example.json`](config-example.json)）与环境变量文件 `.env`：

```json
{
  "http_port": 8080,
  "primary_smtp": {
    "server": "smtp.example.com",
    "port": 465,
    "username": "alert@yourdomain.com",
    "email": "alert@yourdomain.com",
    "password": "${SMTP_PASSWORD}",
    "tls_mode": "ssl",
    "skip_verify": false
  },
  "backup_smtp": {
    "server": "smtp.backup.com",
    "port": 587,
    "username": "apikey",
    "email": "alert@yourdomain.com",
    "password": "${BACKUP_SMTP_PASSWORD}",
    "tls_mode": "starttls",
    "rate_limit_interval": 2
  },
  "recipient_groups": {
    "it": ["admin@yourdomain.com", "运维值班 <oncall@yourdomain.com>"]
  },
  "rate_limit_interval": 1,
  "max_retries": 5,
  "send_timeout": 10,
  "queue_capacity": 1000,
  "worker_count": 4
}
```

启动容器并测试发送：

```bash
docker run -d --name gomail-api --restart unless-stopped \
  --stop-timeout 40 \
  -p 127.0.0.1:8080:8080 \
  --env-file .env \
  -v "$PWD/config.json:/app/config.json:ro" \
  qvgz/gomail-api

# 表单方式发送
curl --data-urlencode 'target_group=it' \
  --data-urlencode 'subject=服务告警' \
  --data-urlencode 'content=测试内容' \
  http://127.0.0.1:8080/

# JSON 方式发送
curl -H 'Content-Type: application/json' \
  -d '{"target_group":"it","subject":"服务告警","content":"测试内容"}' \
  http://127.0.0.1:8080/
```

上线前可使用 `-check` 直接通过主、备服务器各发一封测试邮件排查连通性与认证问题：

```bash
docker run --rm --env-file .env \
  -v "$PWD/config.json:/app/config.json:ro" \
  qvgz/gomail-api -check it
```

## 配置说明

### 顶层参数

| 参数 | 默认值 | 范围与说明 |
| --- | --- | --- |
| `http_port` | `8080` | `1–65535`，HTTP 监听端口 |
| `primary_smtp` | 必填 | 主 SMTP 服务器配置 |
| `backup_smtp` | `null` | 可选备用 SMTP 服务器配置 |
| `recipient_groups` | 必填 | 收件组映射，组内重复邮箱自动去重 |
| `queue_capacity` | `1000` | `1–100000`，排队、发送中、等待重试的任务总数上限 |
| `worker_count` | `4` | `1–64`，并发发送协程数（主、备各自维持连接） |
| `rate_limit_interval` | `1` | `0–86400` 秒（支持小数，如 `0.2`），单台 SMTP 两次投递的最小间隔；`0` 不限速 |
| `max_retries` | `5` | `0–20`，首次失败后的最大重试次数；`0` 不重试 |
| `send_timeout` | `10` | `1–300` 秒，单台 SMTP 单批次投递超时（含拨号、握手、认证与发送） |

### SMTP 服务器字段（`primary_smtp` / `backup_smtp`）

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `server` | 是 | SMTP 服务器域名或 IP（不含端口） |
| `port` | 是 | SMTP 端口（`1–65535`） |
| `email` | 是 | 发件人地址，支持 `显示名 <user@domain>` 格式 |
| `password` | 否 | SMTP 密码（无密码则跳过认证） |
| `username` | 否 | 认证用户名，缺省时使用 `email` 中的邮箱地址（适配 AWS SES、SendGrid、AD 账号） |
| `tls_mode` | 否 | `ssl`（隐式 TLS）、`starttls`（强制 STARTTLS）、`opportunistic`（机会式）、`none`（明文）；缺省按端口推导（`465→ssl`，`587→starttls`，其余→`opportunistic`） |
| `helo` | 否 | `EHLO`/`HELO` 主机名；缺省自动取合法系统 FQDN 或发件邮箱域名 |
| `rate_limit_interval` | 否 | 覆盖顶层限速，为当前服务器单独设置发送间隔（`0–86400` 秒，支持小数） |
| `skip_verify` | 否 | 是否跳过 TLS 证书校验（仅建议自签名内网服务开启） |

### 配置规则

- 数值字段缺省使用默认值，显式写 `0` 按字面生效；配置只接受单个 JSON 对象，未知字段、非法邮箱或越界参数在启动时拒绝。
- 字符串中的 `$VAR`、`${VAR}` 在 JSON 解码后展开，未定义环境变量会报错退出；密码含字面 `$` 时建议通过环境变量传入。
- 修改配置需重启服务生效。
- 认证自动按服务器能力协商 `SCRAM-SHA-256`、`SCRAM-SHA-1`、`PLAIN`、`LOGIN`、`CRAM-MD5`；`tls_mode: "none"` 或 `opportunistic` 且 `server` 为本机/私网 IP 时允许在无 TLS 下回退明文认证，公网地址禁止无 TLS 明文发密码。

## HTTP 接口

- **`POST /`**
  - 支持 `application/x-www-form-urlencoded`、`multipart/form-data` 与 `application/json`。
  - 字段：`target_group`（必填）、`subject`（必填）、`content`（可选，允许空正文）。JSON 请求拒绝未知字段，避免拼错字段名静默丢失正文。
  - 响应：成功返回 `200 queued`，响应头 `X-Message-ID` 可用于日志追踪；组不存在返回 `404`；请求体超限（>512 KiB）、格式错误或参数非法返回 `400`；队列满时最多等待 `2` 秒空位，仍满或服务正在退出返回 `503`；客户端主动取消/超时返回 `408`。
  - 容错处理：`subject` 与 `content` 会自动修复非法 UTF-8，`subject` 中的换行与制表符会折叠为空格并按 UTF-8 字符边界截断至 1024 字节。
- **`GET /healthz`**：进程存活检查，始终返回 `200 ok`。
- **`GET /readyz`**：就绪检查；服务正常返回 `200 ok`，进入退出流程返回 `503`。
- **`GET /status`**：返回运行状态、队列实时计数（`pending`、`ready`、`retry_waiting`、`in_flight`、`capacity`）及累计指标（`accepted`、`sent`、`failed`、`retries`、`discarded`）。

## 投递机制与可靠性说明

- **收件人隔离与分批**：单次 SMTP 事务最多投递 `50` 个收件人。若同组内仅部分地址被拒（如个别用户不存在），会先完成其余有效地址的发送，仅将未送达地址交由备用服务器或后续重试，避免一损俱损或重复群发。
- **主备切换与熔断**：主、备服务器各自独立限流与冷却。服务器连接故障或全员频控/配额受限会触发 `60` 秒冷却切备，冷却到期仅放行单个探测请求验证恢复；纯单个收件人不存在（`550 5.1.1`）不触发服务器熔断。
- **长连接复用与重连**：连接空闲超过 `60` 秒自动关闭；复用失效连接遇断连或 `421`/`451`/`503`/`530` 时自动在同一服务器重建连接重发一次。
- **指数退避重试**：默认失败后按 `5s → 10s → 20s → 40s → 80s`（封顶 `5` 分钟，叠加 ±20% 随机抖动）最多重试 `5` 次，仍未全部送达记为 `failed`（日志包含 `delivered` 与 `undelivered` 计数）。
- **优雅退出**：收到 `SIGTERM`/`SIGINT` 后立即拒绝新请求并在 `30` 秒内排空队列；超时未发完的任务计入 `discarded` 并以非零退出码退出（容器 `--stop-timeout` 建议设大于 30 秒）。
- **内存边界**：队列位于内存中，进程崩溃、`SIGKILL` 或退出超时会丢失未完成任务。

## 命令行参数

```text
gomail-api
  -check GROUP    通过主、备 SMTP（若配置）分别向收件组 GROUP 实发一封测试邮件，输出完整 SMTP 日志
  -config PATH    指定配置文件路径（默认 config.json）
  -version        输出版本信息
```
