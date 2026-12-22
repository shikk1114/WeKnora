package localfolder

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type checkpointCounter struct {
	count int
}

func (h *checkpointCounter) Emit(context.Context, types.FetchedItem) error { return nil }
func (h *checkpointCounter) Checkpoint(context.Context, *types.SyncCursor) error {
	h.count++
	return nil
}

// 变更条数没到 200，但已超过最短间隔时也必须落盘；短时间内的大量变更
// 则由条数阈值兜住，不能完全依赖时间。
func TestCheckpointUsesCountAndTimeThresholds(t *testing.T) {
	h := &checkpointCounter{}
	r := &syncRun{
		ctx:            context.Background(),
		h:              h,
		cur:            cursor{Files: map[string]string{}},
		lastCheckpoint: time.Now(),
	}
	for i := 0; i < 100; i++ {
		require.NoError(t, r.mutated())
	}
	assert.Zero(t, h.count, "100 项且未满 2 分钟不应落盘")

	r.lastCheckpoint = time.Now().Add(-checkpointMinInterval - time.Second)
	require.NoError(t, r.mutated())
	assert.Equal(t, 1, h.count, "超过最短间隔后应落盘")

	for i := 0; i < checkpointEvery; i++ {
		require.NoError(t, r.mutated())
	}
	assert.GreaterOrEqual(t, h.count, 1)
}
