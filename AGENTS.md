# AGENTS.md

面向在本仓库工作的 AI 编程助手与开发者，约定架构原则、状态不变量、工程取舍及底层库交互红线。使用者与运维说明见 [README.md](README.md)。

## 1. 核心目标与边界

- **唯一核心目标**：在程序正常运行期间，**最大化邮件投递成功率**（少被拒收、少连坐失败、故障自动自愈）。
- **明确边界**：
  - **纯内存队列**：不引入磁盘持久化、SQLite 或外部 MQ，进程崩溃/强制杀死/退出超时丢失队列属可接受边界，禁止为极端边缘场景引入重型状态机。
  - **克制复杂度与依赖**：仅保留 `github.com/wneessen/go-mail` 与 Go 标准库，不随意引入新第三方依赖。
  - **向后兼容**：保持既有 `config.json` 字段、HTTP 接口路径及 `-check`/`-config`/`-version` CLI 行为兼容。

## 2. 模块职责

- `main.go`：全局运行参数常量、CLI 入口（`-config`、`-check`、`-version`）及信号监听。
- `config.go`：JSON 严格解码（`DisallowUnknownFields`）、解码后环境变量展开（`$VAR` / `${VAR}`）、`SMTPConfig` 归一化（默认用户名、TLS 模式推导、合法 FQDN `HELO`、节点级限速）、收件组去重校验与 `Message-ID` 域名提取。
- `queue.go`：有界内存队列（`ready` + `waiting` + `in_flight` 统一计入 `pending <= capacity`），支持满队列短时背压等待（`space` 信号通道 + `closedCh` 唤醒）。
- `http.go`：HTTP 路由（`POST /`、`/healthz`、`/readyz`、`/status`）、表单与严格 JSON 解析、`subject`/`content` UTF-8 修复与头字段安全清洗截断。
- `service.go`：worker 池生命周期、panic 恢复、指数退避 + ±20% 抖动重试调度、按服务器独立的 `limiter` 及 30 秒优雅退出排空。
- `smtp.go`：三态原子熔断器 `breaker`、主备惰性选序 `mailer`、基于 `go-mail` 的长连接复用与底层 socket 直关、50 人分批/部分收件人隔离投递、复用连接透明重连及 `-check` 诊断。

## 3. 关键并发与状态不变量

1. **队列容量覆盖全生命周期**：`queue.pending` 涵盖排队中（`ready`）、发送中（`in_flight`）与退避等待中（`waiting`）的所有未完成任务；`ready` 缓冲区大小等于 `capacity`，因此持 `queue.mu` 写入 `ready` 永不阻塞。
2. **任务可变状态单协程独占**：`task.Attempts` 与 `task.Pending` 仅在 worker 从 `queue.ready` 取出任务到再次交回 `retryAfter` 或 `done` 期间由该 worker 串行读写，严禁跨 goroutine 共享修改同一 `*task`。
3. **`breaker` 惰性单飞探测**：
   - `mailer.send` 仅在真正准备调用某台服务器前才调用 `allowSender`；禁止预先同时对主、备调用 `allow()`，否则主节点健康时会误占备用节点的 `probing` 槽。
   - 获得 `probe=true` 权但因本地渲染失败或父 `ctx` 取消未产生有效网络结果时，必须通过 `defer` 中的 `cancelProbe()` 归还探测槽。
   - 本地错误（如空收件人、`renderMessage` 失败）或父 `ctx` 取消不得调用 `recordSuccess()` / `recordFailure()`。
4. **分批事务级超时与限流**：
   - 单个大收件组按 `MaxRecipientsPerTx`（50）分批发送；**每一批**独立经过 `s.shared.limiter.wait(ctx)` 并拥有独立的 `s.timeout` 上下文预算（`batchCtx`），避免多批共享单个超时导致后批误超时熔断或突破上游速率限制。
   - 一批内 `DATA` 成功返回 `250` 后立即更新 `t.Pending`，确保后续切备或重试绝不向已送达收件人重复发信。

## 4. 已确立的工程取舍（修改前需谨慎评估）

1. **`RCPT TO` 拒绝与服务器熔断隔离**：部分收件人成功时不触发服务器熔断；仅当整批全部收件人被拒且呈 `4xx` 临时错误或配额/频控特征（`5.4.5`、`4.4.5`、`.7.`、`quota`/`rate`/`limit`/`exceeded`）时标记 `serverFault` 触发 60 秒熔断；普通 `550 5.1.1 no such user` 不熔断服务器。
2. **`5xx` 错误同样跑满重试**：国内企业邮常把临时频控/灰名单以 `550`/`554` 返回，因此不区分 `4xx`/`5xx`，统一按指数退避跑满 `max_retries`（默认 5 次）。
3. **部分送达指标语义**：同组仅部分地址送达、其余最终失败时，计入 `failed`（日志输出 `delivered` 与 `undelivered` 数量）；各批次与补投的邮件头 `To:` 保持原始全组名单以维持 `Message-ID` 一致性。
4. **指数退避与 30s 退出边界**：重试退避采用 `5s` 基准指数倍增（封顶 `5m`）+ ±20% 抖动，与限流间隔彻底解耦；`SIGTERM` 进入 `drain` 后不提前唤醒长期退避任务，超过 `ShutdownTimeout`（30s）未完成计入 `discarded`。
5. **内网机会式认证放宽**：`tls_mode == "none"` 或 `tls_mode == "opportunistic"` 且 `server` 为回环/私网字面量 IP（`ip.IsLoopback() || ip.IsPrivate()`）时启用 `PLAIN-NOENC`/`LOGIN-NOENC`（若对端支持 `STARTTLS` 仍会先加密再认证）；公网域名/公网 IP 在 `opportunistic` 无 TLS 时拒绝明文发密码。
6. **HTTP 入口宽严边界**：允许空 `content`，`subject` 自动修复 UTF-8 并折叠换行/制表符且按 UTF-8 边界截断至 1024 字节；但 `application/json` 强制开启 `DisallowUnknownFields()`，防止调用方拼错字段名（如把 `content` 写成 `body`）静默发出空正文邮件。
7. **短时背压等待**：队列满时 HTTP 请求最多阻塞等待 `EnqueueWaitTimeout`（2s）空位释放后再返回 `503`。
8. **节点级独立限流**：主、备各自持有独立 `limiter`，支持在 `SMTPConfig` 中配置节点级 `rate_limit_interval` 覆盖顶层默认值。

## 5. `wneessen/go-mail` 与 `crypto/tls` 底层交互红线

1. **必须直接关闭底层 `raw net.Conn` 打断阻塞 I/O**：
   - `go-mail` 的 `DialToSMTPClientWithContext` 仅将 `ctx` 用于拨号且不绑定后续握手，且 `STARTTLS` 会将 `gomailsmtp.Client` 内部连接替换为 `*tls.Conn`。
   - Go 标准库 `(*tls.Conn).Close()` 在协程阻塞于 `Read`（`activeCall == 0`）时会尝试发送 TLS `close_notify` 警报；对端网络黑洞时该写入会阻塞取消流程。因此 `smtpSender` 必须保留原始 `raw net.Conn`，`interruptOnCancel` 与 `close()` 必须直接执行 `raw.SetDeadline(time.Now())` + `raw.Close()`。
2. **禁止在自定义 `WithDialContextFunc` + `WithSSL` 下使用 `SMTPAuthAutoDiscover`**：
   - `go-mail` 在用户传入自定义 `WithDialContextFunc` 时不会自动将内部 `isEncrypted` 设为 `true`，导致 `SMTPAuthAutoDiscover` 误把加密连接当作明文而剔除 `PLAIN`/`LOGIN`。本服务通过 `WithOpportunisticSMTPAuth` 显式列出认证序列，并在隐式 TLS 时返回已握手成功的 `*tls.Conn`（使 `gomailsmtp.Client.tls = true`）。
3. **零 `NOOP` 复用与首包 `MAIL FROM` 探测**：
   - 复用连接跳过独立 `NOOP` 往返（节省 RTT 并规避 Exchange Tarpit），改为在首条 `MAIL FROM` 上设置 `probeTimeout(s.timeout)`。
   - 若复用连接在 `DATA` 提交前遇到网络/超时或可恢复响应码（`MAIL FROM` 的 `<500` / `503` / `530`，`RCPT TO` / `DATA` 的 `421`），立即关闭旧连接并在同一服务器透明重建连接重发一次。
4. **一次性 `gomail.Msg` 渲染与 `DATA 250` 语义**：
   - `gomail.Msg.SetBodyString` 内部使用单次消费的缓冲，不能多次调用 `msg.WriteTo`；必须在 `renderMessage` 中一次性渲染为 `[]byte` 供分批/重试复用。
   - `conn.Data()` 写入并 `w.Close()` 返回 `nil` 即代表服务器已给出 `250` 确认，之后的 `conn.Reset()` 失败仅记录告警并关闭连接，严禁视为发送失败或重投。

## 6. 开发与验证规范

- 修改后需全部通过以下检查（因测试启动真实 `127.0.0.1` 监听端口，沙箱外执行 `go test`）：
  ```bash
  gofmt -l .
  go vet ./...
  golangci-lint run
  go build -trimpath -o /tmp/gomail-api . && rm -f /tmp/gomail-api
  go test -race -count=1 -timeout 120s ./...
  ```
- 测试中涉及超时的时序断言应优先使用标准库 `testing/synctest` 与 `net.Pipe()`，避免真实 `time.Sleep` 引入脆弱慢测试。
