package datasource

import (
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

const (
	// DefaultSyncTimeout keeps the historical behaviour for remote connectors.
	DefaultSyncTimeout = 2 * time.Hour
	// FullSyncTimeout is used for local directories and explicit full syncs.
	// A 20 GB directory with tens of thousands of documents can easily exceed
	// two hours once parsing and embedding are included; the cursor is still
	// checkpointed, so a longer ceiling does not make failures less recoverable.
	FullSyncTimeout = 8 * time.Hour

	firstErrorRetryDelay  = 15 * time.Minute
	secondErrorRetryDelay = time.Hour
	maxErrorRetryDelay    = 6 * time.Hour
)

// SyncTimeout returns the asynq hard timeout for a data source. Local folders
// always get the longer ceiling because even an "incremental" run does a full
// tree stat; explicit full syncs do too. Other connectors keep the old 2h
// behaviour unless their mode is full.
func SyncTimeout(ds *types.DataSource) time.Duration {
	if ds == nil {
		return DefaultSyncTimeout
	}
	if ds.Type == types.ConnectorTypeLocalFolder || ds.SyncMode == types.SyncModeFull {
		return FullSyncTimeout
	}
	return DefaultSyncTimeout
}

// ErrorRetryDelay returns the backoff after the given number of consecutive
// failures. Attempt 1 waits 15 minutes, attempt 2 waits an hour, and anything
// beyond that waits six hours. The scheduler uses this to keep a broken source
// from being retried every cron tick while still recovering without user action.
func ErrorRetryDelay(attempt int) time.Duration {
	switch {
	case attempt <= 1:
		return firstErrorRetryDelay
	case attempt == 2:
		return secondErrorRetryDelay
	default:
		return maxErrorRetryDelay
	}
}
