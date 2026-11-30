package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAcquireUserSlotWithWait_QueueFullReturnsQueueFullError(t *testing.T) {
	cache := &helperConcurrencyCacheStub{userSeq: []bool{false}}
	concurrency := service.NewConcurrencyService(cache)
	helper := NewConcurrencyHelper(concurrency, SSEPingFormatNone, 0)

	queueLimit := service.CalculateMaxWait(1) - 1
	for i := 0; i < queueLimit; i++ {
		_, err := concurrency.EnqueueSlotWaiter(context.Background(), service.SlotTypeUser, 1, queueLimit, queueLimit)
		require.NoError(t, err)
	}

	c, _ := newHelperTestContext(http.MethodPost, "/v1/messages")
	started := false
	release, err := helper.acquireUserSlotWithWaitTimeout(c, 1, 1, time.Second, false, &started)
	require.Nil(t, release)
	var queueErr *WaitQueueFullError
	require.ErrorAs(t, err, &queueErr)
	require.Equal(t, service.SlotTypeUser, queueErr.SlotType)
}

func TestAcquireAccountSlotWithWait_OverflowReturnsQueueFullError(t *testing.T) {
	cache := &helperConcurrencyCacheStub{accountSeq: []bool{false}}
	concurrency := service.NewConcurrencyService(cache)
	helper := NewConcurrencyHelper(concurrency, SSEPingFormatNone, 0)

	for i := 0; i < 100; i++ {
		_, err := concurrency.EnqueueSlotWaiter(context.Background(), service.SlotTypeAccount, 2, 3, 100)
		require.NoError(t, err)
	}

	c, _ := newHelperTestContext(http.MethodPost, "/v1/messages")
	started := false
	release, err := helper.AcquireAccountSlotWithWaitTimeout(c, 2, 1, 3, 100, time.Second, false, &started)
	require.Nil(t, release)
	var queueErr *WaitQueueFullError
	require.ErrorAs(t, err, &queueErr)
	require.Equal(t, service.SlotTypeAccount, queueErr.SlotType)
}

func TestConcurrencyErrorResponse_QueueFullIs429(t *testing.T) {
	status, errType, code, _ := concurrencyErrorResponse(&WaitQueueFullError{SlotType: service.SlotTypeAccount}, "account")
	require.Equal(t, http.StatusTooManyRequests, status)
	require.Equal(t, "rate_limit_error", errType)
	require.Equal(t, gatewayQueueFullCode, code)
}

type grantErrorConcurrencyCacheStub struct {
	helperConcurrencyCacheStub

	mu    sync.Mutex
	calls int
}

func (s *grantErrorConcurrencyCacheStub) AcquireAccountSlot(context.Context, int64, int, string) (bool, error) {
	s.mu.Lock()
	s.calls++
	calls := s.calls
	s.mu.Unlock()
	if calls == 1 {
		return false, nil
	}
	return false, errors.New("grant attempt failed")
}

func TestWaitForSlotWithPingTimeout_GrantAttemptError(t *testing.T) {
	cache := &grantErrorConcurrencyCacheStub{}
	concurrency := service.NewConcurrencyService(cache)
	helper := NewConcurrencyHelper(concurrency, SSEPingFormatNone, 0)
	c, _ := newHelperTestContext(http.MethodPost, "/v1/messages")
	started := false

	release, err := helper.waitForSlotWithPingTimeout(c, service.SlotTypeAccount, 1, 1, 10, 10, time.Second, false, &started, true)
	require.Nil(t, release)
	require.Error(t, err)
	require.Contains(t, err.Error(), "grant attempt failed")
}

type gatewayPingFlushTimeoutWriter struct {
	gin.ResponseWriter

	deadlineCalls int
	flushCalls    int
}

func (w *gatewayPingFlushTimeoutWriter) SetWriteDeadline(time.Time) error {
	w.deadlineCalls++
	return nil
}

func (w *gatewayPingFlushTimeoutWriter) FlushError() error {
	w.flushCalls++
	return os.ErrDeadlineExceeded
}

func TestWriteGatewaySSEPing_SlowClientTimesOutAndClearsDeadline(t *testing.T) {
	c, _ := newHelperTestContext(http.MethodPost, "/v1/messages")
	writer := &gatewayPingFlushTimeoutWriter{ResponseWriter: c.Writer}
	c.Writer = writer

	written, err := writeGatewaySSEPing(c, string(SSEPingFormatComment))
	require.Equal(t, len(SSEPingFormatComment), written, "ping 内容已进入写缓冲")
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Equal(t, 1, writer.flushCalls)
	require.Equal(t, 2, writer.deadlineCalls, "写前设置 deadline、Flush 后清除 deadline")
}

func TestWriteGatewaySSEPing_IgnoresUnsupportedDeadline(t *testing.T) {
	c, rec := newHelperTestContext(http.MethodPost, "/v1/messages")

	written, err := writeGatewaySSEPing(c, string(SSEPingFormatComment))
	require.NoError(t, err)
	require.Equal(t, len(SSEPingFormatComment), written)
	require.Equal(t, string(SSEPingFormatComment), rec.Body.String())
}

type gatewayPingDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
	flushErr  error
}

func (w *gatewayPingDeadlineRecorder) SetWriteDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	return nil
}

func (w *gatewayPingDeadlineRecorder) FlushError() error {
	w.ResponseRecorder.Flush()
	return w.flushErr
}

func TestWriteGatewaySSEPing_DefaultTimeoutDisabledSetsDeadline(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(nil))
	router.POST("/", func(c *gin.Context) {
		written, err := writeGatewaySSEPing(c, string(SSEPingFormatComment))
		require.NoError(t, err)
		require.Equal(t, len(SSEPingFormatComment), written)
	})
	writer := &gatewayPingDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	started := time.Now()
	pkghttputil.WithWriteTimeout(router, 0).ServeHTTP(writer, httptest.NewRequest(http.MethodPost, "/", nil))

	require.NotEmpty(t, writer.deadlines)
	require.WithinDuration(t, started.Add(gatewayPingWriteTimeout), writer.deadlines[0], 100*time.Millisecond)
	require.True(t, writer.deadlines[len(writer.deadlines)-1].IsZero())
	require.True(t, writer.Flushed)
}

func TestWaitForSlotWithPingTimeout_DefaultTimeoutDisabledCancelsFailedPing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	concurrency := service.NewConcurrencyService(&helperConcurrencyCacheStub{})
	helper := NewConcurrencyHelper(concurrency, SSEPingFormatComment, time.Millisecond)
	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(nil))
	router.POST("/", func(c *gin.Context) {
		started := false
		release, err := helper.waitForSlotWithPingTimeout(c, service.SlotTypeAccount, 1, 1, 10, 10, time.Second, true, &started, false)
		require.Nil(t, release)
		require.ErrorIs(t, err, context.Canceled)
	})
	writer := &gatewayPingDeadlineRecorder{ResponseRecorder: httptest.NewRecorder(), flushErr: os.ErrDeadlineExceeded}
	pkghttputil.WithWriteTimeout(router, 0).ServeHTTP(writer, httptest.NewRequest(http.MethodPost, "/", nil))

	depth, err := concurrency.GetAccountWaitingCount(context.Background(), 1)
	require.NoError(t, err)
	require.Zero(t, depth)
	require.NotEmpty(t, writer.deadlines)
	require.True(t, writer.deadlines[len(writer.deadlines)-1].IsZero())
}
