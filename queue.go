package main

import (
	"context"
	"errors"
	"net/mail"
	"slices"
	"sync"
	"time"
)

var (
	errQueueFull   = errors.New("queue full")
	errQueueClosed = errors.New("service shutting down")
)

type task struct {
	ID         string
	Group      string
	Recipients []*mail.Address // 原始收件组，仅用于生成邮件 To 头
	Pending    []*mail.Address // 尚未送达的收件人列表，随部分投递成功逐步缩减
	Subject    string
	Body       string
	CreatedAt  time.Time
	Attempts   int // 仅由当前持有任务的 worker 修改
}

// queue 是有界内存队列。容量统计所有未完成任务：排队、发送中和等待重试，
// 因此 ready 中的任务数不会超过容量，持锁写入 ready 不会阻塞。
type queue struct {
	mu       sync.Mutex
	capacity int
	pending  int
	closed   bool
	waiting  int
	ready    chan *task
	space    chan struct{} // 容量 1 的信号通道，用于在 done 后唤醒阻塞等待入队的请求
	closedCh chan struct{} // close 时关闭，唤醒所有等待入队的请求
	drained  chan struct{} // 关闭后 pending 归零时关闭
}

type queueStats struct {
	Pending  int `json:"pending"`
	Ready    int `json:"ready"`
	Waiting  int `json:"retry_waiting"`
	InFlight int `json:"in_flight"`
	Capacity int `json:"capacity"`
}

func newQueue(capacity int) *queue {
	return &queue{
		capacity: capacity,
		ready:    make(chan *task, capacity),
		space:    make(chan struct{}, 1),
		closedCh: make(chan struct{}),
		drained:  make(chan struct{}),
	}
}

func (q *queue) push(ctx context.Context, t *task, wait time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(t.Pending) == 0 && len(t.Recipients) > 0 {
		t.Pending = slices.Clone(t.Recipients)
	}

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return errQueueClosed
	}
	if q.pending < q.capacity {
		q.pending++
		q.ready <- t
		if q.pending < q.capacity {
			q.signalSpaceLocked()
		}
		q.mu.Unlock()
		return nil
	}
	q.mu.Unlock()

	if wait <= 0 {
		return errQueueFull
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-q.closedCh:
			return errQueueClosed
		case <-timer.C:
			return errQueueFull
		case <-q.space:
			q.mu.Lock()
			if q.closed {
				q.mu.Unlock()
				return errQueueClosed
			}
			if q.pending < q.capacity {
				q.pending++
				q.ready <- t
				if q.pending < q.capacity {
					q.signalSpaceLocked()
				}
				q.mu.Unlock()
				return nil
			}
			q.mu.Unlock()
		}
	}
}

func (q *queue) signalSpaceLocked() {
	select {
	case q.space <- struct{}{}:
	default:
	}
}

// retryAfter 将发送中的任务延迟放回队列，等待期间不占用 worker。
func (q *queue) retryAfter(t *task, delay time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waiting++
	time.AfterFunc(delay, func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.waiting--
		q.ready <- t
	})
}

// done 标记任务最终完成（成功或放弃）。
func (q *queue) done() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pending--
	if q.closed && q.pending == 0 {
		close(q.drained)
	}
	if !q.closed && q.pending < q.capacity {
		q.signalSpaceLocked()
	}
}

// close 拒绝新任务；已接收的任务（含等待重试）继续处理。
func (q *queue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.closed = true
	close(q.closedCh)
	if q.pending == 0 {
		close(q.drained)
	}
}

func (q *queue) isClosed() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.closed
}

func (q *queue) stats() queueStats {
	q.mu.Lock()
	defer q.mu.Unlock()
	s := queueStats{Pending: q.pending, Ready: len(q.ready), Waiting: q.waiting, Capacity: q.capacity}
	s.InFlight = s.Pending - s.Ready - s.Waiting
	return s
}
