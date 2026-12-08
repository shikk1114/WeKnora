package service

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// [local-folder] 二开：D6 僵尸 running 回收。
//
// 判定必须同时满足"跑了超过 2 小时"和"30 分钟没有进度心跳"，否则一个正在
// 慢慢跑的长同步会被误杀，下一次定时触发就会和它并发写同一批文档。
func TestReclaimStaleSyncLogsRequiresBothAgeAndSilence(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&types.SyncLog{}))

	// 生产写入一律是 UTC（CreateSyncLog / Checkpoint），测试也必须用 UTC，
	// 否则本地时间的上界会把 UTC 行整体错开 8 小时，掩盖误杀问题。
	now := time.Now().UTC()
	rows := []types.SyncLog{
		// 僵尸：3 小时前开始，2 小时没有进度。
		{ID: "stale", DataSourceID: "ds-1", Status: types.SyncLogStatusRunning, StartedAt: now.Add(-3 * time.Hour)},
		// 长但活着：3 小时前开始，5 分钟前还有 checkpoint 心跳。
		{ID: "alive", DataSourceID: "ds-2", Status: types.SyncLogStatusRunning, StartedAt: now.Add(-3 * time.Hour)},
		// 正常进行中：刚跑了 10 分钟。
		{ID: "fresh", DataSourceID: "ds-3", Status: types.SyncLogStatusRunning, StartedAt: now.Add(-10 * time.Minute)},
		// 已结束：不应被再次改写。
		{ID: "done", DataSourceID: "ds-4", Status: types.SyncLogStatusSuccess, StartedAt: now.Add(-5 * time.Hour)},
	}
	for i := range rows {
		require.NoError(t, db.Create(&rows[i]).Error)
	}
	require.NoError(t, db.Exec("UPDATE sync_logs SET updated_at = ? WHERE id = ?", now.Add(-2*time.Hour), "stale").Error)
	require.NoError(t, db.Exec("UPDATE sync_logs SET updated_at = ? WHERE id = ?", now.Add(-5*time.Minute), "alive").Error)
	require.NoError(t, db.Exec("UPDATE sync_logs SET updated_at = ? WHERE id = ?", now.Add(-9*time.Minute), "fresh").Error)

	svc := &HousekeepingService{db: db}
	svc.reclaimStaleSyncLogs(context.Background())

	var stale types.SyncLog
	require.NoError(t, db.First(&stale, "id = ?", "stale").Error)
	require.Equal(t, types.SyncLogStatusFailed, stale.Status)
	require.NotNil(t, stale.FinishedAt)
	require.Contains(t, stale.ErrorMessage, "Sync reclaimed")

	for _, id := range []string{"alive", "fresh"} {
		var log types.SyncLog
		require.NoError(t, db.First(&log, "id = ?", id).Error)
		require.Equal(t, types.SyncLogStatusRunning, log.Status, "%s must stay running", id)
	}

	var done types.SyncLog
	require.NoError(t, db.First(&done, "id = ?", "done").Error)
	require.Equal(t, types.SyncLogStatusSuccess, done.Status)
}
