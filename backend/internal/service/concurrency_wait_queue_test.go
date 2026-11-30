//go:build unit

package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// queueTestSlotCache 是可动态调整容量的并发槽桩，记录每次抢槽顺序与释放的 requestID。
type queueTestSlotCache struct {
	stubConcurrencyCacheForTest

	mu             sync.Mutex
	capacity       int
	slots          map[string]bool
	attemptOrder   []string
	releasedIDs    []string
	acquireErr     error
	acquireErrAdds bool
	releaseErr     error
}

func (c *queueTestSlotCache) setCapacity(capacity int) {
	c.mu.Lock()
	c.capacity = capacity
	c.mu.Unlock()
}

func (c *queueTestSlotCache) acquire(requestID string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attemptOrder = append(c.attemptOrder, requestID)
	if c.slots == nil {
		c.slots = make(map[string]bool)
	}
	if c.acquireErr != nil {
		if c.acquireErrAdds {
			c.slots[requestID] = true
		}
		return false, c.acquireErr
	}
	if c.slots[requestID] {
		return true, nil
	}
	if len(c.slots) >= c.capacity {
		return false, nil
	}
	c.slots[requestID] = true
	return true, nil
}

func (c *queueTestSlotCache) release(requestID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.slots, requestID)
	c.releasedIDs = append(c.releasedIDs, requestID)
	return c.releaseErr
}

func (c *queueTestSlotCache) AcquireAccountSlot(_ context.Context, _ int64, _ int, requestID string) (bool, error) {
	return c.acquire(requestID)
}

func (c *queueTestSlotCache) ReleaseAccountSlot(_ context.Context, _ int64, requestID string) error {
	return c.release(requestID)
}

func (c *queueTestSlotCache) AcquireUserSlot(_ context.Context, _ int64, _ int, requestID string) (bool, error) {
	return c.acquire(requestID)
}

func (c *queueTestSlotCache) ReleaseUserSlot(_ context.Context, _ int64, requestID string) error {
	return c.release(requestID)
}

func (c *queueTestSlotCache) releasedRequestIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.releasedIDs...)
}

func (c *queueTestSlotCache) acquiredRequestIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := make([]string, 0, len(c.slots))
	for id := range c.slots {
		ids = append(ids, id)
	}
	return ids
}

func newQueueTestService(cache *queueTestSlotCache) *ConcurrencyService {
	svc := NewConcurrencyService(cache)
	svc.queueRegistry().retryInterval = 10 * time.Millisecond
	return svc
}

func enqueueTestWaiter(t *testing.T, svc *ConcurrencyService, slotType string, id int64, maxWaiting, overflow int) *SlotWaiter {
	t.Helper()
	waiter, err := svc.EnqueueSlotWaiter(context.Background(), slotType, id, maxWaiting, overflow)
	require.NoError(t, err)
	require.NotNil(t, waiter)
	return waiter
}

func requireGrant(t *testing.T, waiter *SlotWaiter, timeout time.Duration) {
	t.Helper()
	select {
	case <-waiter.GrantCh():
	case <-time.After(timeout):
		t.Fatal("waiter did not receive a turn")
	}
}

func requireNoGrant(t *testing.T, waiter *SlotWaiter, wait time.Duration) {
	t.Helper()
	select {
	case <-waiter.GrantCh():
		t.Fatal("waiter received an unexpected turn")
	case <-time.After(wait):
	}
}

func drainGrant(t *testing.T, waiter *SlotWaiter) {
	t.Helper()
	select {
	case <-waiter.GrantCh():
	default:
		t.Fatal("waiter should already hold a turn signal")
	}
}

func TestSlotWaitQueue_FIFOOrder(t *testing.T) {
	cache := &queueTestSlotCache{capacity: 0}
	svc := newQueueTestService(cache)
	w1 := enqueueTestWaiter(t, svc, SlotTypeAccount, 1, 10, 10)
	w2 := enqueueTestWaiter(t, svc, SlotTypeAccount, 1, 10, 10)

	require.True(t, w1.Granted())
	require.False(t, w2.Granted())
	drainGrant(t, w1)

	result, err := svc.TryAcquireWaiter(context.Background(), w1, 1)
	require.NoError(t, err)
	require.False(t, result.Acquired)
	require.Equal(t, AcquireReasonCapacityFull, result.Reason)

	cache.setCapacity(1)
	svc.NotifySlotReleased(SlotTypeAccount, 1)
	require.True(t, w1.Granted())
	requireGrant(t, w1, time.Second)
	result, err = svc.TryAcquireWaiter(context.Background(), w1, 1)
	require.NoError(t, err)
	require.True(t, result.Acquired)
	releaseW1 := result.ReleaseFunc

	require.True(t, w2.Granted(), "队首成功出队后应立即把 turn 交给下一个")
	requireGrant(t, w2, time.Second)
	result, err = svc.TryAcquireWaiter(context.Background(), w2, 1)
	require.NoError(t, err)
	require.False(t, result.Acquired)

	cache.mu.Lock()
	require.Equal(t, []string{w1.ID(), w1.ID(), w2.ID()}, cache.attemptOrder)
	cache.mu.Unlock()

	releaseW1()
	cache.setCapacity(2)
	svc.NotifySlotReleased(SlotTypeAccount, 1)
	require.True(t, w2.Granted())
	requireGrant(t, w2, time.Second)
	result, err = svc.TryAcquireWaiter(context.Background(), w2, 2)
	require.NoError(t, err)
	require.True(t, result.Acquired)
	result.ReleaseFunc()
}

func TestSlotWaitQueue_ThreeSlotsProgressInOrder(t *testing.T) {
	cache := &queueTestSlotCache{capacity: 0}
	svc := newQueueTestService(cache)
	waiters := []*SlotWaiter{
		enqueueTestWaiter(t, svc, SlotTypeAccount, 7, 10, 10),
		enqueueTestWaiter(t, svc, SlotTypeAccount, 7, 10, 10),
		enqueueTestWaiter(t, svc, SlotTypeAccount, 7, 10, 10),
	}
	drainGrant(t, waiters[0])
	result, err := svc.TryAcquireWaiter(context.Background(), waiters[0], 3)
	require.NoError(t, err)
	require.False(t, result.Acquired)

	cache.setCapacity(3)
	svc.NotifySlotReleased(SlotTypeAccount, 7)
	for i, waiter := range waiters {
		require.True(t, waiter.Granted(), "waiter %d should hold the turn", i)
		requireGrant(t, waiter, time.Second)
		result, err := svc.TryAcquireWaiter(context.Background(), waiter, 3)
		require.NoError(t, err)
		require.True(t, result.Acquired)
	}

	cache.mu.Lock()
	require.Equal(t, []string{waiters[0].ID(), waiters[0].ID(), waiters[1].ID(), waiters[2].ID()}, cache.attemptOrder)
	cache.mu.Unlock()
}

func TestSlotWaitQueue_DirectAcquireBlockedByWaiters(t *testing.T) {
	cache := &queueTestSlotCache{capacity: 1}
	svc := newQueueTestService(cache)

	result, err := svc.AcquireAccountSlot(context.Background(), 1, 1)
	require.NoError(t, err)
	require.True(t, result.Acquired)
	result.ReleaseFunc()

	waiter := enqueueTestWaiter(t, svc, SlotTypeAccount, 2, 10, 10)
	require.True(t, waiter.Granted())

	cache.mu.Lock()
	attemptsBefore := len(cache.attemptOrder)
	cache.mu.Unlock()
	result, err = svc.AcquireAccountSlot(context.Background(), 2, 1)
	require.NoError(t, err)
	require.False(t, result.Acquired)
	require.Equal(t, AcquireReasonWaiters, result.Reason)

	cache.mu.Lock()
	require.Len(t, cache.attemptOrder, attemptsBefore, "被队列挡住时不应访问 Redis")
	cache.mu.Unlock()
}

func TestSlotWaitQueue_CloseHeadAdvancesToNext(t *testing.T) {
	cache := &queueTestSlotCache{capacity: 1}
	svc := newQueueTestService(cache)
	w1 := enqueueTestWaiter(t, svc, SlotTypeAccount, 1, 10, 10)
	w2 := enqueueTestWaiter(t, svc, SlotTypeAccount, 1, 10, 10)
	drainGrant(t, w1)

	svc.CloseWaiter(w1)
	require.False(t, w1.Granted())
	require.True(t, w2.Granted())
	requireGrant(t, w2, time.Second)

	result, err := svc.TryAcquireWaiter(context.Background(), w2, 1)
	require.NoError(t, err)
	require.True(t, result.Acquired)
	result.ReleaseFunc()
}

func TestSlotWaitQueue_OverflowLimits(t *testing.T) {
	cache := &queueTestSlotCache{capacity: 0}
	svc := newQueueTestService(cache)

	for i := 0; i < 3; i++ {
		enqueueTestWaiter(t, svc, SlotTypeAccount, 1, 3, 3)
	}
	_, err := svc.EnqueueSlotWaiter(context.Background(), SlotTypeAccount, 1, 3, 3)
	require.ErrorIs(t, err, ErrSlotWaitQueueFull)

	sticky := enqueueTestWaiter(t, svc, SlotTypeAccount, 2, 3, 100)
	require.NotNil(t, sticky)
	for i := 0; i < 99; i++ {
		enqueueTestWaiter(t, svc, SlotTypeAccount, 2, 3, 100)
	}
	_, err = svc.EnqueueSlotWaiter(context.Background(), SlotTypeAccount, 2, 3, 100)
	require.ErrorIs(t, err, ErrSlotWaitQueueFull)
}

func TestSlotWaitQueue_ErrorRetiresAttemptIDOnly(t *testing.T) {
	cache := &queueTestSlotCache{
		capacity:       1,
		acquireErr:     errors.New("redis timeout"),
		acquireErrAdds: true,
	}
	svc := newQueueTestService(cache)
	w1 := enqueueTestWaiter(t, svc, SlotTypeAccount, 1, 10, 10)
	w2 := enqueueTestWaiter(t, svc, SlotTypeAccount, 1, 10, 10)
	drainGrant(t, w1)

	_, err := svc.TryAcquireWaiter(context.Background(), w1, 1)
	require.Error(t, err)
	require.Contains(t, cache.releasedRequestIDs(), w1.ID(), "错误路径应按本次 attempt 的 ID 清理")
	require.NotContains(t, cache.acquiredRequestIDs(), w1.ID())
	require.True(t, w2.Granted(), "错误关闭队首后应推进队列")
	requireGrant(t, w2, time.Second)
}

func TestSlotWaitQueue_RetryTimerAdvancesWithoutRelease(t *testing.T) {
	cache := &queueTestSlotCache{capacity: 0}
	svc := newQueueTestService(cache)
	waiter := enqueueTestWaiter(t, svc, SlotTypeAccount, 1, 10, 10)
	drainGrant(t, waiter)

	result, err := svc.TryAcquireWaiter(context.Background(), waiter, 1)
	require.NoError(t, err)
	require.False(t, result.Acquired)

	cache.setCapacity(1)
	requireGrant(t, waiter, time.Second)
	result, err = svc.TryAcquireWaiter(context.Background(), waiter, 1)
	require.NoError(t, err)
	require.True(t, result.Acquired)
	result.ReleaseFunc()
}

func TestSlotWaitQueue_CloseAfterSuccessIsNoop(t *testing.T) {
	cache := &queueTestSlotCache{capacity: 1}
	svc := newQueueTestService(cache)
	w1 := enqueueTestWaiter(t, svc, SlotTypeAccount, 1, 10, 10)
	w2 := enqueueTestWaiter(t, svc, SlotTypeAccount, 1, 10, 10)
	drainGrant(t, w1)

	result, err := svc.TryAcquireWaiter(context.Background(), w1, 1)
	require.NoError(t, err)
	require.True(t, result.Acquired)
	require.True(t, w2.Granted())
	requireGrant(t, w2, time.Second)

	svc.CloseWaiter(w1)
	depth, _ := svc.GetAccountWaitingCount(context.Background(), 1)
	require.Equal(t, 1, depth)
	require.True(t, w2.Granted())

	result.ReleaseFunc()
	result, err = svc.TryAcquireWaiter(context.Background(), w2, 1)
	require.NoError(t, err)
	require.True(t, result.Acquired)
	result.ReleaseFunc()
}

func TestSlotWaitQueue_AcquireSlotWithQueueWaitTimesOut(t *testing.T) {
	cache := &queueTestSlotCache{capacity: 0}
	svc := newQueueTestService(cache)

	result, err := svc.AcquireSlotWithQueueWait(context.Background(), SlotTypeAccount, 5, 1, 10, 10, 30*time.Millisecond)
	require.NoError(t, err)
	require.False(t, result.Acquired)

	depth, _ := svc.GetAccountWaitingCount(context.Background(), 5)
	require.Zero(t, depth, "超时后等待者应已出队")
}

type canceledAcquireSlotCache struct {
	queueTestSlotCache
	beforeResult func(context.Context)
}

func (c *canceledAcquireSlotCache) AcquireAccountSlot(ctx context.Context, _ int64, _ int, requestID string) (bool, error) {
	c.beforeResult(ctx)
	return c.acquire(requestID)
}

func TestSlotWaitQueue_ContextExpiresDuringAcquireReleasesSlot(t *testing.T) {
	for _, parentCanceled := range []bool{false, true} {
		name := "wait_timeout"
		if parentCanceled {
			name = "parent_canceled"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			finish := make(chan struct{})
			var finishOnce sync.Once
			finishAcquire := func() { finishOnce.Do(func() { close(finish) }) }
			defer finishAcquire()
			cache := &canceledAcquireSlotCache{
				queueTestSlotCache: queueTestSlotCache{capacity: 1},
				beforeResult: func(callCtx context.Context) {
					if parentCanceled {
						cancel()
					} else {
						<-callCtx.Done()
					}
					<-finish
				},
			}
			svc := NewConcurrencyService(cache)
			type waitResult struct {
				result *AcquireResult
				err    error
			}
			done := make(chan waitResult, 1)
			go func() {
				result, err := svc.AcquireSlotWithQueueWait(ctx, SlotTypeAccount, 5, 1, 10, 10, 30*time.Millisecond)
				done <- waitResult{result: result, err: err}
			}()
			var got waitResult
			select {
			case got = <-done:
			case <-time.After(time.Second):
				t.Fatal("canceled slot wait did not return while Redis was blocked")
			}
			if parentCanceled {
				require.ErrorIs(t, got.err, context.Canceled)
				require.Nil(t, got.result)
			} else {
				require.NoError(t, got.err)
				require.False(t, got.result.Acquired)
			}
			depth, err := svc.GetAccountWaitingCount(context.Background(), 5)
			require.NoError(t, err)
			require.Zero(t, depth)
			finishAcquire()
			require.Eventually(t, func() bool { return len(cache.releasedRequestIDs()) == 1 }, time.Second, time.Millisecond)
			require.Empty(t, cache.acquiredRequestIDs())
		})
	}
}

func TestSlotWaitQueue_CanceledHeadSkipsAcquireAndGrantsNext(t *testing.T) {
	cache := &queueTestSlotCache{capacity: 1}
	svc := newQueueTestService(cache)
	w1 := enqueueTestWaiter(t, svc, SlotTypeAccount, 5, 10, 10)
	w2 := enqueueTestWaiter(t, svc, SlotTypeAccount, 5, 10, 10)
	defer svc.CloseWaiter(w2)
	drainGrant(t, w1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := svc.TryAcquireWaiter(ctx, w1, 1)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)
	require.Empty(t, cache.attemptOrder)
	require.True(t, w2.Granted())
	requireGrant(t, w2, time.Second)
}

func TestSlotWaitQueue_CanceledInflightHeadKeepsNextSlot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	finish := make(chan struct{})
	var finishOnce sync.Once
	finishAcquire := func() { finishOnce.Do(func() { close(finish) }) }
	defer finishAcquire()
	cache := &canceledAcquireSlotCache{
		queueTestSlotCache: queueTestSlotCache{capacity: 2},
		beforeResult: func(callCtx context.Context) {
			if callCtx == ctx {
				close(entered)
				<-finish
			}
		},
	}
	svc := NewConcurrencyService(cache)
	w1 := enqueueTestWaiter(t, svc, SlotTypeAccount, 5, 10, 10)
	w2 := enqueueTestWaiter(t, svc, SlotTypeAccount, 5, 10, 10)
	defer svc.CloseWaiter(w2)
	drainGrant(t, w1)
	done := make(chan error, 1)
	go func() {
		_, err := svc.TryAcquireWaiter(ctx, w1, 2)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("head waiter did not start its Redis attempt")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("canceled head waiter did not return")
	}
	requireGrant(t, w2, time.Second)
	result, err := svc.TryAcquireWaiter(context.Background(), w2, 2)
	require.NoError(t, err)
	require.True(t, result.Acquired)
	defer result.ReleaseFunc()
	finishAcquire()
	require.Eventually(t, func() bool { return len(cache.releasedRequestIDs()) == 1 }, time.Second, time.Millisecond)
	require.Equal(t, []string{w1.ID()}, cache.releasedRequestIDs())
	require.Equal(t, []string{w2.ID()}, cache.acquiredRequestIDs())
}

func TestSlotWaitQueue_ReleaseAndRetryGrantOnce(t *testing.T) {
	cache := &queueTestSlotCache{capacity: 0}
	svc := newQueueTestService(cache)
	waiter := enqueueTestWaiter(t, svc, SlotTypeAccount, 3, 10, 10)
	drainGrant(t, waiter)

	result, err := svc.TryAcquireWaiter(context.Background(), waiter, 1)
	require.NoError(t, err)
	require.False(t, result.Acquired)

	cache.setCapacity(1)
	svc.NotifySlotReleased(SlotTypeAccount, 3)
	requireGrant(t, waiter, time.Second)
	requireNoGrant(t, waiter, 30*time.Millisecond)

	result, err = svc.TryAcquireWaiter(context.Background(), waiter, 1)
	require.NoError(t, err)
	require.True(t, result.Acquired)
	result.ReleaseFunc()

	queue := svc.queueRegistry().lookup(slotQueueKey{slotType: SlotTypeAccount, id: 3})
	require.NotNil(t, queue)
	queue.mu.Lock()
	require.Nil(t, queue.retry, "队列清空后应停止兜底 timer")
	queue.mu.Unlock()
}
