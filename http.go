package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"
)

type statusResponse struct {
	Status     string        `json:"status"`
	Version    string        `json:"version"`
	Uptime     string        `json:"uptime"`
	Goroutines int           `json:"goroutines"`
	Queue      queueStats    `json:"queue"`
	Delivery   deliveryStats `json:"delivery"`
}

type deliveryStats struct {
	Accepted  uint64 `json:"accepted"`
	Sent      uint64 `json:"sent"`
	Failed    uint64 `json:"failed"`
	Retries   uint64 `json:"retries"`
	Discarded uint64 `json:"discarded"`
}

func (s *service) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /{$}", s.handleSend)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("GET /readyz", s.handleReady)
	mux.HandleFunc("GET /status", s.handleStatus)
	return mux
}

func (s *service) handleReady(w http.ResponseWriter, _ *http.Request) {
	if s.queue.isClosed() {
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok"))
}

func (s *service) handleStatus(w http.ResponseWriter, _ *http.Request) {
	resp := statusResponse{
		Status:     "ok",
		Version:    Version,
		Uptime:     time.Since(s.started).Round(time.Second).String(),
		Goroutines: runtime.NumGoroutine(),
		Queue:      s.queue.stats(),
		Delivery: deliveryStats{
			Accepted: s.metrics.accepted.Load(), Sent: s.metrics.sent.Load(),
			Failed: s.metrics.failed.Load(), Retries: s.metrics.retries.Load(),
			Discarded: s.metrics.discarded.Load(),
		},
	}
	if s.queue.isClosed() {
		resp.Status = "stopping"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *service) handleSend(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxBodyLength)
	group, subject, content, err := parseSendRequest(r)
	if err != nil {
		http.Error(w, "request too large or invalid", http.StatusBadRequest)
		return
	}

	group = strings.TrimSpace(group)
	if group == "" || len(group) > MaxHeaderLength || hasControl(group) {
		http.Error(w, "invalid target_group", http.StatusBadRequest)
		return
	}
	subject = sanitizeSubject(subject)
	if subject == "" {
		http.Error(w, "subject is required", http.StatusBadRequest)
		return
	}
	content = strings.ToValidUTF8(content, "\uFFFD")

	recipients, ok := s.cfg.groups[group]
	if !ok {
		http.Error(w, "group not found", http.StatusNotFound)
		return
	}

	t := &task{
		ID:         rand.Text() + "@" + s.cfg.messageIDDomain,
		Group:      group,
		Recipients: recipients,
		Pending:    slices.Clone(recipients),
		Subject:    subject,
		Body:       content,
		CreatedAt:  time.Now(),
	}
	if err := s.submit(r.Context(), t); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			http.Error(w, err.Error(), http.StatusRequestTimeout)
			return
		}
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("X-Message-ID", t.ID)
	_, _ = w.Write([]byte("queued"))
}

func parseSendRequest(r *http.Request) (group, subject, content string, err error) {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if mediaType, _, merr := mime.ParseMediaType(ct); merr == nil && mediaType == "application/json" {
			var payload struct {
				TargetGroup string `json:"target_group"`
				Subject     string `json:"subject"`
				Content     string `json:"content"`
			}
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&payload); err != nil {
				return "", "", "", err
			}
			if err := dec.Decode(new(any)); err != io.EOF {
				return "", "", "", errors.New("unexpected trailing JSON data")
			}
			return payload.TargetGroup, payload.Subject, payload.Content, nil
		}
	}

	// ParseMultipartForm 对非 multipart 请求会丢弃 ParseForm 的错误，需先单独解析。
	err = r.ParseForm()
	if err == nil {
		if err = r.ParseMultipartForm(MaxBodyLength); errors.Is(err, http.ErrNotMultipart) {
			err = nil
		}
	}
	if err != nil {
		return "", "", "", err
	}
	return r.FormValue("target_group"), r.FormValue("subject"), r.FormValue("content"), nil
}

// sanitizeSubject 修复无效 UTF-8、移除非空白控制字符并折叠换行/制表符为单空格，超长按 UTF-8 边界截断。
func sanitizeSubject(raw string) string {
	cleaned := strings.ToValidUTF8(raw, "\uFFFD")
	cleaned = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, cleaned)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	return truncateUTF8(cleaned, MaxHeaderLength)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	limit := maxBytes - len(ellipsis)
	cut := 0
	for i := range s {
		if i > limit {
			break
		}
		cut = i
	}
	return s[:cut] + ellipsis
}
