package datasource

import (
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
)

func TestSyncTimeoutForLocalFolderAndFullSync(t *testing.T) {
	local := &types.DataSource{Type: types.ConnectorTypeLocalFolder, SyncMode: types.SyncModeIncremental}
	assert.Equal(t, FullSyncTimeout, SyncTimeout(local))

	full := &types.DataSource{Type: types.ConnectorTypeFeishu, SyncMode: types.SyncModeFull}
	assert.Equal(t, FullSyncTimeout, SyncTimeout(full))

	incremental := &types.DataSource{Type: types.ConnectorTypeFeishu, SyncMode: types.SyncModeIncremental}
	assert.Equal(t, DefaultSyncTimeout, SyncTimeout(incremental))
}

func TestErrorRetryDelayBacksOff(t *testing.T) {
	assert.Equal(t, 15*time.Minute, ErrorRetryDelay(1))
	assert.Equal(t, time.Hour, ErrorRetryDelay(2))
	assert.Equal(t, 6*time.Hour, ErrorRetryDelay(3))
	assert.Equal(t, 6*time.Hour, ErrorRetryDelay(10))
}
