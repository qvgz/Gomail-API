package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func serveTest(handler http.Handler, method, target string, form url.Values) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, target, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestHTTPValidationAndQueue(t *testing.T) {
	s := newService(testSettings(t, func(c *Config) { c.QueueCapacity = ptr(1) }), slog.New(slog.DiscardHandler))
	s.enqueueWait = 0 // 本测试直接验证队列满快速返回 503
	handler := s.routes()
	valid := url.Values{"target_group": {"it"}, "subject": {"test"}, "content": {"body"}}
	with := func(key, value string) url.Values {
		form := url.Values{}
		for k, v := range valid {
			form[k] = v
		}
		form.Set(key, value)
		return form
	}
	tests := []struct {
		form   url.Values
		status int
	}{
		{url.Values{}, 400},
		{with("target_group", "missing"), 404},
		{with("subject", "\t"), 400},
		{with("subject", " "), 400},
		{with("subject", "\x00\x07"), 400},
		{with("content", strings.Repeat("x", MaxBodyLength)), 400},
		{with("content", ""), 200}, // 允许无正文告警通知
		{valid, 503},
	}
	for i, test := range tests {
		rec := serveTest(handler, http.MethodPost, "/", test.form)
		if rec.Code != test.status {
			t.Fatalf("case %d: got %d want %d: %s", i, rec.Code, test.status, rec.Body.String())
		}
		if rec.Code == 200 && (rec.Body.String() != "queued" || rec.Header().Get("X-Message-ID") == "") {
			t.Fatal("missing queue acknowledgment")
		}
	}
	if s.metrics.accepted.Load() != 1 {
		t.Fatal("rejected requests counted as accepted")
	}
	queued := <-s.queue.ready
	if !strings.HasSuffix(queued.ID, "@example.com") || queued.CreatedAt.IsZero() ||
		queued.Recipients[0].Address != "admin@example.com" || len(queued.Pending) != 1 {
		t.Fatalf("invalid queued task: %+v", queued)
	}

	var status statusResponse
	if err := json.Unmarshal(serveTest(handler, http.MethodGet, "/status", nil).Body.Bytes(), &status); err != nil ||
		status.Delivery.Accepted != 1 || status.Queue.Pending != 1 || status.Queue.InFlight != 1 {
		t.Fatalf("status: %v %+v", err, status)
	}
	for target, code := range map[string]int{"/healthz": 200, "/readyz": 200, "/other": 404} {
		if got := serveTest(handler, http.MethodGet, target, nil).Code; got != code {
			t.Fatalf("GET %s = %d, want %d", target, got, code)
		}
	}
	if got := serveTest(handler, http.MethodPost, "/alerts", valid).Code; got != 404 {
		t.Fatalf("POST to unknown path = %d", got)
	}
	if got := serveTest(handler, http.MethodGet, "/", nil).Code; got != 405 {
		t.Fatalf("GET / = %d", got)
	}

	s.queue.close()
	if got := serveTest(handler, http.MethodGet, "/readyz", nil).Code; got != 503 {
		t.Fatal("stopping instance is ready")
	}
	if got := serveTest(handler, http.MethodPost, "/", valid).Code; got != 503 {
		t.Fatal("stopping instance accepts work")
	}
}

func TestHTTPJSONAndSanitization(t *testing.T) {
	s := newService(testSettings(t, func(c *Config) { c.QueueCapacity = ptr(10) }), slog.New(slog.DiscardHandler))
	handler := s.routes()

	// 1. 合法 JSON 请求（含空正文、换行主题和超长中文主题）。
	longCN := strings.Repeat("告警", 400) // 2400 bytes
	payload, _ := json.Marshal(map[string]any{
		"target_group": " it ",
		"subject":      "标题\r\nBcc: evil@example.com\t\x00" + longCN,
		"content":      "正文\xff非法字节",
	})
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("json request failed: %d %s", rec.Code, rec.Body.String())
	}
	queued := <-s.queue.ready
	if strings.ContainsAny(queued.Subject, "\r\n\t\x00") || len(queued.Subject) > MaxHeaderLength ||
		!strings.HasSuffix(queued.Subject, "...") || !utf8.ValidString(queued.Subject) ||
		!strings.HasPrefix(queued.Subject, "标题 Bcc: evil@example.com ") {
		t.Fatalf("subject not safely sanitized/truncated: len=%d valid=%v subj=%q",
			len(queued.Subject), utf8.ValidString(queued.Subject), queued.Subject[:min(60, len(queued.Subject))])
	}
	if !utf8.ValidString(queued.Body) || !strings.Contains(queued.Body, "\uFFFD") {
		t.Fatalf("body UTF-8 not repaired: %q", queued.Body)
	}
	s.queue.done()

	// 2. 省略 content 的合法 JSON 请求。
	reqOmitContent := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"target_group":"it","subject":"only-subject"}`))
	reqOmitContent.Header.Set("Content-Type", "application/json")
	recOmit := httptest.NewRecorder()
	handler.ServeHTTP(recOmit, reqOmitContent)
	if recOmit.Code != http.StatusOK {
		t.Fatalf("json without content failed: %d %s", recOmit.Code, recOmit.Body.String())
	}
	<-s.queue.ready
	s.queue.done()

	// 3. 未知字段或非法 JSON 必须返回 400（防字段拼错静默丢正文）。
	for _, bad := range []string{
		`{invalid`,
		`{"target_group":"it","subject":"x","body":"typo"}`,
		`{"target_group":"it","subject":"x"} {"extra":1}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(bad))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad json %q got %d, want 400", bad, rec.Code)
		}
	}
}

func TestHTTPBackpressureWait(t *testing.T) {
	s := newService(testSettings(t, func(c *Config) { c.QueueCapacity = ptr(1) }), slog.New(slog.DiscardHandler))
	s.enqueueWait = time.Second
	handler := s.routes()

	form := url.Values{"target_group": {"it"}, "subject": {"first"}, "content": {"body"}}
	if rec := serveTest(handler, http.MethodPost, "/", form); rec.Code != http.StatusOK {
		t.Fatalf("first push failed: %d", rec.Code)
	}

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- serveTest(handler, http.MethodPost, "/", url.Values{"target_group": {"it"}, "subject": {"second"}, "content": {"body"}})
	}()

	time.Sleep(50 * time.Millisecond)
	<-s.queue.ready
	s.queue.done()

	rec := <-done
	if rec.Code != http.StatusOK {
		t.Fatalf("backpressure request got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHTTPMultipartForm(t *testing.T) {
	s := newService(testSettings(t, nil), slog.New(slog.DiscardHandler))
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for k, v := range map[string]string{"target_group": "it", "subject": "test", "content": "body"} {
		_ = writer.WriteField(k, v)
	}
	_ = writer.Close()
	req := httptest.NewRequest(http.MethodPost, "/", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("multipart form: %d %s", rec.Code, rec.Body.String())
	}
}

func TestConcurrentHTTPToSMTPDelivery(t *testing.T) {
	const requests = 64
	smtp := startTestSMTP(t, "normal")
	// 模拟服务器记录命令的通道不应限制本次并发投递吞吐。
	drainCtx, stopDrain := context.WithCancel(context.Background())
	defer stopDrain()
	go func() {
		for {
			select {
			case <-smtp.commands:
			case <-drainCtx.Done():
				return
			}
		}
	}()
	cfg := testSettings(t, func(c *Config) {
		c.PrimarySMTP = smtp.config
		c.QueueCapacity = ptr(requests)
		c.WorkerCount = ptr(4)
	})
	s := newService(cfg, slog.New(slog.DiscardHandler))
	if err := s.start(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.routes())
	defer server.Close()
	client := server.Client()
	client.Timeout = 3 * time.Second

	var mu sync.Mutex
	expected := make(map[string]bool, requests)
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			for index := worker; index < requests; index += 8 {
				resp, err := client.PostForm(server.URL+"/", url.Values{
					"target_group": {"it"}, "subject": {fmt.Sprintf("message-%d", index)}, "content": {"mail body"},
				})
				if err != nil {
					t.Error(err)
					continue
				}
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				id := resp.Header.Get("X-Message-ID")
				if err != nil || resp.StatusCode != http.StatusOK || string(body) != "queued" || id == "" {
					t.Errorf("request %d: status=%d error=%v", index, resp.StatusCode, err)
					continue
				}
				mu.Lock()
				if expected[id] {
					t.Error("repeated acknowledgment ID")
				}
				expected[id] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.drain(ctx); err != nil {
		t.Fatal(err)
	}
	if len(expected) != requests || s.metrics.sent.Load() != requests || s.metrics.failed.Load() != 0 || s.queue.stats().Pending != 0 {
		t.Fatalf("acknowledged=%d sent=%d failed=%d", len(expected), s.metrics.sent.Load(), s.metrics.failed.Load())
	}
	for range requests {
		select {
		case data := <-smtp.messages:
			message, err := mail.ReadMessage(strings.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			id := strings.Trim(message.Header.Get("Message-ID"), "<>")
			if !expected[id] {
				t.Fatal("unexpected or duplicate SMTP message")
			}
			delete(expected, id)
		default:
			t.Fatal("acknowledged task was not delivered")
		}
	}
}

// 表单解析错误不得被忽略：超大或非法编码的请求体必须拒绝，不能退回使用查询参数或部分字段。
func TestHTTPRejectsInvalidFormBody(t *testing.T) {
	s := newService(testSettings(t, nil), slog.New(slog.DiscardHandler))
	handler := s.routes()
	for name, body := range map[string]string{
		"too large":  "content=" + strings.Repeat("x", MaxBodyLength),
		"bad escape": "target_group=it&subject=test&content=body&x=%zz",
	} {
		req := httptest.NewRequest(http.MethodPost, "/?target_group=it&subject=test&content=body", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", name, rec.Code)
		}
	}
	if s.metrics.accepted.Load() != 0 {
		t.Fatal("invalid request was queued")
	}
}
