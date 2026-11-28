package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type fakeDeliverer func(context.Context, *task) error

func (f fakeDeliverer) send(ctx context.Context, t *task) error { return f(ctx, t) }
func (fakeDeliverer) closeConns()                               {}

func testService(t *testing.T, cfg *settings, send fakeDeliverer) *service {
	t.Helper()
	s := newService(cfg, slog.New(slog.DiscardHandler))
	s.newDeliverer = func() (deliverer, error) { return send, nil }
	if err := s.start(); err != nil {
		t.Fatal(err)
	}
	return s
}

func submitTest(t *testing.T, s *service, id string) {
	t.Helper()
	if err := s.submit(context.Background(), &task{
		ID:         id,
		Recipients: []*mail.Address{{Address: "admin@example.com"}},
		CreatedAt:  time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

func drainTest(t *testing.T, s *service, timeout time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return s.drain(ctx)
}

func TestDefaultRetryDelayExponentialAndBounded(t *testing.T) {
	bases := []time.Duration{
		5 * time.Second,
		10 * time.Second,
		20 * time.Second,
		40 * time.Second,
		80 * time.Second,
		160 * time.Second,
		300 * time.Second,
		300 * time.Second,
	}
	for i, base := range bases {
		attempt := i + 1
		minWant := time.Duration(float64(base) * 0.8)
		maxWant := time.Duration(float64(base) * 1.2)
		for range 20 {
			got := defaultRetryDelay(attempt)
			if got < minWant || got > maxWant {
				t.Fatalf("attempt %d: delay %v outside [%v, %v]", attempt, got, minWant, maxWant)
			}
		}
	}
}

func TestRetryExponentialBackoffEvenWithZeroRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testSettings(t, func(c *Config) {
			c.WorkerCount = ptr(1)
			c.MaxRetries = ptr(3)
			c.RateLimitInterval = ptr(0.0) // 不限速时依然必须按指数退避重试
		})
		start := time.Now()
		var offsets []time.Duration
		s := testService(t, cfg, func(context.Context, *task) error {
			offsets = append(offsets, time.Since(start))
			if len(offsets) <= 3 {
				return errors.New("smtp unavailable")
			}
			return nil
		})
		// 使用无抖动倍增便于精确断言时序。
		s.retryDelay = func(attempt int) time.Duration {
			return RetryBaseDelay << (attempt - 1)
		}
		submitTest(t, s, "a")
		time.Sleep(time.Minute)
		if err := drainTest(t, s, time.Second); err != nil {
			t.Fatal(err)
		}
		// 0s, +5s (5s), +10s (15s), +20s (35s)
		want := []time.Duration{0, 5 * time.Second, 15 * time.Second, 35 * time.Second}
		if len(offsets) != len(want) {
			t.Fatalf("attempts at %v, want %v", offsets, want)
		}
		for i := range want {
			if offsets[i] != want[i] {
				t.Fatalf("attempts at %v, want %v", offsets, want)
			}
		}
		if s.metrics.sent.Load() != 1 || s.metrics.retries.Load() != 3 || s.metrics.failed.Load() != 0 {
			t.Fatal("unexpected metrics")
		}
	})
}

func TestMaxRetriesGivesUp(t *testing.T) {
	for _, retries := range []int{0, 2} {
		t.Run(fmt.Sprint(retries), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testSettings(t, func(c *Config) { c.WorkerCount = ptr(1); c.MaxRetries = ptr(retries) })
				attempts := 0
				s := testService(t, cfg, func(context.Context, *task) error { attempts++; return errors.New("rejected") })
				s.retryDelay = func(int) time.Duration { return time.Second }
				submitTest(t, s, "a")
				time.Sleep(time.Minute)
				if err := drainTest(t, s, time.Second); err != nil {
					t.Fatal(err)
				}
				if attempts != retries+1 || s.metrics.retries.Load() != uint64(retries) ||
					s.metrics.failed.Load() != 1 || s.queue.stats().Pending != 0 {
					t.Fatalf("attempts=%d retries=%d failed=%d", attempts, s.metrics.retries.Load(), s.metrics.failed.Load())
				}
			})
		})
	}
}

func TestRetryWaitDoesNotBlockWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testSettings(t, func(c *Config) { c.WorkerCount = ptr(1); c.MaxRetries = ptr(2) })
		sentAt := map[string]time.Duration{}
		start := time.Now()
		s := testService(t, cfg, func(_ context.Context, item *task) error {
			if item.ID == "failing" {
				return errors.New("unavailable")
			}
			sentAt[item.ID] = time.Since(start)
			return nil
		})
		s.retryDelay = func(int) time.Duration { return time.Second }
		submitTest(t, s, "failing")
		submitTest(t, s, "ok")
		synctest.Wait()
		if at, ok := sentAt["ok"]; !ok || at != 0 {
			t.Fatal("worker blocked by retry wait")
		}
		if err := drainTest(t, s, time.Hour); err != nil {
			t.Fatal(err)
		}
		if s.metrics.failed.Load() != 1 || s.metrics.sent.Load() != 1 {
			t.Fatal("unexpected metrics")
		}
	})
}

func TestDrainDeadlineDiscardsUnfinished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testSettings(t, func(c *Config) { c.WorkerCount = ptr(1) })
		s := testService(t, cfg, func(ctx context.Context, _ *task) error {
			<-ctx.Done()
			return ctx.Err()
		})
		for _, id := range []string{"a", "b", "c"} {
			submitTest(t, s, id)
		}
		synctest.Wait()
		start := time.Now()
		err := drainTest(t, s, time.Second)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Fatalf("drain: %v after %v", err, time.Since(start))
		}
		if s.metrics.discarded.Load() != 3 || s.metrics.failed.Load() != 0 || s.metrics.retries.Load() != 0 {
			t.Fatalf("discarded=%d failed=%d", s.metrics.discarded.Load(), s.metrics.failed.Load())
		}
	})
}

func TestPerServerLimiterAndFractionalRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testSettings(t, func(c *Config) {
			c.WorkerCount = ptr(3)
			c.RateLimitInterval = ptr(0.2)
			backup := c.PrimarySMTP
			backup.RateLimitInterval = ptr(0.35)
			c.BackupSMTP = &backup
		})
		primaryShared := newServerShared(cfg.primaryInterval)
		backupShared := newServerShared(cfg.backupInterval)

		start := time.Now()
		var mu sync.Mutex
		var primaryOffsets, backupOffsets []time.Duration
		s := newService(cfg, slog.New(slog.DiscardHandler))
		s.newDeliverer = func() (deliverer, error) {
			return fakeDeliverer(func(ctx context.Context, item *task) error {
				if item.Group == "backup" {
					if err := backupShared.limiter.wait(ctx); err != nil {
						return err
					}
					mu.Lock()
					backupOffsets = append(backupOffsets, time.Since(start))
					mu.Unlock()
					return nil
				}
				if err := primaryShared.limiter.wait(ctx); err != nil {
					return err
				}
				mu.Lock()
				primaryOffsets = append(primaryOffsets, time.Since(start))
				mu.Unlock()
				return nil
			}), nil
		}
		if err := s.start(); err != nil {
			t.Fatal(err)
		}
		for _, g := range []string{"primary", "primary", "primary", "backup", "backup"} {
			if err := s.submit(context.Background(), &task{
				ID:         g,
				Group:      g,
				Recipients: []*mail.Address{{Address: "admin@example.com"}},
				CreatedAt:  time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := drainTest(t, s, time.Minute); err != nil {
			t.Fatal(err)
		}
		wantP := []time.Duration{0, 200 * time.Millisecond, 400 * time.Millisecond}
		wantB := []time.Duration{0, 350 * time.Millisecond}
		if len(primaryOffsets) != 3 || len(backupOffsets) != 2 {
			t.Fatalf("primary=%v backup=%v", primaryOffsets, backupOffsets)
		}
		for i := range wantP {
			if primaryOffsets[i] != wantP[i] {
				t.Fatalf("primary=%v want=%v", primaryOffsets, wantP)
			}
		}
		for i := range wantB {
			if backupOffsets[i] != wantB[i] {
				t.Fatalf("backup=%v want=%v", backupOffsets, wantB)
			}
		}
	})
}

func TestDeliveryPanicIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testSettings(t, func(c *Config) { c.WorkerCount = ptr(1) })
		attempts := 0
		s := testService(t, cfg, func(context.Context, *task) error {
			attempts++
			if attempts == 1 {
				panic("boom")
			}
			return nil
		})
		s.retryDelay = func(int) time.Duration { return time.Second }
		submitTest(t, s, "a")
		time.Sleep(time.Minute)
		if err := drainTest(t, s, time.Second); err != nil {
			t.Fatal(err)
		}
		if attempts != 2 || s.metrics.sent.Load() != 1 {
			t.Fatal("panic was not recovered and retried")
		}
	})
}
