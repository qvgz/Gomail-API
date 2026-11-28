package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/mail"
	"os"
	"strings"
	"time"
	"unicode"
)

const (
	tlsModeSSL           = "ssl"
	tlsModeSTARTTLS      = "starttls"
	tlsModeOpportunistic = "opportunistic"
	tlsModeNone          = "none"
)

type SMTPConfig struct {
	Server            string   `json:"server"`
	Port              int      `json:"port"`
	Username          string   `json:"username,omitempty"`
	Email             string   `json:"email"`
	Password          string   `json:"password"`
	TLSMode           string   `json:"tls_mode,omitempty"`
	HELO              string   `json:"helo,omitempty"`
	RateLimitInterval *float64 `json:"rate_limit_interval,omitempty"`
	SkipVerify        bool     `json:"skip_verify"`
}

// 数值字段缺省时使用默认值；显式给出的值按字面生效（如 0 表示不限速、不重试）。
type Config struct {
	HTTPPort          *int                `json:"http_port,omitempty"`
	PrimarySMTP       SMTPConfig          `json:"primary_smtp"`
	BackupSMTP        *SMTPConfig         `json:"backup_smtp"`
	RecipientGroups   map[string][]string `json:"recipient_groups"`
	RateLimitInterval *float64            `json:"rate_limit_interval,omitempty"`
	MaxRetries        *int                `json:"max_retries,omitempty"`
	SendTimeout       *int                `json:"send_timeout,omitempty"`
	QueueCapacity     *int                `json:"queue_capacity,omitempty"`
	WorkerCount       *int                `json:"worker_count,omitempty"`
}

// settings 是校验并补齐默认值后的只读配置。
type settings struct {
	httpPort        int
	primary         SMTPConfig
	backup          *SMTPConfig
	groups          map[string][]*mail.Address
	messageIDDomain string
	sendInterval    time.Duration
	primaryInterval time.Duration
	backupInterval  time.Duration
	sendTimeout     time.Duration
	maxRetries      int
	queueCapacity   int
	workers         int
}

func loadConfig(path string) (*settings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("config must contain a single JSON object")
	}
	// 解码后再展开环境变量，变量值中的引号、反斜杠不会破坏 JSON。
	fields := []*string{
		&cfg.PrimarySMTP.Server, &cfg.PrimarySMTP.Username, &cfg.PrimarySMTP.Email,
		&cfg.PrimarySMTP.Password, &cfg.PrimarySMTP.TLSMode, &cfg.PrimarySMTP.HELO,
	}
	if cfg.BackupSMTP != nil {
		fields = append(fields,
			&cfg.BackupSMTP.Server, &cfg.BackupSMTP.Username, &cfg.BackupSMTP.Email,
			&cfg.BackupSMTP.Password, &cfg.BackupSMTP.TLSMode, &cfg.BackupSMTP.HELO,
		)
	}
	for _, recipients := range cfg.RecipientGroups {
		for i := range recipients {
			fields = append(fields, &recipients[i])
		}
	}
	for _, field := range fields {
		if err := expandEnv(field); err != nil {
			return nil, err
		}
	}
	return newSettings(cfg)
}

func expandEnv(value *string) error {
	var missing string
	*value = os.Expand(*value, func(name string) string {
		v, ok := os.LookupEnv(name)
		if !ok && missing == "" {
			missing = name
		}
		return v
	})
	if missing != "" {
		return fmt.Errorf("config references unset environment variable %q", missing)
	}
	return nil
}

func newSettings(cfg Config) (*settings, error) {
	primary, err := normalizeSMTP("primary_smtp", cfg.PrimarySMTP)
	if err != nil {
		return nil, err
	}
	s := &settings{primary: primary}
	if cfg.BackupSMTP != nil {
		backup, err := normalizeSMTP("backup_smtp", *cfg.BackupSMTP)
		if err != nil {
			return nil, err
		}
		s.backup = &backup
	}

	s.sendInterval = time.Second
	if cfg.RateLimitInterval != nil {
		d, err := parseRateLimit("rate_limit_interval", *cfg.RateLimitInterval)
		if err != nil {
			return nil, err
		}
		s.sendInterval = d
	}
	s.primaryInterval = s.sendInterval
	if s.primary.RateLimitInterval != nil {
		d, _ := parseRateLimit("primary_smtp.rate_limit_interval", *s.primary.RateLimitInterval)
		s.primaryInterval = d
	}
	if s.backup != nil {
		s.backupInterval = s.sendInterval
		if s.backup.RateLimitInterval != nil {
			d, _ := parseRateLimit("backup_smtp.rate_limit_interval", *s.backup.RateLimitInterval)
			s.backupInterval = d
		}
	}

	var sendTimeout int
	ints := []struct {
		name               string
		value              *int
		target             *int
		min, max, fallback int
	}{
		{"http_port", cfg.HTTPPort, &s.httpPort, 1, 65535, 8080},
		{"max_retries", cfg.MaxRetries, &s.maxRetries, 0, 20, DefaultMaxRetries},
		{"send_timeout", cfg.SendTimeout, &sendTimeout, 1, 300, int(DefaultSendTimeout / time.Second)},
		{"queue_capacity", cfg.QueueCapacity, &s.queueCapacity, 1, 100000, 1000},
		{"worker_count", cfg.WorkerCount, &s.workers, 1, 64, 4},
	}
	for _, field := range ints {
		*field.target = field.fallback
		if field.value == nil {
			continue
		}
		if *field.value < field.min || *field.value > field.max {
			return nil, fmt.Errorf("%s must be between %d and %d", field.name, field.min, field.max)
		}
		*field.target = *field.value
	}
	s.sendTimeout = time.Duration(sendTimeout) * time.Second
	s.messageIDDomain = extractMessageIDDomain(s.primary.Email)

	if len(cfg.RecipientGroups) == 0 {
		return nil, errors.New("recipient_groups is empty")
	}
	s.groups = make(map[string][]*mail.Address, len(cfg.RecipientGroups))
	for name, recipients := range cfg.RecipientGroups {
		if strings.TrimSpace(name) == "" || len(name) > MaxHeaderLength || hasControl(name) {
			return nil, errors.New("recipient group name is empty, too long or contains control characters")
		}
		parsed, err := parseRecipients(recipients)
		if err != nil {
			return nil, fmt.Errorf("recipient_groups.%s: %w", name, err)
		}
		s.groups[name] = parsed
	}
	return s, nil
}

// parseRecipients 校验地址并按实际邮箱去重，保留首次出现的显示名。
func parseRecipients(recipients []string) ([]*mail.Address, error) {
	if len(recipients) == 0 {
		return nil, errors.New("group is empty")
	}
	parsed := make([]*mail.Address, 0, len(recipients))
	seen := make(map[string]bool, len(recipients))
	for _, rcpt := range recipients {
		if hasControl(rcpt) {
			return nil, errors.New("address contains control characters")
		}
		addr, err := mail.ParseAddress(strings.TrimSpace(rcpt))
		if err != nil {
			return nil, fmt.Errorf("invalid address %q: %w", rcpt, err)
		}
		if !seen[addr.Address] {
			seen[addr.Address] = true
			parsed = append(parsed, addr)
		}
	}
	return parsed, nil
}

func parseRateLimit(name string, v float64) (time.Duration, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 86400 {
		return 0, fmt.Errorf("%s must be between 0 and 86400", name)
	}
	return time.Duration(math.Round(v * float64(time.Second))), nil
}

func normalizeSMTP(name string, sc SMTPConfig) (SMTPConfig, error) {
	sc.Server = strings.TrimSpace(sc.Server)
	if sc.Server == "" || strings.ContainsAny(sc.Server, " /\\") || hasControl(sc.Server) {
		return sc, fmt.Errorf("invalid %s.server: expected hostname or IP address", name)
	}
	if strings.Contains(sc.Server, ":") && net.ParseIP(sc.Server) == nil {
		return sc, fmt.Errorf("invalid %s.server: specify the port in the port field", name)
	}
	if sc.Port <= 0 || sc.Port > 65535 {
		return sc, fmt.Errorf("invalid %s.port", name)
	}
	if hasControl(sc.Email) {
		return sc, fmt.Errorf("invalid %s.email: control characters", name)
	}
	sc.Email = strings.TrimSpace(sc.Email)
	addr, err := mail.ParseAddress(sc.Email)
	if err != nil {
		return sc, fmt.Errorf("invalid %s.email", name)
	}
	if hasControl(sc.Username) {
		return sc, fmt.Errorf("invalid %s.username: control characters", name)
	}
	if strings.TrimSpace(sc.Username) == "" {
		sc.Username = addr.Address
	}
	if sc.RateLimitInterval != nil {
		if _, err := parseRateLimit(name+".rate_limit_interval", *sc.RateLimitInterval); err != nil {
			return sc, err
		}
		v := *sc.RateLimitInterval
		sc.RateLimitInterval = &v
	}

	sc.TLSMode = strings.ToLower(strings.TrimSpace(sc.TLSMode))
	if sc.TLSMode == "" {
		switch sc.Port {
		case 465:
			sc.TLSMode = tlsModeSSL
		case 587:
			sc.TLSMode = tlsModeSTARTTLS
		default:
			sc.TLSMode = tlsModeOpportunistic
		}
	}
	switch sc.TLSMode {
	case tlsModeSSL, tlsModeSTARTTLS, tlsModeOpportunistic, tlsModeNone:
	default:
		return sc, fmt.Errorf("invalid %s.tls_mode: expected ssl, starttls, opportunistic or none", name)
	}

	sc.HELO = strings.TrimSpace(sc.HELO)
	if sc.HELO != "" {
		if len(sc.HELO) > 255 || hasControl(sc.HELO) || strings.ContainsAny(sc.HELO, " \t") {
			return sc, fmt.Errorf("invalid %s.helo", name)
		}
	} else {
		sc.HELO = defaultHELO(addr.Address)
	}
	return sc, nil
}

func defaultHELO(emailAddr string) string {
	if host, err := os.Hostname(); err == nil {
		host = strings.TrimSpace(host)
		if isValidFQDN(host) {
			return host
		}
	}
	if domain := emailDomain(emailAddr); isValidFQDN(domain) {
		return domain
	}
	return "localhost.localdomain"
}

func extractMessageIDDomain(rawEmail string) string {
	addr, err := mail.ParseAddress(strings.TrimSpace(rawEmail))
	if err == nil {
		if domain := emailDomain(addr.Address); isValidFQDN(domain) {
			return domain
		}
	}
	return "gomail-api.local"
}

func emailDomain(addr string) string {
	_, domain, ok := strings.Cut(addr, "@")
	if !ok {
		return ""
	}
	return strings.TrimSpace(domain)
}

func isValidFQDN(host string) bool {
	if host == "" || len(host) > 255 || hasControl(host) || strings.ContainsAny(host, " \t[]") {
		return false
	}
	if !strings.Contains(host, ".") || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	return true
}

func hasControl(v string) bool {
	return strings.IndexFunc(v, unicode.IsControl) >= 0
}
