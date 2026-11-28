package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/mail"
	"net/textproto"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	gomail "github.com/wneessen/go-mail"
	gomaillog "github.com/wneessen/go-mail/log"
	gomailsmtp "github.com/wneessen/go-mail/smtp"
)

// breaker 为单个 SMTP 服务器提供三态原子熔断：冷却到期后仅放行 1 个 worker 进行半开探测，
// 防止主/备冷却同时结束时产生探测惊群。
type breaker struct {
	until   atomic.Int64
	probing atomic.Bool
}

func (b *breaker) allow() (allowed bool, probe bool) {
	until := b.until.Load()
	if until == 0 {
		return true, false
	}
	if time.Now().UnixNano() < until {
		return false, false
	}
	if b.probing.CompareAndSwap(false, true) {
		return true, true
	}
	return false, false
}

func (b *breaker) recordSuccess() {
	b.until.Store(0)
	b.probing.Store(false)
}

func (b *breaker) recordFailure() {
	b.until.Store(time.Now().Add(ServerCooldown).UnixNano())
	b.probing.Store(false)
}

func (b *breaker) cancelProbe() {
	b.probing.Store(false)
}

func (b *breaker) inCooldown() bool {
	return time.Now().UnixNano() < b.until.Load() || b.probing.Load()
}

func (b *breaker) untilNano() int64 {
	return b.until.Load()
}

type serverShared struct {
	breaker breaker
	limiter limiter
}

func newServerShared(interval time.Duration) *serverShared {
	return &serverShared{limiter: limiter{interval: interval}}
}

// mailer 属于单个 worker，不并发使用；shared 状态在 worker 间共享。
type mailer struct {
	primary *smtpSender
	backup  *smtpSender
	logger  *slog.Logger
}

func newMailer(cfg *settings, primaryShared, backupShared *serverShared, logger *slog.Logger) (*mailer, error) {
	primary, err := newSMTPSender("primary", cfg.primary)
	if err != nil {
		return nil, fmt.Errorf("primary smtp: %w", err)
	}
	primary.logger, primary.timeout, primary.shared = logger, cfg.sendTimeout, primaryShared
	m := &mailer{primary: primary, logger: logger}
	if cfg.backup != nil {
		if m.backup, err = newSMTPSender("backup", *cfg.backup); err != nil {
			return nil, fmt.Errorf("backup smtp: %w", err)
		}
		m.backup.logger, m.backup.timeout, m.backup.shared = logger, cfg.sendTimeout, backupShared
	}
	return m, nil
}

func allowSender(s *smtpSender) (allowed, probe bool) {
	if s.shared == nil {
		return true, false
	}
	return s.shared.breaker.allow()
}

// send 按熔断状态惰性选序并依次尝试候选 SMTP 服务器，避免提前锁死未用到节点的半开探测槽。
func (m *mailer) send(ctx context.Context, t *task) error {
	if len(t.Pending) == 0 && len(t.Recipients) > 0 {
		t.Pending = slices.Clone(t.Recipients)
	}
	if len(t.Pending) == 0 {
		return errors.New("message has no recipients")
	}

	var errs []error
	trySender := func(s *smtpSender, probe, hasNext bool) bool {
		settled := false
		defer func() {
			if probe && !settled && s.shared != nil {
				s.shared.breaker.cancelProbe()
			}
		}()

		attempted, serverFault, err := s.send(ctx, t)
		if err == nil {
			if attempted && s.shared != nil {
				s.shared.breaker.recordSuccess()
			}
			settled = true
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		if attempted && s.shared != nil {
			if serverFault {
				s.shared.breaker.recordFailure()
			} else {
				s.shared.breaker.recordSuccess()
			}
			settled = true
		}
		errs = append(errs, fmt.Errorf("%s: %w", s.name, err))
		if hasNext && len(t.Pending) > 0 {
			m.logger.Warn("smtp failed, trying next server", "message_id", t.ID,
				"server", s.name, "undelivered", len(t.Pending), "error", err)
		}
		return false
	}

	if m.backup == nil {
		_, probe := allowSender(m.primary)
		if trySender(m.primary, probe, false) {
			return nil
		}
	} else {
		pAllow, pProbe := allowSender(m.primary)
		if pAllow {
			if trySender(m.primary, pProbe, true) {
				return nil
			}
			if ctx.Err() == nil && len(t.Pending) > 0 {
				_, bProbe := allowSender(m.backup)
				if trySender(m.backup, bProbe, false) {
					return nil
				}
			}
		} else {
			bAllow, bProbe := allowSender(m.backup)
			if bAllow {
				if trySender(m.backup, bProbe, true) {
					return nil
				}
				if ctx.Err() == nil && len(t.Pending) > 0 {
					if trySender(m.primary, false, false) {
						return nil
					}
				}
			} else {
				first, second := m.primary, m.backup
				if m.primary.shared != nil && m.backup.shared != nil &&
					m.backup.shared.breaker.untilNano() < m.primary.shared.breaker.untilNano() {
					first, second = m.backup, m.primary
				}
				if trySender(first, false, true) {
					return nil
				}
				if ctx.Err() == nil && len(t.Pending) > 0 {
					if trySender(second, false, false) {
						return nil
					}
				}
			}
		}
	}

	joined := errors.Join(errs...)
	if cerr := ctx.Err(); cerr != nil && !errors.Is(joined, cerr) {
		errs = append(errs, cerr)
		joined = errors.Join(errs...)
	}
	return joined
}

func (m *mailer) closeConns() {
	m.primary.close()
	if m.backup != nil {
		m.backup.close()
	}
}

// smtpSender 维护到单个 SMTP 服务器的一条可复用连接。
type smtpSender struct {
	name    string
	config  SMTPConfig
	timeout time.Duration // 单个批次投递上限
	shared  *serverShared
	client  *gomail.Client
	conn    *gomailsmtp.Client
	raw     net.Conn
	dial    gomail.DialContextFunc
	logger  *slog.Logger
	opts    []gomail.Option // 附加的 go-mail 选项，如 -check 的协议日志
}

func newSMTPSender(name string, sc SMTPConfig) (*smtpSender, error) {
	client, err := newSMTPClient(sc, DefaultSendTimeout, nil)
	if err != nil {
		return nil, err
	}
	return &smtpSender{
		name:    name,
		config:  sc,
		timeout: DefaultSendTimeout,
		client:  client,
		dial:    (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext,
		logger:  slog.New(slog.DiscardHandler),
	}, nil
}

func probeTimeout(sendTimeout time.Duration) time.Duration {
	d := sendTimeout / 2
	if d > SMTPProbeTimeout {
		d = SMTPProbeTimeout
	}
	if d < 500*time.Millisecond {
		d = sendTimeout
	}
	if d <= 0 {
		return SMTPProbeTimeout
	}
	return d
}

func (s *smtpSender) useImplicitTLS() bool {
	if s.config.TLSMode != "" {
		return s.config.TLSMode == tlsModeSSL
	}
	return s.config.Port == 465
}

func smtpTLSConfig(sc SMTPConfig) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: sc.SkipVerify, ServerName: sc.Server}
}

func allowUnencryptedAuth(sc SMTPConfig, mode string) bool {
	if mode == tlsModeNone {
		return true
	}
	if mode == tlsModeOpportunistic {
		if ip := net.ParseIP(sc.Server); ip != nil {
			return ip.IsLoopback() || ip.IsPrivate()
		}
	}
	return false
}

func newSMTPClient(sc SMTPConfig, timeout time.Duration, dial gomail.DialContextFunc, extra ...gomail.Option) (*gomail.Client, error) {
	opts := []gomail.Option{
		gomail.WithPort(sc.Port),
		gomail.WithTimeout(timeout),
		gomail.WithTLSConfig(smtpTLSConfig(sc)),
		gomail.WithoutNoop(),
	}
	if sc.HELO != "" {
		opts = append(opts, gomail.WithHELO(sc.HELO))
	}
	if dial != nil {
		opts = append(opts, gomail.WithDialContextFunc(dial))
	}
	mode := sc.TLSMode
	if mode == "" {
		switch sc.Port {
		case 465:
			mode = tlsModeSSL
		case 587:
			mode = tlsModeSTARTTLS
		default:
			mode = tlsModeOpportunistic
		}
	}
	switch mode {
	case tlsModeSSL:
		opts = append(opts, gomail.WithSSL())
	case tlsModeSTARTTLS:
		opts = append(opts, gomail.WithTLSPolicy(gomail.TLSMandatory))
	case tlsModeNone:
		opts = append(opts, gomail.WithTLSPolicy(gomail.NoTLS))
	default:
		opts = append(opts, gomail.WithTLSPolicy(gomail.TLSOpportunistic))
	}

	if sc.Password != "" {
		username := strings.TrimSpace(sc.Username)
		if username == "" {
			addr, err := mail.ParseAddress(sc.Email)
			if err != nil {
				return nil, err
			}
			username = addr.Address
		}
		mechs := []gomail.SMTPAuthType{
			gomail.SMTPAuthSCRAMSHA256,
			gomail.SMTPAuthSCRAMSHA1,
			gomail.SMTPAuthPlain,
			gomail.SMTPAuthLogin,
			gomail.SMTPAuthCramMD5,
		}
		if allowUnencryptedAuth(sc, mode) {
			mechs = []gomail.SMTPAuthType{
				gomail.SMTPAuthSCRAMSHA256,
				gomail.SMTPAuthSCRAMSHA1,
				gomail.SMTPAuthPlainNoEnc,
				gomail.SMTPAuthLoginNoEnc,
				gomail.SMTPAuthCramMD5,
			}
		}
		opts = append(opts,
			gomail.WithOpportunisticSMTPAuth(mechs...),
			gomail.WithUsername(username),
			gomail.WithPassword(sc.Password),
		)
	}
	return gomail.NewClient(sc.Server, append(opts, extra...)...)
}

// send 将 t.Pending 分批投递到当前服务器，每批独立限流并享有独立 s.timeout 预算，
// 成功送达的地址从 t.Pending 中移除。
func (s *smtpSender) send(ctx context.Context, t *task) (attempted bool, serverFault bool, err error) {
	if len(t.Pending) == 0 && len(t.Recipients) > 0 {
		t.Pending = slices.Clone(t.Recipients)
	}
	fromEnv, payload, err := renderMessage(s.config.Email, t)
	if err != nil {
		return false, false, err
	}

	pending := t.Pending
	var remaining []*mail.Address
	var errs []error
	for start := 0; start < len(pending); start += MaxRecipientsPerTx {
		if ctx.Err() != nil {
			remaining = append(remaining, pending[start:]...)
			break
		}
		if s.shared != nil {
			if err := s.shared.limiter.wait(ctx); err != nil {
				remaining = append(remaining, pending[start:]...)
				break
			}
		}

		end := min(start+MaxRecipientsPerTx, len(pending))
		batch := pending[start:end]

		attempted = true
		batchCtx, cancel := context.WithTimeout(ctx, s.timeout)
		undelivered, batchFault, batchErr := s.sendBatchWithReconnect(batchCtx, fromEnv, batch, payload)
		cancel()

		if len(undelivered) > 0 {
			remaining = append(remaining, undelivered...)
		}
		if batchErr != nil {
			errs = append(errs, batchErr)
			if batchFault {
				serverFault = true
				if end < len(pending) {
					remaining = append(remaining, pending[end:]...)
				}
				break
			}
		}
	}
	t.Pending = remaining

	joined := errors.Join(errs...)
	if cerr := ctx.Err(); cerr != nil && len(remaining) > 0 {
		if errors.Is(cerr, context.Canceled) {
			serverFault = false
		}
		if !errors.Is(joined, cerr) {
			errs = append(errs, cerr)
			joined = errors.Join(errs...)
		}
	}
	return attempted, serverFault, joined
}

func (s *smtpSender) sendBatchWithReconnect(ctx context.Context, fromEnv string, batch []*mail.Address, payload []byte) ([]*mail.Address, bool, error) {
	conn, reused, err := s.ensureConn(ctx)
	if err != nil {
		return batch, true, err
	}
	undelivered, deliveredAny, batchFault, reconnectable, err := s.sendBatch(ctx, conn, reused, fromEnv, batch, payload)
	if err == nil {
		return undelivered, false, nil
	}
	if reused && !deliveredAny && reconnectable && ctx.Err() == nil {
		s.close()
		conn, _, err2 := s.ensureConn(ctx)
		if err2 != nil {
			return batch, true, err2
		}
		undelivered, _, batchFault, _, err = s.sendBatch(ctx, conn, false, fromEnv, batch, payload)
		if err == nil {
			return undelivered, false, nil
		}
	}
	return undelivered, batchFault, err
}

func (s *smtpSender) sendBatch(ctx context.Context, conn *gomailsmtp.Client, reusedFirstCmd bool, fromEnv string, batch []*mail.Address, payload []byte) (undelivered []*mail.Address, deliveredAny bool, batchFault bool, reconnectable bool, err error) {
	stop := interruptOnCancel(ctx, s.raw)
	defer stop()

	fullDeadline := s.effectiveDeadline(ctx, s.timeout)
	if reusedFirstCmd {
		probeDL := s.effectiveDeadline(ctx, probeTimeout(s.timeout))
		if err := s.raw.SetDeadline(probeDL); err != nil {
			s.close()
			return batch, false, true, true, fmt.Errorf("send: %w", withCtxErr(ctx, err))
		}
	} else {
		if err := s.raw.SetDeadline(fullDeadline); err != nil {
			s.close()
			return batch, false, true, true, fmt.Errorf("send: %w", withCtxErr(ctx, err))
		}
	}

	if err := conn.Mail(fromEnv); err != nil {
		s.close()
		return batch, false, true, isMailFromReconnectable(err), fmt.Errorf("send: mail from: %w", withCtxErr(ctx, err))
	}
	if reusedFirstCmd {
		if err := s.raw.SetDeadline(fullDeadline); err != nil {
			s.close()
			return batch, false, true, true, fmt.Errorf("send: %w", withCtxErr(ctx, err))
		}
	}

	var accepted []*mail.Address
	var rejected []*mail.Address
	var rcptErrs []error
	for _, addr := range batch {
		if err := conn.Rcpt(envelopeAddr(addr)); err != nil {
			if ctx.Err() != nil {
				s.close()
				return batch, false, true, false, fmt.Errorf("send: %w", withCtxErr(ctx, err))
			}
			var tpErr *textproto.Error
			if !errors.As(err, &tpErr) || tpErr.Code == 421 {
				s.close()
				return batch, false, true, true, fmt.Errorf("send: rcpt to %s: %w", addr.Address, withCtxErr(ctx, err))
			}
			rejected = append(rejected, addr)
			rcptErrs = append(rcptErrs, fmt.Errorf("rcpt to %s: %w", addr.Address, err))
			continue
		}
		accepted = append(accepted, addr)
	}

	if len(accepted) == 0 {
		if rerr := conn.Reset(); rerr != nil {
			s.close()
		}
		return rejected, false, isServerThrottleOrQuota(rcptErrs), false, errors.Join(rcptErrs...)
	}

	w, err := conn.Data()
	if err != nil {
		s.close()
		var tpErr *textproto.Error
		reconnect := !errors.As(err, &tpErr) || tpErr.Code == 421
		return batch, false, true, reconnect, fmt.Errorf("send: data: %w", withCtxErr(ctx, err))
	}
	if _, err := w.Write(payload); err != nil {
		s.close()
		return batch, false, true, false, fmt.Errorf("send: write data: %w", withCtxErr(ctx, err))
	}
	if err := w.Close(); err != nil {
		s.close()
		return batch, false, true, false, fmt.Errorf("send: close data: %w", withCtxErr(ctx, err))
	}

	// DATA 已获 250 确认，之后的 RSET 失败不应导致重复投递或标记此批失败。
	if rerr := conn.Reset(); rerr != nil {
		s.logger.Warn("message accepted, smtp cleanup failed", "error", rerr)
		s.close()
	}
	return rejected, true, false, false, errors.Join(rcptErrs...)
}

func isMailFromReconnectable(err error) bool {
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) {
		return tpErr.Code < 500 || tpErr.Code == 503 || tpErr.Code == 530
	}
	return true
}

func isServerThrottleOrQuota(errs []error) bool {
	if len(errs) == 0 {
		return false
	}
	all4xx := true
	for _, err := range errs {
		var tpErr *textproto.Error
		if !errors.As(err, &tpErr) || tpErr.Code < 400 || tpErr.Code >= 500 {
			all4xx = false
		}
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "5.4.5") ||
			strings.Contains(msg, "4.4.5") ||
			strings.Contains(msg, ".7.") ||
			strings.Contains(msg, "quota") ||
			strings.Contains(msg, "rate") ||
			strings.Contains(msg, "limit") ||
			strings.Contains(msg, "exceeded") {
			return true
		}
	}
	return all4xx
}

func (s *smtpSender) effectiveDeadline(ctx context.Context, budget time.Duration) time.Time {
	deadline := time.Now().Add(budget)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		return d
	}
	return deadline
}

func (s *smtpSender) ensureConn(ctx context.Context) (conn *gomailsmtp.Client, reused bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if s.conn != nil && s.conn.HasConnection() && s.raw != nil {
		return s.conn, true, nil
	}
	s.close()

	// 库的 Context 仅用于拨号，握手/认证失败也不总是关闭底层连接。
	// 拨号后立即保存 raw net.Conn、设置 deadline，并将完整握手绑定到调用方 Context。
	var raw net.Conn
	stop := func() {}
	client, err := newSMTPClient(s.config, s.timeout, func(dialCtx context.Context, network, _ string) (net.Conn, error) {
		address := net.JoinHostPort(s.config.Server, fmt.Sprint(s.config.Port))
		conn, err := s.dial(dialCtx, network, address)
		if err != nil {
			return nil, err
		}
		raw = conn
		stop = interruptOnCancel(ctx, conn)
		deadline := time.Now().Add(s.timeout)
		if d, ok := dialCtx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, err
		}
		if s.useImplicitTLS() {
			tlsConn := tls.Client(conn, smtpTLSConfig(s.config))
			if err := tlsConn.HandshakeContext(dialCtx); err != nil {
				return nil, err
			}
			return tlsConn, nil
		}
		return conn, nil
	}, s.opts...)
	if err != nil {
		return nil, false, err
	}
	smtpConn, err := client.DialToSMTPClientWithContext(ctx)
	stop()
	if err == nil && ctx.Err() != nil {
		if raw != nil {
			_ = raw.Close()
		}
		_ = smtpConn.Close()
		err = ctx.Err()
	}
	if err != nil {
		if raw != nil {
			_ = raw.Close()
		}
		return nil, false, fmt.Errorf("connect: %w", withCtxErr(ctx, err))
	}
	s.client, s.conn, s.raw = client, smtpConn, raw
	return smtpConn, false, nil
}

// withCtxErr 在 ctx 已结束时返回可被 errors.Is 识别的取消/超时错误，同时保留底层错误便于排查。
func withCtxErr(ctx context.Context, err error) error {
	cerr := ctx.Err()
	if cerr == nil || errors.Is(err, cerr) {
		return err
	}
	if err == nil {
		return cerr
	}
	return fmt.Errorf("%w (%v)", cerr, err)
}

func (s *smtpSender) close() {
	if s.raw != nil {
		// 直接终止底层 socket，避免 (*tls.Conn).Close 在 Read 阻塞时尝试写入 close_notify。
		_ = s.raw.SetDeadline(time.Now())
		_ = s.raw.Close()
		s.raw = nil
	}
	if s.conn != nil {
		s.conn = nil
	}
}

// interruptOnCancel 在 ctx 取消时直接关闭底层 socket 以打断阻塞 I/O；返回的 stop 会等待关闭完成。
func interruptOnCancel(ctx context.Context, raw net.Conn) func() {
	if raw == nil {
		return func() {}
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = raw.SetDeadline(time.Now())
		_ = raw.Close()
		close(done)
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func renderMessage(from string, t *task) (fromEnv string, payload []byte, err error) {
	fromAddr, err := mail.ParseAddress(strings.TrimSpace(from))
	if err != nil {
		return "", nil, err
	}
	recipients := make([]*mail.Address, 0, len(t.Recipients))
	for _, addr := range t.Recipients {
		if addr != nil {
			recipients = append(recipients, addr)
		}
	}
	if len(recipients) == 0 {
		return "", nil, errors.New("message has no recipients")
	}
	msg := gomail.NewMsg()
	msg.FromMailAddress(fromAddr)
	msg.ToMailAddress(recipients...)
	// 重试、分批和切换服务器时保持 Message-ID 与日期不变，便于追踪和去重。
	if t.ID != "" {
		msg.SetMessageIDWithValue(t.ID)
	}
	if !t.CreatedAt.IsZero() {
		msg.SetDateWithValue(t.CreatedAt)
	}
	msg.Subject(t.Subject)
	msg.SetBodyString(gomail.TypeTextPlain, normalizeBody(t.Body))

	var buf bytes.Buffer
	if _, err := msg.WriteTo(&buf); err != nil {
		return "", nil, err
	}
	return envelopeAddr(fromAddr), buf.Bytes(), nil
}

func envelopeAddr(addr *mail.Address) string {
	return (&mail.Address{Address: addr.Address}).String()
}

// normalizeBody 将 \n、\r 统一为 CRLF。
func normalizeBody(body string) string {
	if !strings.ContainsAny(body, "\r\n") {
		return body
	}
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	return strings.ReplaceAll(body, "\n", "\r\n")
}

// checkSMTP 通过主、备 SMTP（若配置）分别向收件组发送一封测试邮件，互不切换。
// 失败时输出错误及完整 SMTP 协议日志（不含认证数据）。
func checkSMTP(cfg *settings, group string, out io.Writer) error {
	recipients, ok := cfg.groups[group]
	if !ok {
		return fmt.Errorf("recipient group %q not found", group)
	}
	servers := []struct {
		name string
		sc   *SMTPConfig
	}{{"primary", &cfg.primary}, {"backup", cfg.backup}}
	var errs []error
	for _, server := range servers {
		if server.sc == nil {
			continue
		}
		var transcript bytes.Buffer
		t := &task{
			ID:         rand.Text() + "@" + cfg.messageIDDomain,
			Group:      group,
			Recipients: recipients,
			Pending:    slices.Clone(recipients),
			Subject:    fmt.Sprintf("[gomail-api] %s SMTP 测试邮件", server.name),
			Body: fmt.Sprintf("gomail-api %s 检查：通过 %s SMTP (%s:%d) 发送到收件组 %s。\n",
				Version, server.name, server.sc.Server, server.sc.Port, group),
			CreatedAt: time.Now(),
		}
		err := func() error {
			sender, err := newSMTPSender(server.name, *server.sc)
			if err != nil {
				return err
			}
			defer sender.close()
			sender.timeout = cfg.sendTimeout
			sender.opts = []gomail.Option{gomail.WithDebugLog(), gomail.WithLogger(gomaillog.New(&transcript, gomaillog.LevelDebug))}
			_, _, err = sender.send(context.Background(), t)
			return err
		}()
		label := fmt.Sprintf("%s smtp %s:%d", server.name, server.sc.Server, server.sc.Port)
		if err != nil {
			_, _ = fmt.Fprintf(out, "[FAIL] %s: %v\n--- SMTP log ---\n%s--- end ---\n", label, err, transcript.String())
			errs = append(errs, fmt.Errorf("%s: %w", label, err))
			continue
		}
		_, _ = fmt.Fprintf(out, "[PASS] %s: test mail sent to %q, Message-ID <%s>\n", label, group, t.ID)
	}
	return errors.Join(errs...)
}
