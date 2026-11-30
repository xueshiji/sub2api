package service

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

// ErrSlotWaitQueueFull 表示进程内并发槽等待队列已达到允许的最大深度。
var ErrSlotWaitQueueFull = errors.New("slot wait queue full")

// ErrSlotWaiterClosed 表示等待者已被关闭（超时、取消或已结束），不能再尝试抢槽。
var ErrSlotWaiterClosed = errors.New("slot waiter closed")

const (
	// SlotTypeAccount / SlotTypeUser 是进程内等待队列的槽位类型。
	SlotTypeAccount = "account"
	SlotTypeUser    = "user"

	// 队列内没有 release 通知时的兜底重试间隔，覆盖 live 租约/TTL 等外部容量变化。
	slotQueueRetryInterval = time.Second

	// WebSocket 每轮 turn 的短等待上限；Live 建连的短等待上限。
	WebSocketSlotWaitTimeout = 3 * time.Second
	LiveSlotWaitTimeout      = 5 * time.Second
)

type slotQueueKey struct {
	slotType string
	id       int64
}

// SlotWaiter 是进程内 FIFO 队列中的一个等待者。requestID 在整个等待期间保持不变，
// 每次抢槽都复用它，使迟到的清理只影响本次尝试。
type SlotWaiter struct {
	requestID string
	slotType  string
	slotID    int64
	queue     *slotWaitQueue
	grantCh   chan struct{}

	granted bool
	closed  bool
}

// ID 返回该等待者用于 Redis 槽位的稳定 requestID。
func (w *SlotWaiter) ID() string {
	if w == nil {
		return ""
	}
	return w.requestID
}

// GrantCh 在轮到该等待者抢槽时收到一个信号。
func (w *SlotWaiter) GrantCh() <-chan struct{} {
	if w == nil {
		return nil
	}
	return w.grantCh
}

// Granted 报告该等待者当前是否持有 turn。
func (w *SlotWaiter) Granted() bool {
	if w == nil || w.queue == nil {
		return false
	}
	w.queue.mu.Lock()
	defer w.queue.mu.Unlock()
	return w.granted && !w.closed
}

type slotAcquireFunc func(ctx context.Context, requestID string) (bool, error)

type slotWaitQueue struct {
	mu            sync.Mutex
	waiters       []*SlotWaiter
	granted       *SlotWaiter
	trying        int
	released      bool
	retry         *time.Timer
	retryInterval time.Duration
}

func (q *slotWaitQueue) depthLocked() int {
	return len(q.waiters)
}

func (q *slotWaitQueue) grantLocked() {
	if q.granted != nil || q.trying > 0 || len(q.waiters) == 0 {
		return
	}
	waiter := q.waiters[0]
	if waiter.closed {
		return
	}
	q.granted = waiter
	waiter.granted = true
	q.released = false
	select {
	case waiter.grantCh <- struct{}{}:
	default:
	}
	q.stopRetryLocked()
}

func (q *slotWaitQueue) stopRetryLocked() {
	if q.retry == nil {
		return
	}
	q.retry.Stop()
	q.retry = nil
}

func (q *slotWaitQueue) armRetryLocked() {
	if q.retry != nil || len(q.waiters) == 0 {
		return
	}
	interval := q.retryInterval
	if interval <= 0 {
		interval = slotQueueRetryInterval
	}
	q.retry = time.AfterFunc(interval, q.onRetry)
}

func (q *slotWaitQueue) onRetry() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.retry = nil
	if len(q.waiters) == 0 {
		q.released = false
		return
	}
	if q.granted != nil || q.trying > 0 {
		return
	}
	q.grantLocked()
}

func (q *slotWaitQueue) removeLocked(target *SlotWaiter) {
	for i, waiter := range q.waiters {
		if waiter == target {
			q.waiters = append(q.waiters[:i], q.waiters[i+1:]...)
			return
		}
	}
}

// Close 把等待者移出队列；对已关闭或已成功出队的等待者是空操作。
func (q *slotWaitQueue) Close(waiter *SlotWaiter) {
	if q == nil || waiter == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if waiter.closed {
		return
	}
	if q.granted == waiter {
		q.granted = nil
	}
	waiter.granted = false
	waiter.closed = true
	q.removeLocked(waiter)
	q.grantLocked()
	if len(q.waiters) == 0 {
		q.released = false
		q.stopRetryLocked()
	}
}

// AcquireTurn 在等待者持有 turn 时执行一次 Redis 抢槽。
// 返回 (false, nil) 表示本次尝试未拿到槽位但等待者仍保留在队列中。
func (q *slotWaitQueue) AcquireTurn(ctx context.Context, waiter *SlotWaiter, acquire slotAcquireFunc) (bool, error) {
	q.mu.Lock()
	if waiter.closed {
		q.mu.Unlock()
		return false, ErrSlotWaiterClosed
	}
	if q.granted != waiter {
		q.mu.Unlock()
		return false, nil
	}
	q.mu.Unlock()

	var acquired bool
	err := ctx.Err()
	if err == nil {
		acquired, err = acquire(ctx, waiter.requestID)
		if err == nil {
			err = ctx.Err()
		}
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if waiter.closed {
		if q.granted == waiter {
			q.granted = nil
			waiter.granted = false
			q.grantLocked()
		}
		return false, ErrSlotWaiterClosed
	}
	if q.granted == waiter {
		q.granted = nil
	}
	waiter.granted = false
	switch {
	case err != nil:
		q.removeLocked(waiter)
		waiter.closed = true
		q.grantLocked()
		if len(q.waiters) == 0 {
			q.released = false
			q.stopRetryLocked()
		}
		return false, err
	case acquired:
		q.removeLocked(waiter)
		waiter.closed = true
		q.grantLocked()
		if len(q.waiters) == 0 {
			q.released = false
			q.stopRetryLocked()
		}
		return true, nil
	default:
		if q.released {
			q.grantLocked()
		} else {
			q.armRetryLocked()
		}
		return false, nil
	}
}

// SlotWaitQueueRegistry 按 (slotType, id) 维护进程内 FIFO 队列。
type SlotWaitQueueRegistry struct {
	mu            sync.Mutex
	queues        map[slotQueueKey]*slotWaitQueue
	retryInterval time.Duration
}

func newSlotWaitQueueRegistry() *SlotWaitQueueRegistry {
	return &SlotWaitQueueRegistry{
		queues:        make(map[slotQueueKey]*slotWaitQueue),
		retryInterval: slotQueueRetryInterval,
	}
}

func (r *SlotWaitQueueRegistry) queueFor(key slotQueueKey) *slotWaitQueue {
	r.mu.Lock()
	defer r.mu.Unlock()
	if queue, ok := r.queues[key]; ok {
		return queue
	}
	queue := &slotWaitQueue{retryInterval: r.retryInterval}
	if queue.retryInterval <= 0 {
		queue.retryInterval = slotQueueRetryInterval
	}
	r.queues[key] = queue
	return queue
}

func (r *SlotWaitQueueRegistry) lookup(key slotQueueKey) *slotWaitQueue {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.queues[key]
}

// QueueDepth 返回队列深度，队首持有 turn 时同样计入。
func (r *SlotWaitQueueRegistry) QueueDepth(slotType string, id int64) int {
	if r == nil {
		return 0
	}
	queue := r.lookup(slotQueueKey{slotType: slotType, id: id})
	if queue == nil {
		return 0
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	return queue.depthLocked()
}

// Enqueue 把等待者追加到队尾；达到 overflowMaxWaiting 时返回 ErrSlotWaitQueueFull。
// maxWaiting 是常规排队上限，超过后仍可继续入队直到 overflowMaxWaiting。
func (r *SlotWaitQueueRegistry) Enqueue(slotType string, id int64, maxWaiting, overflowMaxWaiting int) (*SlotWaiter, error) {
	if slotType == "" {
		slotType = SlotTypeAccount
	}
	limit := overflowMaxWaiting
	if limit <= 0 {
		limit = maxWaiting
	}
	queue := r.queueFor(slotQueueKey{slotType: slotType, id: id})
	queue.mu.Lock()
	defer queue.mu.Unlock()
	depth := queue.depthLocked()
	if limit > 0 && depth >= limit {
		logger.L().Debug("concurrency.slot_wait_queue_full",
			zap.String("slot_type", slotType),
			zap.Int64("slot_id", id),
			zap.Int("depth", depth),
			zap.Int("limit", limit),
		)
		return nil, ErrSlotWaitQueueFull
	}
	if maxWaiting > 0 && overflowMaxWaiting > maxWaiting && depth >= maxWaiting {
		logger.L().Debug("concurrency.slot_wait_queue_overflow",
			zap.String("slot_type", slotType),
			zap.Int64("slot_id", id),
			zap.Int("depth", depth),
			zap.Int("max_waiting", maxWaiting),
			zap.Int("overflow_limit", overflowMaxWaiting),
		)
	}
	waiter := &SlotWaiter{
		requestID: generateRequestID(),
		slotType:  slotType,
		slotID:    id,
		queue:     queue,
		grantCh:   make(chan struct{}, 1),
	}
	queue.waiters = append(queue.waiters, waiter)
	queue.grantLocked()
	return waiter, nil
}

// BeginTry 标记一次直接抢槽。队列非空或已有 turn 时返回 false。
func (q *slotWaitQueue) BeginTry() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.waiters) > 0 || q.granted != nil {
		return false
	}
	q.trying++
	return true
}

// EndTry 结束一次直接抢槽，并在没有其他直接抢槽时把 turn 交给队首。
func (q *slotWaitQueue) EndTry() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.trying > 0 {
		q.trying--
	}
	if q.trying == 0 {
		q.grantLocked()
	}
	if len(q.waiters) == 0 {
		q.stopRetryLocked()
	}
}

// NotifyReleased 在槽位释放后唤醒队首。
func (q *slotWaitQueue) NotifyReleased() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.waiters) == 0 {
		return
	}
	q.released = true
	if q.granted == nil && q.trying == 0 {
		q.grantLocked()
	}
}
