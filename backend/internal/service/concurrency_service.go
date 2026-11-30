package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
)

// ConcurrencyCache 定义并发控制的缓存接口
// 使用有序集合存储槽位，按时间戳清理过期条目
type ConcurrencyCache interface {
	// 账号槽位管理
	// 键格式: concurrency:account:{accountID}（有序集合，成员为 requestID）
	AcquireAccountSlot(ctx context.Context, accountID int64, maxConcurrency int, requestID string) (bool, error)
	ReleaseAccountSlot(ctx context.Context, accountID int64, requestID string) error
	GetAccountConcurrency(ctx context.Context, accountID int64) (int, error)
	GetAccountConcurrencyBatch(ctx context.Context, accountIDs []int64) (map[int64]int, error)

	// 用户槽位管理
	// 键格式: concurrency:user:{userID}（有序集合，成员为 requestID）
	AcquireUserSlot(ctx context.Context, userID int64, maxConcurrency int, requestID string) (bool, error)
	ReleaseUserSlot(ctx context.Context, userID int64, requestID string) error
	GetUserConcurrency(ctx context.Context, userID int64) (int, error)

	// 批量负载查询（只读）
	GetAccountsLoadBatch(ctx context.Context, accounts []AccountWithConcurrency) (map[int64]*AccountLoadInfo, error)
	GetUsersLoadBatch(ctx context.Context, users []UserWithConcurrency) (map[int64]*UserLoadInfo, error)

	// 清理过期槽位（后台任务）
	CleanupExpiredAccountSlots(ctx context.Context, accountID int64) error
	CleanupExpiredAccountSlotKeys(ctx context.Context) error

	// 启动时清理旧进程遗留槽位与等待计数
	CleanupStaleProcessSlots(ctx context.Context, activeRequestPrefix string) error
}

type APIKeyConcurrencyCache interface {
	TrackAPIKeySlot(ctx context.Context, apiKeyID int64, requestID string) error
	ReleaseAPIKeySlot(ctx context.Context, apiKeyID int64, requestID string) error
	GetAPIKeyConcurrencyBatch(ctx context.Context, apiKeyIDs []int64) (map[int64]int, error)
}

// OpenAIWSIngressLeaseCache owns the short-lived distributed lease used to
// bound live client WebSocket sessions. It is deliberately independent of the
// request-slot namespace: idle ingress connections do not occupy turn slots.
type OpenAIWSIngressLeaseCache interface {
	AcquireOpenAIWSIngressLease(ctx context.Context, apiKeyID int64, maxConnections int, leaseID string) (bool, error)
	RefreshOpenAIWSIngressLease(ctx context.Context, apiKeyID int64, leaseID string) (bool, error)
	ReleaseOpenAIWSIngressLease(ctx context.Context, apiKeyID int64, leaseID string) error
}

const (
	openAIWSIngressLeaseTTL             = 60 * time.Second
	openAIWSIngressLeaseRefreshInterval = 20 * time.Second
	openAIWSIngressLeaseOperationTO     = 2 * time.Second
)

var ErrOpenAIWSIngressLeaseLost = errors.New("openai websocket ingress lease lost")

// OpenAIWSIngressLease keeps a Redis-backed ingress lease alive and cancels
// its context if Redis cannot confirm ownership for a full lease lifetime.
// Call Release on every handler exit to reclaim capacity immediately.
type OpenAIWSIngressLease struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	cache    OpenAIWSIngressLeaseCache
	apiKeyID int64
	leaseID  string

	stopOnce    sync.Once
	stopCh      chan struct{}
	refreshDone chan struct{}
}

func (l *OpenAIWSIngressLease) Context() context.Context {
	if l == nil || l.ctx == nil {
		return context.Background()
	}
	return l.ctx
}

func (l *OpenAIWSIngressLease) Release() {
	if l == nil {
		return
	}
	l.stopOnce.Do(func() {
		if l.stopCh != nil {
			close(l.stopCh)
		}
		if l.cancel != nil {
			l.cancel(nil)
		}
		if l.refreshDone != nil {
			<-l.refreshDone
		}
		if l.cache == nil || l.apiKeyID <= 0 || l.leaseID == "" {
			return
		}
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), openAIWSIngressLeaseOperationTO)
		defer releaseCancel()
		if err := l.cache.ReleaseOpenAIWSIngressLease(releaseCtx, l.apiKeyID, l.leaseID); err != nil {
			logger.L().Warn("openai_ws_ingress_lease_release_failed",
				zap.Int64("api_key_id", l.apiKeyID),
				zap.Error(err),
			)
		}
	})
}

func (l *OpenAIWSIngressLease) refreshLoop() {
	defer func() {
		if l != nil && l.refreshDone != nil {
			close(l.refreshDone)
		}
	}()
	if l == nil || l.cache == nil {
		return
	}
	ticker := time.NewTicker(openAIWSIngressLeaseRefreshInterval)
	defer ticker.Stop()
	lastConfirmedAt := time.Now()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-l.stopCh:
			return
		case <-ticker.C:
			var lost bool
			lastConfirmedAt, lost = l.refresh(lastConfirmedAt)
			if lost {
				l.cancel(ErrOpenAIWSIngressLeaseLost)
				return
			}
		}
	}
}

// refresh confirms the lease is still owned. A missing member is an immediate
// lease loss; transient Redis errors are tolerated only for one full lease TTL.
func (l *OpenAIWSIngressLease) refresh(lastConfirmedAt time.Time) (time.Time, bool) {
	refreshCtx, refreshCancel := context.WithTimeout(context.Background(), openAIWSIngressLeaseOperationTO)
	owned, err := l.cache.RefreshOpenAIWSIngressLease(refreshCtx, l.apiKeyID, l.leaseID)
	refreshCancel()
	if err == nil && owned {
		return time.Now(), false
	}
	if err == nil {
		err = ErrOpenAIWSIngressLeaseLost
	}
	elapsed := time.Since(lastConfirmedAt)
	logger.L().Warn("openai_ws_ingress_lease_refresh_failed",
		zap.Int64("api_key_id", l.apiKeyID),
		zap.Duration("unconfirmed_for", elapsed),
		zap.Error(err),
	)
	if errors.Is(err, ErrOpenAIWSIngressLeaseLost) || elapsed >= openAIWSIngressLeaseTTL {
		logger.L().Error("openai_ws_ingress_lease_lost",
			zap.Int64("api_key_id", l.apiKeyID),
			zap.Duration("unconfirmed_for", elapsed),
			zap.Error(err),
		)
		return lastConfirmedAt, true
	}
	return lastConfirmedAt, false
}

var (
	requestIDPrefix  = initRequestIDPrefix()
	requestIDCounter atomic.Uint64
)

func initRequestIDPrefix() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err == nil {
		return "r" + strconv.FormatUint(binary.BigEndian.Uint64(b), 36)
	}
	fallback := uint64(time.Now().UnixNano()) ^ (uint64(os.Getpid()) << 16)
	return "r" + strconv.FormatUint(fallback, 36)
}

func RequestIDPrefix() string {
	return requestIDPrefix
}

func generateRequestID() string {
	seq := requestIDCounter.Add(1)
	return requestIDPrefix + "-" + strconv.FormatUint(seq, 36)
}

func (s *ConcurrencyService) CleanupStaleProcessSlots(ctx context.Context) error {
	if s == nil || s.cache == nil {
		return nil
	}
	return s.cache.CleanupStaleProcessSlots(ctx, RequestIDPrefix())
}

const (
	// 默认等待队列额外槽位
	defaultExtraWaitSlots = 20

	defaultAccountLoadBatchCacheTTL = 200 * time.Millisecond
	accountLoadBatchFetchTimeout    = 3 * time.Second
	maxAccountLoadBatchCacheEntries = 256
	apiKeyConcurrencyFetchTimeout   = 3 * time.Second
	apiKeySlotTrackTimeout          = 2 * time.Second
)

// ConcurrencyService 管理账号和用户的并发限制。
type ConcurrencyService struct {
	cache ConcurrencyCache

	waitQueuesOnce sync.Once
	waitQueues     *SlotWaitQueueRegistry

	accountLoadCacheTTL atomic.Int64
	accountLoadCacheMu  sync.RWMutex
	accountLoadCache    map[string]cachedAccountLoadBatch
	accountLoadGroup    singleflight.Group
}

func (s *ConcurrencyService) queueRegistry() *SlotWaitQueueRegistry {
	s.waitQueuesOnce.Do(func() {
		s.waitQueues = newSlotWaitQueueRegistry()
	})
	return s.waitQueues
}

type cachedAccountLoadBatch struct {
	loadMap   map[int64]*AccountLoadInfo
	expiresAt time.Time
}

// NewConcurrencyService 创建并发控制服务。
func NewConcurrencyService(cache ConcurrencyCache) *ConcurrencyService {
	svc := &ConcurrencyService{
		cache:            cache,
		accountLoadCache: make(map[string]cachedAccountLoadBatch),
	}
	svc.SetAccountLoadBatchCacheTTL(defaultAccountLoadBatchCacheTTL)
	return svc
}

// AcquireOpenAIWSIngressLease atomically reserves one live ingress connection
// for an API key. A non-positive limit explicitly disables this protection.
func (s *ConcurrencyService) AcquireOpenAIWSIngressLease(ctx context.Context, apiKeyID int64, maxConnections int) (*OpenAIWSIngressLease, bool, error) {
	if maxConnections <= 0 {
		return nil, true, nil
	}
	if s == nil || s.cache == nil || apiKeyID <= 0 {
		return nil, false, errors.New("openai websocket ingress lease cache is unavailable")
	}
	cache, ok := s.cache.(OpenAIWSIngressLeaseCache)
	if !ok {
		return nil, false, errors.New("openai websocket ingress lease cache is unsupported")
	}
	leaseID := generateRequestID()
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	acquireCtx, acquireCancel := context.WithTimeout(baseCtx, openAIWSIngressLeaseOperationTO)
	acquired, err := cache.AcquireOpenAIWSIngressLease(acquireCtx, apiKeyID, maxConnections, leaseID)
	acquireCancel()
	if err != nil || !acquired {
		return nil, acquired, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	leaseCtx, leaseCancel := context.WithCancelCause(ctx)
	lease := &OpenAIWSIngressLease{
		ctx:         leaseCtx,
		cancel:      leaseCancel,
		cache:       cache,
		apiKeyID:    apiKeyID,
		leaseID:     leaseID,
		stopCh:      make(chan struct{}),
		refreshDone: make(chan struct{}),
	}
	go lease.refreshLoop()
	return lease, true, nil
}

// SetAccountLoadBatchCacheTTL 设置账号负载批量读取的极短 TTL 缓存；非正数表示禁用缓存。
func (s *ConcurrencyService) SetAccountLoadBatchCacheTTL(ttl time.Duration) {
	if s == nil {
		return
	}
	s.accountLoadCacheTTL.Store(int64(ttl))
	if ttl <= 0 {
		s.accountLoadCacheMu.Lock()
		s.accountLoadCache = make(map[string]cachedAccountLoadBatch)
		s.accountLoadCacheMu.Unlock()
	}
}

// AcquireResult represents the result of acquiring a concurrency slot
type AcquireResult struct {
	Acquired    bool
	ReleaseFunc func() // Must be called when done (typically via defer)
	// Reason 说明未取得槽位的原因：capacity_full 表示容量已满，
	// waiters 表示进程内队列已有等待者、直接抢槽让位给队列。
	Reason string
}

// 直接抢槽未成功的原因。
const (
	AcquireReasonCapacityFull = "capacity_full"
	AcquireReasonWaiters      = "waiters"
)

type AccountWithConcurrency struct {
	ID             int64
	MaxConcurrency int
}

type UserWithConcurrency struct {
	ID             int64
	MaxConcurrency int
}

type AccountLoadInfo struct {
	AccountID          int64
	CurrentConcurrency int
	WaitingCount       int
	LoadRate           int // 0-100+ (percent)
}

type UserLoadInfo struct {
	UserID             int64
	CurrentConcurrency int
	WaitingCount       int
	LoadRate           int // 0-100+ (percent)
}

// AcquireAccountSlot attempts to acquire a concurrency slot for an account.
// If the account is at max concurrency, it waits until a slot is available or timeout.
// Returns a release function that MUST be called when the request completes.
func (s *ConcurrencyService) AcquireAccountSlot(ctx context.Context, accountID int64, maxConcurrency int) (*AcquireResult, error) {
	return s.acquireSlotDirect(ctx, SlotTypeAccount, accountID, maxConcurrency)
}

// AcquireUserSlot attempts to acquire a concurrency slot for a user.
// If the user is at max concurrency, it waits until a slot is available or timeout.
// Returns a release function that MUST be called when the request completes.
func (s *ConcurrencyService) AcquireUserSlot(ctx context.Context, userID int64, maxConcurrency int) (*AcquireResult, error) {
	return s.acquireSlotDirect(ctx, SlotTypeUser, userID, maxConcurrency)
}

// acquireSlotDirect 执行一次直接抢槽。队列非空时让位给队首，返回 Reason=waiters。
func (s *ConcurrencyService) acquireSlotDirect(ctx context.Context, slotType string, id int64, maxConcurrency int) (*AcquireResult, error) {
	if maxConcurrency <= 0 {
		return &AcquireResult{
			Acquired:    true,
			ReleaseFunc: func() {}, // no-op
		}, nil
	}
	if s == nil || s.cache == nil {
		return nil, errors.New("concurrency cache is unavailable")
	}

	queue := s.queueRegistry().queueFor(slotQueueKey{slotType: slotType, id: id})
	if !queue.BeginTry() {
		return &AcquireResult{Acquired: false, Reason: AcquireReasonWaiters}, nil
	}
	defer queue.EndTry()

	requestID := generateRequestID()
	acquired, err := s.acquireSlotInCache(ctx, slotType, id, maxConcurrency, requestID)
	if err != nil {
		return nil, err
	}
	if !acquired {
		return &AcquireResult{Acquired: false, Reason: AcquireReasonCapacityFull}, nil
	}
	return &AcquireResult{
		Acquired:    true,
		ReleaseFunc: s.slotReleaseFunc(slotType, id, requestID),
	}, nil
}

func (s *ConcurrencyService) acquireSlotInCache(ctx context.Context, slotType string, id int64, maxConcurrency int, requestID string) (bool, error) {
	if slotType == SlotTypeUser {
		return s.cache.AcquireUserSlot(ctx, id, maxConcurrency, requestID)
	}
	return s.cache.AcquireAccountSlot(ctx, id, maxConcurrency, requestID)
}

func (s *ConcurrencyService) slotReleaseFunc(slotType string, id int64, requestID string) func() {
	return func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.releaseSlotInCache(bgCtx, slotType, id, requestID); err != nil {
			logger.LegacyPrintf("service.concurrency", "Warning: failed to release %s slot for %d (req=%s): %v", slotType, id, requestID, err)
		}
		s.NotifySlotReleased(slotType, id)
	}
}

func (s *ConcurrencyService) releaseSlotInCache(ctx context.Context, slotType string, id int64, requestID string) error {
	if slotType == SlotTypeUser {
		return s.cache.ReleaseUserSlot(ctx, id, requestID)
	}
	return s.cache.ReleaseAccountSlot(ctx, id, requestID)
}

// cleanupSlotAttempt 在抢槽返回错误后 best-effort 清掉本次尝试可能已写入的槽位成员。
func (s *ConcurrencyService) cleanupSlotAttempt(slotType string, id int64, requestID string) {
	defer s.NotifySlotReleased(slotType, id)
	if s == nil || s.cache == nil || requestID == "" {
		return
	}
	bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.releaseSlotInCache(bgCtx, slotType, id, requestID); err != nil {
		logger.LegacyPrintf("service.concurrency", "Warning: failed to clean up %s slot attempt for %d (req=%s): %v", slotType, id, requestID, err)
	}
}

// EnqueueSlotWaiter 把请求追加到进程内 FIFO 队列。达到 overflowMaxWaiting 时返回
// ErrSlotWaitQueueFull；maxWaiting 是常规排队上限，供粘性队列压力判定。
func (s *ConcurrencyService) EnqueueSlotWaiter(_ context.Context, slotType string, id int64, maxWaiting, overflowMaxWaiting int) (*SlotWaiter, error) {
	if s == nil || s.cache == nil {
		return nil, errors.New("concurrency cache is unavailable")
	}
	waiter, err := s.queueRegistry().Enqueue(slotType, id, maxWaiting, overflowMaxWaiting)
	if err != nil {
		return nil, err
	}
	logger.L().Debug("concurrency.slot_wait_enqueued",
		zap.String("slot_type", slotType),
		zap.Int64("slot_id", id),
		zap.String("request_id", waiter.requestID),
		zap.Int("depth", s.queueRegistry().QueueDepth(slotType, id)),
	)
	return waiter, nil
}

// TryAcquireWaiter 在等待者持有 turn 时用稳定 requestID 抢一次 Redis 槽位。
func (s *ConcurrencyService) TryAcquireWaiter(ctx context.Context, waiter *SlotWaiter, maxConcurrency int) (*AcquireResult, error) {
	if waiter == nil || waiter.queue == nil {
		return nil, errors.New("nil slot waiter")
	}
	if s == nil || s.cache == nil {
		s.CloseWaiter(waiter)
		return nil, errors.New("concurrency cache is unavailable")
	}
	if maxConcurrency <= 0 {
		s.CloseWaiter(waiter)
		return &AcquireResult{Acquired: true, ReleaseFunc: func() {}}, nil
	}
	if err := ctx.Err(); err != nil {
		s.CloseWaiter(waiter)
		return nil, err
	}
	type attemptResult struct {
		acquired bool
		err      error
	}
	resultCh := make(chan attemptResult)
	// 取消后仍须等 Redis 尝试返回再清理，避免迟到写入留下槽位。
	go func() {
		acquired, err := waiter.queue.AcquireTurn(ctx, waiter, func(callCtx context.Context, requestID string) (bool, error) {
			return s.acquireSlotInCache(callCtx, waiter.slotType, waiter.slotID, maxConcurrency, requestID)
		})
		if err != nil {
			s.cleanupSlotAttempt(waiter.slotType, waiter.slotID, waiter.requestID)
		}
		select {
		case resultCh <- attemptResult{acquired: acquired, err: err}:
		case <-ctx.Done():
			if acquired {
				s.slotReleaseFunc(waiter.slotType, waiter.slotID, waiter.requestID)()
			}
		}
	}()
	var attempt attemptResult
	select {
	case <-ctx.Done():
		s.CloseWaiter(waiter)
		return nil, ctx.Err()
	case attempt = <-resultCh:
	}
	if err := ctx.Err(); err != nil {
		s.CloseWaiter(waiter)
		if attempt.acquired {
			go s.slotReleaseFunc(waiter.slotType, waiter.slotID, waiter.requestID)()
		}
		return nil, err
	}
	if attempt.err != nil {
		return nil, attempt.err
	}
	if !attempt.acquired {
		return &AcquireResult{Acquired: false, Reason: AcquireReasonCapacityFull}, nil
	}
	return &AcquireResult{
		Acquired:    true,
		ReleaseFunc: s.slotReleaseFunc(waiter.slotType, waiter.slotID, waiter.requestID),
	}, nil
}

// CloseWaiter 把等待者移出队列；已成功出队或已关闭的等待者是空操作。
func (s *ConcurrencyService) CloseWaiter(waiter *SlotWaiter) {
	if waiter == nil || waiter.queue == nil {
		return
	}
	waiter.queue.Close(waiter)
}

// NotifySlotReleased 在槽位释放后唤醒该队列的队首。
func (s *ConcurrencyService) NotifySlotReleased(slotType string, id int64) {
	if s == nil {
		return
	}
	queue := s.queueRegistry().lookup(slotQueueKey{slotType: slotType, id: id})
	if queue == nil {
		return
	}
	queue.NotifyReleased()
}

func (s *ConcurrencyService) slotQueueDepth(slotType string, id int64) int {
	if s == nil {
		return 0
	}
	return s.queueRegistry().QueueDepth(slotType, id)
}

// AcquireSlotWithQueueWait 给 WS/Live 使用：入队后最多等待 timeout，超时或队列满
// 返回 Acquired=false，不当作 Redis 错误。
func (s *ConcurrencyService) AcquireSlotWithQueueWait(ctx context.Context, slotType string, id int64, maxConcurrency, maxWaiting, overflowMaxWaiting int, timeout time.Duration) (*AcquireResult, error) {
	if maxConcurrency <= 0 {
		return &AcquireResult{Acquired: true, ReleaseFunc: func() {}}, nil
	}
	if s == nil || s.cache == nil {
		return nil, errors.New("concurrency cache is unavailable")
	}
	waitCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	waiter, err := s.EnqueueSlotWaiter(waitCtx, slotType, id, maxWaiting, overflowMaxWaiting)
	if err != nil {
		if errors.Is(err, ErrSlotWaitQueueFull) {
			return &AcquireResult{Acquired: false, Reason: AcquireReasonWaiters}, nil
		}
		return nil, err
	}
	defer s.CloseWaiter(waiter)
	for {
		select {
		case <-waitCtx.Done():
			if parentErr := ctx.Err(); parentErr != nil {
				return nil, parentErr
			}
			return &AcquireResult{Acquired: false, Reason: AcquireReasonWaiters}, nil
		case <-waiter.GrantCh():
			result, acquireErr := s.TryAcquireWaiter(waitCtx, waiter, maxConcurrency)
			if acquireErr != nil {
				if waitCtx.Err() != nil {
					if parentErr := ctx.Err(); parentErr != nil {
						return nil, parentErr
					}
					return &AcquireResult{Acquired: false, Reason: AcquireReasonWaiters}, nil
				}
				return nil, acquireErr
			}
			if result.Acquired {
				return result, nil
			}
		}
	}
}

// TrackAPIKeySlot records one active request slot for an API key without
// applying key-level concurrency limits. It is fail-open: Redis errors are
// logged and return a no-op release function.
func (s *ConcurrencyService) TrackAPIKeySlot(ctx context.Context, apiKeyID int64) func() {
	if s == nil || s.cache == nil || apiKeyID <= 0 {
		return func() {}
	}
	cache, ok := s.cache.(APIKeyConcurrencyCache)
	if !ok {
		return func() {}
	}

	requestID := generateRequestID()
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	trackCtx, cancel := context.WithTimeout(baseCtx, apiKeySlotTrackTimeout)
	err := cache.TrackAPIKeySlot(trackCtx, apiKeyID, requestID)
	cancel()
	if err != nil {
		logger.LegacyPrintf("service.concurrency", "Warning: failed to track api key slot for %d (req=%s): %v", apiKeyID, requestID, err)
		return func() {}
	}

	return func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := cache.ReleaseAPIKeySlot(bgCtx, apiKeyID, requestID); err != nil {
			logger.LegacyPrintf("service.concurrency", "Warning: failed to release api key slot for %d (req=%s): %v", apiKeyID, requestID, err)
		}
	}
}

// GetAPIKeyConcurrencyBatch gets real-time active request counts for API keys.
// Stats are best-effort: missing Redis support or Redis errors return zeroes.
func (s *ConcurrencyService) GetAPIKeyConcurrencyBatch(ctx context.Context, apiKeyIDs []int64) (map[int64]int, error) {
	result := zeroAPIKeyConcurrencyMap(apiKeyIDs)
	if len(apiKeyIDs) == 0 {
		return result, nil
	}
	if s == nil || s.cache == nil {
		return result, nil
	}
	cache, ok := s.cache.(APIKeyConcurrencyCache)
	if !ok {
		return result, nil
	}

	redisCtx, cancel := context.WithTimeout(context.Background(), apiKeyConcurrencyFetchTimeout)
	defer cancel()

	counts, err := cache.GetAPIKeyConcurrencyBatch(redisCtx, apiKeyIDs)
	if err != nil {
		logger.LegacyPrintf("service.concurrency", "Warning: get api key concurrency batch failed: %v", err)
		return result, nil
	}
	for _, apiKeyID := range apiKeyIDs {
		result[apiKeyID] = counts[apiKeyID]
	}
	return result, nil
}

func zeroAPIKeyConcurrencyMap(apiKeyIDs []int64) map[int64]int {
	result := make(map[int64]int, len(apiKeyIDs))
	for _, apiKeyID := range apiKeyIDs {
		result[apiKeyID] = 0
	}
	return result
}

// ============================================
// Wait Queue Depth
// ============================================

// GetAccountWaitingCount 返回账号在进程内 FIFO 队列中的深度（含已持有 turn 的队首）。
func (s *ConcurrencyService) GetAccountWaitingCount(_ context.Context, accountID int64) (int, error) {
	return s.slotQueueDepth(SlotTypeAccount, accountID), nil
}

// GetUserWaitingCount 返回用户在进程内 FIFO 队列中的深度（含已持有 turn 的队首）。
func (s *ConcurrencyService) GetUserWaitingCount(_ context.Context, userID int64) (int, error) {
	return s.slotQueueDepth(SlotTypeUser, userID), nil
}

// CalculateMaxWait calculates the maximum wait queue size for a user
// maxWait = userConcurrency + defaultExtraWaitSlots
func CalculateMaxWait(userConcurrency int) int {
	if userConcurrency <= 0 {
		userConcurrency = 1
	}
	return userConcurrency + defaultExtraWaitSlots
}

// GetAccountsLoadBatch 批量获取账号负载信息。
func (s *ConcurrencyService) GetAccountsLoadBatch(ctx context.Context, accounts []AccountWithConcurrency) (map[int64]*AccountLoadInfo, error) {
	return s.getAccountsLoadBatch(ctx, accounts, true)
}

// GetAccountsLoadBatchFresh 绕过极短 TTL 缓存，用于抢槽失败后的实时刷新兜底。
func (s *ConcurrencyService) GetAccountsLoadBatchFresh(ctx context.Context, accounts []AccountWithConcurrency) (map[int64]*AccountLoadInfo, error) {
	return s.getAccountsLoadBatch(ctx, accounts, false)
}

func (s *ConcurrencyService) getAccountsLoadBatch(ctx context.Context, accounts []AccountWithConcurrency, allowCache bool) (map[int64]*AccountLoadInfo, error) {
	if len(accounts) == 0 {
		return map[int64]*AccountLoadInfo{}, nil
	}
	if s.cache == nil {
		return map[int64]*AccountLoadInfo{}, nil
	}

	ttl := time.Duration(s.accountLoadCacheTTL.Load())
	if !allowCache || ttl <= 0 {
		loadMap, err := s.fetchAccountsLoadBatch(ctx, accounts)
		if err != nil {
			return nil, err
		}
		return s.applyAccountQueueDepth(accounts, loadMap), nil
	}

	key := accountLoadBatchCacheKey(accounts)
	if cached, ok := s.getCachedAccountLoadBatch(key, time.Now()); ok {
		return s.applyAccountQueueDepth(accounts, cached), nil
	}

	value, err, _ := s.accountLoadGroup.Do(key, func() (any, error) {
		now := time.Now()
		if cached, ok := s.getCachedAccountLoadBatch(key, now); ok {
			return cached, nil
		}
		loadMap, fetchErr := s.fetchAccountsLoadBatch(ctx, accounts)
		if fetchErr != nil {
			return nil, fetchErr
		}
		cached := cloneAccountLoadMap(loadMap)
		s.storeCachedAccountLoadBatch(key, cached, now.Add(ttl))
		return cached, nil
	})
	if err != nil {
		return nil, err
	}
	loadMap, _ := value.(map[int64]*AccountLoadInfo)
	if loadMap == nil {
		return map[int64]*AccountLoadInfo{}, nil
	}
	return s.applyAccountQueueDepth(accounts, loadMap), nil
}

// applyAccountQueueDepth 用进程内队列深度覆盖等待数并重算负载率。
// 返回新 map，保证 TTL 缓存中的对象保持只读。
func (s *ConcurrencyService) applyAccountQueueDepth(accounts []AccountWithConcurrency, loadMap map[int64]*AccountLoadInfo) map[int64]*AccountLoadInfo {
	result := make(map[int64]*AccountLoadInfo, len(accounts))
	for _, account := range accounts {
		info := &AccountLoadInfo{AccountID: account.ID}
		if existing, ok := loadMap[account.ID]; ok && existing != nil {
			*info = *existing
		}
		info.WaitingCount = s.slotQueueDepth(SlotTypeAccount, account.ID)
		info.LoadRate = 0
		if account.MaxConcurrency > 0 {
			info.LoadRate = (info.CurrentConcurrency + info.WaitingCount) * 100 / account.MaxConcurrency
		}
		result[account.ID] = info
	}
	return result
}

func (s *ConcurrencyService) fetchAccountsLoadBatch(ctx context.Context, accounts []AccountWithConcurrency) (map[int64]*AccountLoadInfo, error) {
	if s.cache == nil {
		return map[int64]*AccountLoadInfo{}, nil
	}
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	redisCtx, cancel := context.WithTimeout(baseCtx, accountLoadBatchFetchTimeout)
	defer cancel()
	return s.cache.GetAccountsLoadBatch(redisCtx, accounts)
}

func (s *ConcurrencyService) getCachedAccountLoadBatch(key string, now time.Time) (map[int64]*AccountLoadInfo, bool) {
	s.accountLoadCacheMu.RLock()
	cached, ok := s.accountLoadCache[key]
	s.accountLoadCacheMu.RUnlock()
	if !ok {
		return nil, false
	}
	if !now.Before(cached.expiresAt) {
		s.accountLoadCacheMu.Lock()
		if current, exists := s.accountLoadCache[key]; exists && !now.Before(current.expiresAt) {
			delete(s.accountLoadCache, key)
		}
		s.accountLoadCacheMu.Unlock()
		return nil, false
	}
	return cached.loadMap, true
}

func (s *ConcurrencyService) storeCachedAccountLoadBatch(key string, loadMap map[int64]*AccountLoadInfo, expiresAt time.Time) {
	s.accountLoadCacheMu.Lock()
	if s.accountLoadCache == nil {
		s.accountLoadCache = make(map[string]cachedAccountLoadBatch)
	}
	if len(s.accountLoadCache) >= maxAccountLoadBatchCacheEntries {
		now := time.Now()
		for cacheKey, cached := range s.accountLoadCache {
			if !now.Before(cached.expiresAt) {
				delete(s.accountLoadCache, cacheKey)
			}
		}
		for len(s.accountLoadCache) >= maxAccountLoadBatchCacheEntries {
			for cacheKey := range s.accountLoadCache {
				delete(s.accountLoadCache, cacheKey)
				break
			}
		}
	}
	s.accountLoadCache[key] = cachedAccountLoadBatch{
		loadMap:   loadMap,
		expiresAt: expiresAt,
	}
	s.accountLoadCacheMu.Unlock()
}

func accountLoadBatchCacheKey(accounts []AccountWithConcurrency) string {
	hash := sha256.New()
	var buf [16]byte
	for _, account := range accounts {
		binary.LittleEndian.PutUint64(buf[:8], uint64(account.ID))
		binary.LittleEndian.PutUint64(buf[8:], uint64(int64(account.MaxConcurrency)))
		_, _ = hash.Write(buf[:])
	}
	sum := hash.Sum(nil)
	return strconv.Itoa(len(accounts)) + ":" + hex.EncodeToString(sum)
}

func cloneAccountLoadMap(loadMap map[int64]*AccountLoadInfo) map[int64]*AccountLoadInfo {
	if len(loadMap) == 0 {
		return map[int64]*AccountLoadInfo{}
	}
	clone := make(map[int64]*AccountLoadInfo, len(loadMap))
	for accountID, loadInfo := range loadMap {
		if loadInfo == nil {
			clone[accountID] = nil
			continue
		}
		copied := *loadInfo
		clone[accountID] = &copied
	}
	return clone
}

// GetUsersLoadBatch returns load info for multiple users.
func (s *ConcurrencyService) GetUsersLoadBatch(ctx context.Context, users []UserWithConcurrency) (map[int64]*UserLoadInfo, error) {
	if s.cache == nil {
		return map[int64]*UserLoadInfo{}, nil
	}
	loadMap, err := s.cache.GetUsersLoadBatch(ctx, users)
	if err != nil {
		return nil, err
	}
	return s.applyUserQueueDepth(users, loadMap), nil
}

// applyUserQueueDepth 用进程内队列深度覆盖用户等待数并重算负载率。
func (s *ConcurrencyService) applyUserQueueDepth(users []UserWithConcurrency, loadMap map[int64]*UserLoadInfo) map[int64]*UserLoadInfo {
	result := make(map[int64]*UserLoadInfo, len(users))
	for _, user := range users {
		info := &UserLoadInfo{UserID: user.ID}
		if existing, ok := loadMap[user.ID]; ok && existing != nil {
			*info = *existing
		}
		info.WaitingCount = s.slotQueueDepth(SlotTypeUser, user.ID)
		info.LoadRate = 0
		if user.MaxConcurrency > 0 {
			info.LoadRate = (info.CurrentConcurrency + info.WaitingCount) * 100 / user.MaxConcurrency
		}
		result[user.ID] = info
	}
	return result
}

// CleanupExpiredAccountSlots removes expired slots for one account (background task).
func (s *ConcurrencyService) CleanupExpiredAccountSlots(ctx context.Context, accountID int64) error {
	if s.cache == nil {
		return nil
	}
	return s.cache.CleanupExpiredAccountSlots(ctx, accountID)
}

// StartSlotCleanupWorker starts a background cleanup worker for expired account slots.
func (s *ConcurrencyService) StartSlotCleanupWorker(_ AccountRepository, interval time.Duration) {
	if s == nil || s.cache == nil || interval <= 0 {
		return
	}

	runCleanup := func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := s.cache.CleanupExpiredAccountSlotKeys(cleanupCtx)
		cancel()
		if err != nil {
			logger.LegacyPrintf("service.concurrency", "Warning: cleanup expired account slots failed: %v", err)
			return
		}
	}

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		runCleanup()
		for range ticker.C {
			runCleanup()
		}
	}()
}

// GetAccountConcurrencyBatch gets current concurrency counts for multiple accounts.
// Uses a detached context with timeout to prevent HTTP request cancellation from
// causing the entire batch to fail (which would show all concurrency as 0).
func (s *ConcurrencyService) GetAccountConcurrencyBatch(ctx context.Context, accountIDs []int64) (map[int64]int, error) {
	if len(accountIDs) == 0 {
		return map[int64]int{}, nil
	}
	if s.cache == nil {
		result := make(map[int64]int, len(accountIDs))
		for _, accountID := range accountIDs {
			result[accountID] = 0
		}
		return result, nil
	}

	// Use a detached context so that a cancelled HTTP request doesn't cause
	// the Redis pipeline to fail and return all-zero concurrency counts.
	redisCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	return s.cache.GetAccountConcurrencyBatch(redisCtx, accountIDs)
}
