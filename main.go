package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const (
	MaxHeaderLength = 1024
	MaxBodyLength   = 512 * 1024

	DefaultSendTimeout = 10 * time.Second // 单个 SMTP 服务器一次投递的默认上限，含拨号、握手、认证、发送
	SMTPProbeTimeout   = 5 * time.Second  // 复用连接首条命令探测上限
	SMTPIdleTimeout    = 60 * time.Second // worker 空闲超过该时长主动关闭连接
	ServerCooldown     = 60 * time.Second // SMTP 服务器连续故障后的冷却熔断时长

	MaxRecipientsPerTx = 50              // 单次 SMTP 事务最大 RCPT TO 数量
	DefaultMaxRetries  = 5               // 首次失败后的默认最大重试次数
	RetryBaseDelay     = 5 * time.Second // 指数退避重试基准延迟
	RetryMaxDelay      = 5 * time.Minute // 指数退避重试最大延迟
	EnqueueWaitTimeout = 2 * time.Second // 队列满时 HTTP 入队短时背压等待上限

	ShutdownTimeout = 30 * time.Second
)

var Version = "dev"

func main() {
	configPath := flag.String("config", "config.json", "配置文件路径")
	checkGroup := flag.String("check", "", "通过主、备 SMTP 分别向指定收件组发送测试邮件，参数为 recipient_groups 中的组名")
	versionMode := flag.Bool("version", false, "输出版本")
	flag.Parse()

	if *versionMode {
		fmt.Println(Version)
		return
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置加载失败: %v\n", err)
		os.Exit(1)
	}

	if *checkGroup != "" {
		if err := checkSMTP(cfg, *checkGroup, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "检查失败: %v\n", err)
			os.Exit(1)
		}
		return
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, logger); err != nil {
		logger.Error("server exited with error", "error", err)
		os.Exit(1)
	}
}
