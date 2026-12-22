package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalSyncConcurrencyFromEnv(t *testing.T) {
	t.Setenv("WEKNORA_LOCAL_SYNC_CONCURRENCY", "3")
	assert.Equal(t, 3, localSyncConcurrency())
	t.Setenv("WEKNORA_LOCAL_SYNC_CONCURRENCY", "99")
	assert.Equal(t, 4, localSyncConcurrency())
	t.Setenv("WEKNORA_LOCAL_SYNC_CONCURRENCY", "bad")
	assert.Equal(t, 1, localSyncConcurrency())
	t.Setenv("WEKNORA_LOCAL_SYNC_CONCURRENCY", "")
	assert.Equal(t, 1, localSyncConcurrency())
}

// 第二个同步必须等第一个释放槽位，不能两个大目录同时扫。
func TestAcquireLocalSyncSlotBlocks(t *testing.T) {
	svc := &DataSourceService{localSyncSlots: make(chan struct{}, 1)}
	release, err := svc.acquireLocalSyncSlot(context.Background())
	require.NoError(t, err)

	got := make(chan struct{})
	go func() {
		r, err := svc.acquireLocalSyncSlot(context.Background())
		if err == nil {
			r()
			close(got)
		}
	}()

	select {
	case <-got:
		t.Fatal("second acquire should block while slot is held")
	case <-time.After(100 * time.Millisecond):
	}

	release()
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("second acquire did not proceed after release")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = svc.acquireLocalSyncSlot(ctx)
	assert.ErrorIs(t, err, context.Canceled)
}
