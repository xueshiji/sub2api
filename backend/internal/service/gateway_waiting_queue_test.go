//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWaitingQueueDepth_NilCache(t *testing.T) {
	svc := &ConcurrencyService{cache: nil}
	count, err := svc.GetAccountWaitingCount(context.Background(), 1)
	require.NoError(t, err)
	require.Zero(t, count)
	count, err = svc.GetUserWaitingCount(context.Background(), 1)
	require.NoError(t, err)
	require.Zero(t, count)
}

func TestWaitingQueueDepth_CloseRemovesWaiter(t *testing.T) {
	svc := NewConcurrencyService(&stubConcurrencyCacheForTest{})
	waiter, err := svc.EnqueueSlotWaiter(context.Background(), SlotTypeUser, 9, 20, 20)
	require.NoError(t, err)

	count, err := svc.GetUserWaitingCount(context.Background(), 9)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	svc.CloseWaiter(waiter)
	count, err = svc.GetUserWaitingCount(context.Background(), 9)
	require.NoError(t, err)
	require.Zero(t, count)
}

func TestWaitingQueueDepth_UserHardLimit(t *testing.T) {
	svc := NewConcurrencyService(&stubConcurrencyCacheForTest{})
	queueLimit := CalculateMaxWait(1) - 1
	require.Equal(t, 20, queueLimit)

	for i := 0; i < queueLimit; i++ {
		_, err := svc.EnqueueSlotWaiter(context.Background(), SlotTypeUser, 1, queueLimit, queueLimit)
		require.NoError(t, err)
	}
	_, err := svc.EnqueueSlotWaiter(context.Background(), SlotTypeUser, 1, queueLimit, queueLimit)
	require.ErrorIs(t, err, ErrSlotWaitQueueFull)
}

func TestCalculateMaxWait_Scenarios(t *testing.T) {
	tests := []struct {
		concurrency int
		expected    int
	}{
		{5, 25},    // 5 + 20
		{10, 30},   // 10 + 20
		{1, 21},    // 1 + 20
		{0, 21},    // min(1) + 20
		{-1, 21},   // min(1) + 20
		{-10, 21},  // min(1) + 20
		{100, 120}, // 100 + 20
	}
	for _, tt := range tests {
		result := CalculateMaxWait(tt.concurrency)
		require.Equal(t, tt.expected, result, "CalculateMaxWait(%d)", tt.concurrency)
	}
}
