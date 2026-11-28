package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type testSMTP struct {
	config    SMTPConfig
	delivered atomic.Uint64
	commands  chan string
	messages  chan string
	rcpts     chan string
	closed    chan struct{}
	auth      chan string
	helo      chan string
}

func startTestSMTP(t *testing.T, mode string) *testSMTP {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var tlsConfig *tls.Config
	if mode == "implicit_tls" || mode == "starttls" || mode == "implicit_tls_silent_data" || mode == "starttls_silent_data" || mode == "auth_login" {
		seed := httptest.NewTLSServer(nil)
		tlsConfig = seed.TLS.Clone()
		seed.Close()
		if mode == "implicit_tls" || mode == "implicit_tls_silent_data" {
			listener = tls.NewListener(listener, tlsConfig)
		}
	}
	server := &testSMTP{
		config:   SMTPConfig{Server: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, Email: "robot@example.com"},
		commands: make(chan string, 256), messages: make(chan string, 256),
		rcpts:  make(chan string, 512),
		closed: make(chan struct{}, 256),
		auth:   make(chan string, 256),
		helo:   make(chan string, 256),
	}
	var mu sync.Mutex
	connections := make(map[net.Conn]bool)
	var wg sync.WaitGroup
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			connections[conn] = true
			mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				raw := conn
				defer func() { _ = raw.Close(); mu.Lock(); delete(connections, raw); mu.Unlock(); server.closed <- struct{}{} }()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				server.commands <- "connect"
				reader := textproto.NewReader(bufio.NewReader(conn))
				if mode == "silent_greeting" {
					_, _ = reader.ReadLine()
					return
				}
				_, _ = fmt.Fprint(conn, "220 test SMTP\r\n")
				mailCount := 0
				for {
					line, err := reader.ReadLine()
					if err != nil {
						return
					}
					fields := strings.Fields(line)
					if len(fields) == 0 {
						return
					}
					command := fields[0]
					server.commands <- command
					switch command {
					case "EHLO", "HELO":
						if len(fields) > 1 {
							server.helo <- fields[1]
						}
						switch mode {
						case "silent_helo":
							_, _ = reader.ReadLine()
							return
						case "reject_helo":
							_, _ = fmt.Fprint(conn, "550 rejected\r\n")
						case "starttls", "starttls_silent_data", "auth_login":
							if mode == "auth_login" {
								_, _ = fmt.Fprint(conn, "250-test\r\n250-STARTTLS\r\n250 AUTH LOGIN\r\n")
							} else {
								_, _ = fmt.Fprint(conn, "250-test\r\n250-STARTTLS\r\n250 AUTH PLAIN\r\n")
							}
						case "implicit_tls", "implicit_tls_silent_data":
							_, _ = fmt.Fprint(conn, "250-test\r\n250 AUTH PLAIN\r\n")
						case "plain_noenc":
							_, _ = fmt.Fprint(conn, "250-test\r\n250 AUTH PLAIN\r\n")
						default:
							_, _ = fmt.Fprint(conn, "250 test\r\n")
						}
					case "STARTTLS":
						_, _ = fmt.Fprint(conn, "220 ready for TLS\r\n")
						conn = tls.Server(conn, tlsConfig)
						reader = textproto.NewReader(bufio.NewReader(conn))
					case "AUTH":
						if len(fields) >= 2 && fields[1] == "LOGIN" {
							_, _ = fmt.Fprint(conn, "334 VXNlcm5hbWU6\r\n")
							userB64, err := reader.ReadLine()
							if err != nil {
								return
							}
							_, _ = fmt.Fprint(conn, "334 UGFzc3dvcmQ6\r\n")
							passB64, err := reader.ReadLine()
							if err != nil {
								return
							}
							server.auth <- userB64 + ":" + passB64
							_, _ = fmt.Fprint(conn, "235 authenticated\r\n")
						} else {
							if len(fields) >= 3 {
								server.auth <- fields[2]
							}
							_, _ = fmt.Fprint(conn, "235 authenticated\r\n")
						}
					case "MAIL":
						mailCount++
						if mailCount == 2 {
							switch mode {
							case "421_on_second_mail":
								_, _ = fmt.Fprint(conn, "421 too many messages on this connection\r\n")
								return
							case "451_on_second_mail":
								_, _ = fmt.Fprint(conn, "451 session expired\r\n")
								return
							case "503_on_second_mail":
								_, _ = fmt.Fprint(conn, "503 bad sequence of commands\r\n")
								return
							}
						}
						_, _ = fmt.Fprint(conn, "250 OK\r\n")
					case "RCPT":
						server.rcpts <- line
						switch mode {
						case "reject_rcpt":
							_, _ = fmt.Fprint(conn, "550 5.1.1 no such user\r\n")
						case "reject_rcpt_quota":
							_, _ = fmt.Fprint(conn, "550 5.4.5 Daily user sending quota exceeded\r\n")
						case "reject_rcpt_450":
							_, _ = fmt.Fprint(conn, "450 4.2.1 try again later\r\n")
						case "reject_bad_rcpt":
							if strings.Contains(line, "bad@example.com") {
								_, _ = fmt.Fprint(conn, "550 5.1.1 no such user\r\n")
							} else {
								_, _ = fmt.Fprint(conn, "250 OK\r\n")
							}
						default:
							_, _ = fmt.Fprint(conn, "250 OK\r\n")
						}
					case "DATA":
						if mode == "silent_data" || mode == "implicit_tls_silent_data" || mode == "starttls_silent_data" {
							_, _ = reader.ReadLine()
							return
						}
						_, _ = fmt.Fprint(conn, "354 send data\r\n")
						data, err := reader.ReadDotBytes()
						if err != nil {
							return
						}
						server.delivered.Add(1)
						server.messages <- string(data)
						_, _ = fmt.Fprint(conn, "250 accepted\r\n")
					case "RSET":
						if mode == "reset_failure" {
							return
						}
						_, _ = fmt.Fprint(conn, "250 OK\r\n")
					default:
						_, _ = fmt.Fprint(conn, "250 OK\r\n")
					}
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-stopped
		mu.Lock()
		for conn := range connections {
			_ = conn.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return server
}

func testEmailTask() *task {
	rcpts := []*mail.Address{{Address: "admin@example.com"}}
	return &task{
		Group:      "it",
		Recipients: rcpts,
		Pending:    slices.Clone(rcpts),
		Subject:    "test",
		Body:       "body\n.next",
		ID:         "stable-test@example.com",
		CreatedAt:  time.Unix(1700000000, 0),
	}
}

func testMailer(t *testing.T, primary SMTPConfig, backup *SMTPConfig) *mailer {
	t.Helper()
	var backupShared *serverShared
	if backup != nil {
		backupShared = newServerShared(0)
	}
	m, err := newMailer(&settings{primary: primary, backup: backup, sendTimeout: DefaultSendTimeout},
		newServerShared(0), backupShared, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.closeConns)
	return m
}

func waitSMTPCommand(t *testing.T, server *testSMTP, command string) {
	t.Helper()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case got := <-server.commands:
			if got == command {
				return
			}
		case <-timeout.C:
			t.Fatalf("waiting for SMTP %s", command)
		}
	}
}

func TestSMTPCancellation(t *testing.T) {
	modes := map[string]struct {
		stage   string
		tlsMode string
		port    int
	}{
		"silent_greeting":          {"connect", tlsModeNone, 0},
		"silent_helo":              {"EHLO", tlsModeNone, 0},
		"silent_data":              {"DATA", tlsModeNone, 0},
		"implicit_tls_silent_data": {"DATA", tlsModeSSL, 465},
		"starttls_silent_data":     {"DATA", tlsModeSTARTTLS, 587},
	}
	for mode, cfgSpec := range modes {
		t.Run(mode, func(t *testing.T) {
			server := startTestSMTP(t, mode)
			sc := server.config
			if cfgSpec.port != 0 {
				sc.Port = cfgSpec.port
				sc.TLSMode = cfgSpec.tlsMode
				sc.SkipVerify = true
			}
			sender, err := newSMTPSender("test", sc)
			if err != nil {
				t.Fatal(err)
			}
			defer sender.close()
			if cfgSpec.port != 0 {
				sender.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(server.config.Server, fmt.Sprint(server.config.Port)))
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, _, err := sender.send(ctx, testEmailTask())
				result <- err
			}()
			waitSMTPCommand(t, server, cfgSpec.stage)
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v, want canceled", err)
				}
				if sender.conn != nil || sender.raw != nil {
					t.Fatal("canceled connection retained")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("SMTP cancellation did not interrupt I/O")
			}
		})
	}
}

func TestSMTPHandshakeDeadline(t *testing.T) {
	server := startTestSMTP(t, "silent_greeting")
	sender, err := newSMTPSender("test", server.config)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, serverFault, err := sender.send(ctx, testEmailTask())
	if !serverFault || !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "connect: ") || time.Since(started) > 2*time.Second {
		t.Fatalf("deadline not enforced: fault=%v err=%v", serverFault, err)
	}
}

func TestSMTPAcceptedCleanupFailureDoesNotFailover(t *testing.T) {
	primary := startTestSMTP(t, "reset_failure")
	backup := startTestSMTP(t, "normal")
	senders := testMailer(t, primary.config, &backup.config)
	if err := senders.send(context.Background(), testEmailTask()); err != nil {
		t.Fatal(err)
	}
	if primary.delivered.Load() != 1 || backup.delivered.Load() != 0 || senders.primary.conn != nil {
		t.Fatal("accepted message was failed over or broken connection retained")
	}
}

func TestSMTPFailoverAndStableMessage(t *testing.T) {
	primary := startTestSMTP(t, "reject_rcpt")
	backup := startTestSMTP(t, "normal")
	senders := testMailer(t, primary.config, &backup.config)
	item := testEmailTask()
	if err := senders.send(context.Background(), item); err != nil {
		t.Fatal(err)
	}
	if primary.delivered.Load() != 0 || backup.delivered.Load() != 1 {
		t.Fatal("unexpected delivery counts")
	}
	// 纯收件人拒绝不应触发服务器熔断。
	if senders.primary.shared.breaker.inCooldown() {
		t.Fatal("recipient rejection tripped server breaker")
	}
	parsed, err := mail.ReadMessage(strings.NewReader(<-backup.messages))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Header.Get("Message-ID") != "<"+item.ID+">" {
		t.Fatal("message identity changed")
	}
	date, err := parsed.Header.Date()
	if err != nil || !date.Equal(item.CreatedAt) {
		t.Fatal("message date changed")
	}
}

func TestSMTPPartialRecipientDeliveryAndIsolation(t *testing.T) {
	primary := startTestSMTP(t, "reject_bad_rcpt")
	backup := startTestSMTP(t, "normal")
	senders := testMailer(t, primary.config, &backup.config)

	rcpts := []*mail.Address{
		{Address: "ok1@example.com"},
		{Address: "bad@example.com"},
		{Address: "ok2@example.com"},
	}
	item := &task{
		Group:      "it",
		Recipients: rcpts,
		Pending:    slices.Clone(rcpts),
		Subject:    "partial",
		Body:       "hello",
		ID:         "partial-test@example.com",
		CreatedAt:  time.Unix(1700000000, 0),
	}
	if err := senders.send(context.Background(), item); err != nil {
		t.Fatal(err)
	}
	if primary.delivered.Load() != 1 || backup.delivered.Load() != 1 {
		t.Fatalf("primary=%d backup=%d, want 1 and 1", primary.delivered.Load(), backup.delivered.Load())
	}
	if len(item.Pending) != 0 {
		t.Fatalf("pending not cleared: %v", item.Pending)
	}
	if senders.primary.shared.breaker.inCooldown() {
		t.Fatal("partial recipient rejection tripped primary breaker")
	}

	var primaryRcpts, backupRcpts []string
	for len(primary.rcpts) > 0 {
		primaryRcpts = append(primaryRcpts, <-primary.rcpts)
	}
	for len(backup.rcpts) > 0 {
		backupRcpts = append(backupRcpts, <-backup.rcpts)
	}
	// primary 尝试全部 3 个（送达 ok1、ok2），backup 仅需补投 bad。
	if len(primaryRcpts) != 3 || len(backupRcpts) != 1 || !strings.Contains(backupRcpts[0], "bad@example.com") {
		t.Fatalf("primaryRcpts=%v backupRcpts=%v", primaryRcpts, backupRcpts)
	}
}

func TestSMTPBatchRecipients(t *testing.T) {
	server := startTestSMTP(t, "normal")
	sender, err := newSMTPSender("test", server.config)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.close()

	const total = 120 // > 50 * 2 -> 分 3 批（50, 50, 20）
	rcpts := make([]*mail.Address, total)
	for i := range total {
		rcpts[i] = &mail.Address{Address: fmt.Sprintf("u%d@example.com", i)}
	}
	item := &task{
		Group:      "bulk",
		Recipients: rcpts,
		Pending:    slices.Clone(rcpts),
		Subject:    "batch",
		Body:       "body",
		ID:         "batch@example.com",
		CreatedAt:  time.Unix(1700000000, 0),
	}
	_, fault, err := sender.send(context.Background(), item)
	if err != nil || fault || len(item.Pending) != 0 || server.delivered.Load() != 3 {
		t.Fatalf("fault=%v err=%v pending=%d delivered=%d", fault, err, len(item.Pending), server.delivered.Load())
	}
}

func TestSMTPHandshakeFailureClosesTransport(t *testing.T) {
	server := startTestSMTP(t, "reject_helo")
	sender, err := newSMTPSender("test", server.config)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.close()
	if _, _, err := sender.send(context.Background(), testEmailTask()); err == nil {
		t.Fatal("expected handshake failure")
	}
	if sender.conn != nil || sender.raw != nil {
		t.Fatal("failed connection retained")
	}
	select {
	case <-server.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("failed handshake leaked transport")
	}
}

func TestSMTPTLSAndAuthentication(t *testing.T) {
	cases := []struct {
		name     string
		mode     string
		port     int
		tlsMode  string
		username string
		helo     string
		wantAuth string
	}{
		{"implicit_tls_plain", "implicit_tls", 465, tlsModeSSL, "", "helo.example.com", "\x00robot@example.com\x00test-smtp-password"},
		{"starttls_plain", "starttls", 587, tlsModeSTARTTLS, "AKIAUSER", "ses.example.com", "\x00AKIAUSER\x00test-smtp-password"},
		{"starttls_login", "auth_login", 587, tlsModeSTARTTLS, "login-user", "ex.example.com", "login-user:test-smtp-password"},
		{"plain_noenc", "plain_noenc", 25, tlsModeNone, "intra-user", "intra.example.com", "\x00intra-user\x00test-smtp-password"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := startTestSMTP(t, tc.mode)
			cfg := server.config
			cfg.Port = tc.port
			cfg.TLSMode = tc.tlsMode
			cfg.Email = "告警机器人 <robot@example.com>"
			cfg.Username = tc.username
			cfg.Password = "test-smtp-password"
			cfg.HELO = tc.helo
			cfg.SkipVerify = tc.tlsMode != tlsModeNone
			sender, err := newSMTPSender("test", cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer sender.close()
			sender.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(server.config.Server, fmt.Sprint(server.config.Port)))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			for range 2 {
				if _, _, err := sender.send(ctx, testEmailTask()); err != nil {
					t.Fatal(err)
				}
			}
			if server.delivered.Load() != 2 {
				t.Fatal("messages were not delivered")
			}
			select {
			case gotHELO := <-server.helo:
				if gotHELO != tc.helo {
					t.Fatalf("HELO = %q, want %q", gotHELO, tc.helo)
				}
			default:
				t.Fatal("HELO not recorded")
			}
			select {
			case encoded := <-server.auth:
				var got string
				if strings.Contains(encoded, ":") {
					uB64, pB64, _ := strings.Cut(encoded, ":")
					u, _ := base64.StdEncoding.DecodeString(uB64)
					p, _ := base64.StdEncoding.DecodeString(pB64)
					got = string(u) + ":" + string(p)
				} else {
					b, err := base64.StdEncoding.DecodeString(encoded)
					if err != nil {
						t.Fatal(err)
					}
					got = string(b)
				}
				if got != tc.wantAuth {
					t.Fatalf("auth = %q, want %q", got, tc.wantAuth)
				}
			default:
				t.Fatal("SMTP authentication was skipped")
			}
		})
	}
}

// 使用内存连接和虚拟时间，验证失效长连接不会耗尽备用 SMTP 的发送预算。
func TestSMTPStalledConnectionLeavesTimeForBackup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := SMTPConfig{Server: "smtp.example.com", Port: 25, Email: "robot@example.com", TLSMode: tlsModeNone}
		primary, err := newSMTPSender("primary", cfg)
		if err != nil {
			t.Fatal(err)
		}
		primary.shared = newServerShared(0)
		defer primary.close()
		backup, err := newSMTPSender("backup", cfg)
		if err != nil {
			t.Fatal(err)
		}
		backup.shared = newServerShared(0)
		defer backup.close()
		var primaryDials, backupDeliveries int
		primary.dial = func(context.Context, string, string) (net.Conn, error) {
			primaryDials++
			client, server := net.Pipe()
			if primaryDials == 1 {
				go serveTestPipe(server, true, nil)
			} else {
				go func() { defer func() { _ = server.Close() }(); _, _ = server.Read(make([]byte, 1)) }()
			}
			return client, nil
		}
		backup.dial = func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go serveTestPipe(server, false, func() { backupDeliveries++ })
			return client, nil
		}
		// 建立一条已经成功发送过邮件的连接，再模拟服务器挂起。
		if _, _, err := primary.send(context.Background(), testEmailTask()); err != nil {
			t.Fatal(err)
		}
		senders := &mailer{primary: primary, backup: backup, logger: slog.New(slog.DiscardHandler)}
		ctx, cancel := context.WithTimeout(context.Background(), 2*DefaultSendTimeout)
		defer cancel()
		started := time.Now()
		if err := senders.send(ctx, testEmailTask()); err != nil {
			t.Fatal(err)
		}
		// 复用连接首条 MAIL FROM 超时后重建一次主连接，新连接仍挂起，直到主 SMTP 预算耗尽后切换备用。
		if time.Since(started) != DefaultSendTimeout || backupDeliveries != 1 || primaryDials != 2 {
			t.Fatalf("elapsed=%v backup=%d primary dials=%d", time.Since(started), backupDeliveries, primaryDials)
		}
	})
}

// 空闲连接被静默丢弃时，复用连接首条命令在短超时内失败并透明重建连接，仍由主 SMTP 完成投递。
func TestSMTPStaleConnectionReconnectsAfterProbeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		primary, err := newSMTPSender("test", SMTPConfig{Server: "smtp.example.com", Port: 25, Email: "robot@example.com", TLSMode: tlsModeNone})
		if err != nil {
			t.Fatal(err)
		}
		defer primary.close()
		var dials, deliveries int
		primary.dial = func(context.Context, string, string) (net.Conn, error) {
			dials++
			client, server := net.Pipe()
			go serveTestPipe(server, dials == 1, func() { deliveries++ })
			return client, nil
		}
		if _, _, err := primary.send(context.Background(), testEmailTask()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), DefaultSendTimeout)
		defer cancel()
		started := time.Now()
		if _, _, err := primary.send(ctx, testEmailTask()); err != nil {
			t.Fatal(err)
		}
		if time.Since(started) != SMTPProbeTimeout || dials != 2 || deliveries != 2 {
			t.Fatalf("elapsed=%v dials=%d deliveries=%d", time.Since(started), dials, deliveries)
		}
	})
}

func serveTestPipe(conn net.Conn, stallAfterReset bool, onMessage func()) {
	defer func() { _ = conn.Close() }()
	_, _ = fmt.Fprint(conn, "220 test SMTP\r\n")
	reader := textproto.NewReader(bufio.NewReader(conn))
	completed := false
	for {
		line, err := reader.ReadLine()
		if err != nil {
			return
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			return
		}
		switch fields[0] {
		case "MAIL":
			if completed && stallAfterReset {
				_, _ = reader.ReadLine()
				return
			}
			_, _ = fmt.Fprint(conn, "250 OK\r\n")
		case "DATA":
			_, _ = fmt.Fprint(conn, "354 send data\r\n")
			if _, err := reader.ReadDotBytes(); err != nil {
				return
			}
			if onMessage != nil {
				onMessage()
			}
			_, _ = fmt.Fprint(conn, "250 accepted\r\n")
		case "RSET":
			completed = true
			_, _ = fmt.Fprint(conn, "250 OK\r\n")
		default:
			_, _ = fmt.Fprint(conn, "250 OK\r\n")
		}
	}
}

func TestSMTPConnectionReuseAnd421TransparentReconnect(t *testing.T) {
	// 1. 健康复用 + 本地断开透明重建。
	server := startTestSMTP(t, "normal")
	sender, err := newSMTPSender("test", server.config)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := sender.send(ctx, testEmailTask()); err != nil {
		t.Fatal(err)
	}
	original := sender.conn
	if err := original.UpdateDeadline(-time.Second); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sender.send(ctx, testEmailTask()); err != nil {
		t.Fatalf("send after expired deadline: %v", err)
	}
	if sender.conn != original {
		t.Fatal("healthy connection was not reused")
	}
	_ = original.Text.Close()
	if _, _, err := sender.send(ctx, testEmailTask()); err != nil {
		t.Fatalf("send after disconnect: %v", err)
	}
	if sender.conn == original || server.delivered.Load() != 3 {
		t.Fatal("stale connection was not replaced")
	}

	// 2. 复用连接第 2 封 MAIL FROM 返回 421/451/503 时，原地透明重建新连接并投递成功。
	for _, mode := range []string{"421_on_second_mail", "451_on_second_mail", "503_on_second_mail"} {
		t.Run(mode, func(t *testing.T) {
			limitServer := startTestSMTP(t, mode)
			limitSender, err := newSMTPSender("limit", limitServer.config)
			if err != nil {
				t.Fatal(err)
			}
			defer limitSender.close()
			if _, fault, err := limitSender.send(ctx, testEmailTask()); err != nil || fault {
				t.Fatalf("first send failed: fault=%v err=%v", fault, err)
			}
			if _, fault, err := limitSender.send(ctx, testEmailTask()); err != nil || fault {
				t.Fatalf("%s transparent reconnect failed: fault=%v err=%v", mode, fault, err)
			}
			if limitServer.delivered.Load() != 2 {
				t.Fatalf("delivered=%d, want 2", limitServer.delivered.Load())
			}
		})
	}
}

func TestSMTPNoRecipientsDoesNotClearBreaker(t *testing.T) {
	primary := startTestSMTP(t, "normal")
	senders := testMailer(t, primary.config, nil)
	senders.primary.shared.breaker.recordFailure()

	if err := senders.send(context.Background(), &task{Subject: "empty", Body: "body"}); err == nil {
		t.Fatal("expected error for message without recipients")
	}
	if !senders.primary.shared.breaker.inCooldown() {
		t.Fatal("no-recipient failure cleared primary breaker")
	}

	// 本地配置发件人非法触发 renderMessage 失败，也不得清除冷却熔断。
	senders.primary.config.Email = "invalid-email"
	if err := senders.send(context.Background(), testEmailTask()); err == nil {
		t.Fatal("expected error for invalid sender email")
	}
	if !senders.primary.shared.breaker.inCooldown() {
		t.Fatal("local render failure cleared primary breaker")
	}
}

func TestSMTPLazyAllowDoesNotLockBackupProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := SMTPConfig{Server: "smtp.example.com", Port: 25, Email: "robot@example.com", TLSMode: tlsModeNone}
		senders := testMailer(t, cfg, &cfg)
		var primaryDeliveries, backupDeliveries atomic.Int32
		senders.primary.dial = func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go serveTestPipe(server, false, func() { primaryDeliveries.Add(1) })
			return client, nil
		}
		senders.backup.dial = func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go serveTestPipe(server, false, func() { backupDeliveries.Add(1) })
			return client, nil
		}

		// 备用节点进入冷却并等待到期（处于待半开探测状态）。
		senders.backup.shared.breaker.recordFailure()
		time.Sleep(ServerCooldown)

		if err := senders.send(context.Background(), testEmailTask()); err != nil {
			t.Fatal(err)
		}
		if primaryDeliveries.Load() != 1 || backupDeliveries.Load() != 0 {
			t.Fatalf("primary=%d backup=%d", primaryDeliveries.Load(), backupDeliveries.Load())
		}
		// 主节点成功时不得提前占用备用节点的探测槽。
		allowed, probe := allowSender(senders.backup)
		if !allowed || !probe {
			t.Fatalf("backup probe slot locked prematurely: allowed=%v probe=%v", allowed, probe)
		}
		senders.backup.shared.breaker.cancelProbe()
	})
}

func TestSMTPBatchPerBatchRateLimitAndTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := SMTPConfig{Server: "smtp.example.com", Port: 25, Email: "robot@example.com", TLSMode: tlsModeNone}
		sender, err := newSMTPSender("test", cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer sender.close()
		sender.timeout = 200 * time.Millisecond
		sender.shared = newServerShared(100 * time.Millisecond)

		var deliveries atomic.Int32
		sender.dial = func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go func() {
				defer func() { _ = server.Close() }()
				_, _ = fmt.Fprint(server, "220 test SMTP\r\n")
				reader := textproto.NewReader(bufio.NewReader(server))
				for {
					line, err := reader.ReadLine()
					if err != nil {
						return
					}
					fields := strings.Fields(line)
					if len(fields) == 0 {
						return
					}
					switch fields[0] {
					case "DATA":
						// 单批耗时 120ms（< 200ms 单批上限，但 3 批合计 360ms > 200ms）。
						time.Sleep(120 * time.Millisecond)
						_, _ = fmt.Fprint(server, "354 send data\r\n")
						if _, err := reader.ReadDotBytes(); err != nil {
							return
						}
						deliveries.Add(1)
						_, _ = fmt.Fprint(server, "250 accepted\r\n")
					default:
						_, _ = fmt.Fprint(server, "250 OK\r\n")
					}
				}
			}()
			return client, nil
		}

		const total = 120
		rcpts := make([]*mail.Address, total)
		for i := range total {
			rcpts[i] = &mail.Address{Address: fmt.Sprintf("b%d@example.com", i)}
		}
		item := &task{
			Group: "bulk", Recipients: rcpts, Pending: slices.Clone(rcpts),
			Subject: "batch", Body: "body", ID: "batch-timing@example.com", CreatedAt: time.Unix(1700000000, 0),
		}
		started := time.Now()
		attempted, fault, err := sender.send(context.Background(), item)
		elapsed := time.Since(started)
		// 3 批：第 1 批限流 0ms + 120ms，第 2 批须等到 >=100ms（已到 120ms 故立即发）+120ms，第 3 批同理 +120ms => 360ms；
		// 换用更长限流验证第 2、3 批确实过限流：
		if !attempted || fault || err != nil || deliveries.Load() != 3 || elapsed != 360*time.Millisecond {
			t.Fatalf("attempted=%v fault=%v err=%v deliveries=%d elapsed=%v", attempted, fault, err, deliveries.Load(), elapsed)
		}

		// 再测 300ms 限流 > 120ms 投递耗时：3 批必须各自等待 300ms 间隔。
		sender.shared = newServerShared(300 * time.Millisecond)
		item.Pending = slices.Clone(rcpts)
		started2 := time.Now()
		attempted, fault, err = sender.send(context.Background(), item)
		elapsed2 := time.Since(started2)
		if !attempted || fault || err != nil || deliveries.Load() != 6 || elapsed2 != 720*time.Millisecond {
			t.Fatalf("rate-limited batches: attempted=%v fault=%v err=%v deliveries=%d elapsed=%v",
				attempted, fault, err, deliveries.Load(), elapsed2)
		}
	})
}

func TestSMTPAllRcptQuotaTripsBreaker(t *testing.T) {
	for mode, wantCooldown := range map[string]bool{
		"reject_rcpt":       false, // 550 5.1.1 no such user 不触发熔断
		"reject_rcpt_quota": true,  // 550 5.4.5 quota exceeded 触发熔断
		"reject_rcpt_450":   true,  // 全员 450 临时拒绝触发熔断
	} {
		t.Run(mode, func(t *testing.T) {
			primary := startTestSMTP(t, mode)
			backup := startTestSMTP(t, "normal")
			senders := testMailer(t, primary.config, &backup.config)
			if err := senders.send(context.Background(), testEmailTask()); err != nil {
				t.Fatal(err)
			}
			if got := senders.primary.shared.breaker.inCooldown(); got != wantCooldown {
				t.Fatalf("%s: inCooldown=%v, want %v", mode, got, wantCooldown)
			}
		})
	}
}

func TestSMTPOpportunisticPrivateIPAllowsNoEncAuth(t *testing.T) {
	// 1. 私网/回环 IP 在 opportunistic 无 STARTTLS 时允许回退明文认证。
	server := startTestSMTP(t, "plain_noenc")
	privCfg := server.config
	privCfg.TLSMode = tlsModeOpportunistic
	privCfg.Password = "secret"
	sender, err := newSMTPSender("priv", privCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.close()
	if _, _, err := sender.send(context.Background(), testEmailTask()); err != nil {
		t.Fatalf("private IP opportunistic plain auth failed: %v", err)
	}

	// 2. 公网域名在 opportunistic 无 STARTTLS 时拒绝明文发送密码。
	pubCfg := server.config
	pubCfg.Server = "smtp.public.example"
	pubCfg.TLSMode = tlsModeOpportunistic
	pubCfg.Password = "secret"
	pubSender, err := newSMTPSender("pub", pubCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pubSender.close()
	pubSender.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(server.config.Server, fmt.Sprint(server.config.Port)))
	}
	if _, _, err := pubSender.send(context.Background(), testEmailTask()); err == nil {
		t.Fatal("public host sent plaintext password without TLS")
	}
}

// 主 SMTP 失败后进入冷却，后续任务先走备用；冷却结束后仅放行单飞探测，避免惊群。
func TestPrimaryCooldownAndHalfOpenSingleFlightProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := SMTPConfig{Server: "smtp.example.com", Port: 25, Email: "robot@example.com", TLSMode: tlsModeNone}
		var primaryDials, primaryDeliveries, backupDeliveries atomic.Int32
		var primaryUp atomic.Bool
		primaryShared := newServerShared(0)
		backupShared := newServerShared(0)

		newWorkerMailer := func() *mailer {
			p, _ := newSMTPSender("primary", cfg)
			b, _ := newSMTPSender("backup", cfg)
			p.shared, b.shared = primaryShared, backupShared
			p.dial = func(context.Context, string, string) (net.Conn, error) {
				primaryDials.Add(1)
				if !primaryUp.Load() {
					return nil, errors.New("connection refused")
				}
				client, server := net.Pipe()
				go serveTestPipe(server, false, func() { primaryDeliveries.Add(1) })
				return client, nil
			}
			b.dial = func(context.Context, string, string) (net.Conn, error) {
				client, server := net.Pipe()
				go serveTestPipe(server, false, func() { backupDeliveries.Add(1) })
				return client, nil
			}
			return &mailer{primary: p, backup: b, logger: slog.New(slog.DiscardHandler)}
		}

		m1 := newWorkerMailer()
		m2 := newWorkerMailer()
		m3 := newWorkerMailer()
		defer m1.closeConns()
		defer m2.closeConns()
		defer m3.closeConns()

		for range 3 {
			if err := m1.send(context.Background(), testEmailTask()); err != nil {
				t.Fatal(err)
			}
		}
		if primaryDials.Load() != 1 || backupDeliveries.Load() != 3 || !primaryShared.breaker.inCooldown() {
			t.Fatalf("primary dials=%d backup=%d", primaryDials.Load(), backupDeliveries.Load())
		}

		// 冷却到期后主节点仍然挂起（耗尽 100ms 探测）：并发 3 个请求仅有 1 个探测主节点，其余直接走备用。
		time.Sleep(ServerCooldown)
		var probeStarted atomic.Bool
		probeGate := make(chan struct{})
		for _, m := range []*mailer{m1, m2, m3} {
			m.primary.dial = func(context.Context, string, string) (net.Conn, error) {
				primaryDials.Add(1)
				if probeStarted.CompareAndSwap(false, true) {
					<-probeGate
				}
				return nil, errors.New("still down")
			}
		}
		var wg sync.WaitGroup
		for _, m := range []*mailer{m1, m2, m3} {
			wg.Go(func() {
				if err := m.send(context.Background(), testEmailTask()); err != nil {
					t.Error(err)
				}
			})
		}
		synctest.Wait()
		// 在探测尚未完成时，另外两个并发请求已经直接通过 backup 完成。
		if primaryDials.Load() != 2 || backupDeliveries.Load() != 5 {
			t.Fatalf("single-flight probe violated: primaryDials=%d backup=%d", primaryDials.Load(), backupDeliveries.Load())
		}
		close(probeGate)
		wg.Wait()
		if backupDeliveries.Load() != 6 || !primaryShared.breaker.inCooldown() {
			t.Fatalf("after failed probe: backup=%d inCooldown=%v", backupDeliveries.Load(), primaryShared.breaker.inCooldown())
		}

		// 再次冷却到期且主节点恢复，探测成功并解除熔断。
		primaryUp.Store(true)
		m1.primary.dial = func(context.Context, string, string) (net.Conn, error) {
			primaryDials.Add(1)
			client, server := net.Pipe()
			go serveTestPipe(server, false, func() { primaryDeliveries.Add(1) })
			return client, nil
		}
		time.Sleep(ServerCooldown)
		if err := m1.send(context.Background(), testEmailTask()); err != nil {
			t.Fatal(err)
		}
		if primaryDeliveries.Load() != 1 || backupDeliveries.Load() != 6 || primaryShared.breaker.inCooldown() {
			t.Fatalf("primary=%d backup=%d inCooldown=%v", primaryDeliveries.Load(), backupDeliveries.Load(), primaryShared.breaker.inCooldown())
		}
	})
}

func TestBuildMessageDisplayNames(t *testing.T) {
	for _, named := range []bool{false, true} {
		from := "robot@example.com"
		rcpt := &mail.Address{Address: "admin@example.com"}
		if named {
			from = "告警机器人 <robot@example.com>"
			rcpt.Name = "运维"
		}
		fromEnv, payload, err := renderMessage(from, &task{Recipients: []*mail.Address{rcpt}, Subject: "告警", Body: "测试"})
		if err != nil {
			t.Fatal(err)
		}
		if fromEnv != "<robot@example.com>" {
			t.Fatalf("fromEnv = %q", fromEnv)
		}
		parsed, err := mail.ReadMessage(bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		for header, want := range map[string][2]string{
			"From": {"robot@example.com", "告警机器人"}, "To": {"admin@example.com", "运维"},
		} {
			addr, err := mail.ParseAddress(parsed.Header.Get(header))
			if err != nil {
				t.Fatal(err)
			}
			wantName := ""
			if named {
				wantName = want[1]
			}
			if addr.Address != want[0] || addr.Name != wantName {
				t.Fatalf("%s = %+v, wantName=%q", header, addr, wantName)
			}
		}
	}
	if _, _, err := renderMessage("robot@example.com", &task{Subject: "x", Body: "y"}); err == nil {
		t.Fatal("message without recipients accepted")
	}
}

func TestNormalizeBody(t *testing.T) {
	for input, want := range map[string]string{"": "", "a": "a", "a\nb\rc\r\nd": "a\r\nb\r\nc\r\nd", "\r\r\n": "\r\n\r\n"} {
		if got := normalizeBody(input); got != want {
			t.Fatalf("normalizeBody(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestCheckSMTPSendsThroughEachServer(t *testing.T) {
	primary := startTestSMTP(t, "normal")
	backup := startTestSMTP(t, "reject_rcpt")
	cfg := testSettings(t, func(c *Config) { c.PrimarySMTP = primary.config; c.BackupSMTP = &backup.config })
	var out strings.Builder
	err := checkSMTP(cfg, "it", &out)
	if err == nil || !strings.Contains(err.Error(), "backup") || strings.Contains(err.Error(), "primary") {
		t.Fatalf("error: %v", err)
	}
	// 主备各自独立发送，备用失败不影响主，也不切换。
	if primary.delivered.Load() != 1 || backup.delivered.Load() != 0 {
		t.Fatalf("primary=%d backup=%d", primary.delivered.Load(), backup.delivered.Load())
	}
	for _, want := range []string{"[PASS] primary", "[FAIL] backup", "--- SMTP log ---", "RCPT TO", "550"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output missing %q:\n%s", want, out.String())
		}
	}
	if err := checkSMTP(cfg, "missing", &out); err == nil {
		t.Fatal("unknown group accepted")
	}
}
