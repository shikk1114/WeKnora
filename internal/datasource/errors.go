package datasource

import (
	"errors"
	"fmt"
	"strings"
)

// Error definitions for datasource operations
var (
	// Connector errors
	ErrRateLimited        = errors.New("data source rate limited")
	ErrConnectorNil       = errors.New("connector is nil")
	ErrConnectorTypeEmpty = errors.New("connector type is empty")
	ErrConnectorNotFound  = errors.New("connector type not found in registry")

	// DataSource errors
	ErrDataSourceNotFound  = errors.New("data source not found")
	ErrDataSourceInvalid   = errors.New("data source configuration is invalid")
	ErrDataSourceNotActive = errors.New("data source is not active")
	ErrSyncAlreadyRunning  = errors.New("data source sync is already running")
	// [local-folder] 二开：强制重建是"忽略游标全量重灌"，一次就能把整库重新
	// 解析一遍。用户连点时每次都真的重灌，成本与重复劳动都不该发生，所以加
	// 冷却窗口：窗口内再次提交直接拒绝，并把剩余等待时间写进错误里。
	ErrForceRebuildTooSoon = errors.New("force rebuild is cooling down")

	// Configuration errors
	ErrInvalidConfig      = errors.New("invalid configuration")
	ErrInvalidCredentials = errors.New("invalid credentials")

	// [local-folder] 二开：非桌面形态不接受新的本地目录绑定。既有数据源
	// 仍可读取/同步/解绑，只是不能再新增或把别的类型改成它。
	ErrLocalFolderDisabled = errors.New("本地目录数据源仅在桌面版可用")

	// Sync errors
	ErrSyncFailed       = errors.New("sync operation failed")
	ErrSyncCanceled     = errors.New("sync operation was canceled")
	ErrFetchFailed      = errors.New("failed to fetch items from source")
	ErrResourceNotFound = errors.New("resource not found in source system")
	// ErrItemIngestFailed is returned by StreamHandler.Emit when one item failed
	// to ingest while the stream can still process other items. Connectors that
	// implement ItemFailureIsolatingConnector keep the item unadvanced in their
	// cursor and continue syncing remaining items and resources.
	ErrItemIngestFailed = errors.New("item ingest failed")

	// Knowledge base errors
	ErrKnowledgeBaseNotFound = errors.New("knowledge base not found")

	// Sync log errors
	ErrSyncLogNotFound = errors.New("sync log not found")
)

// PartialFetchError indicates that some resources were fetched successfully but
// others failed. The caller should process Items (if any), persist an updated
// cursor when provided, and surface Details to the user as a partial sync.
type PartialFetchError struct {
	Details []string
}

func (e *PartialFetchError) Error() string {
	if e == nil || len(e.Details) == 0 {
		return "partial fetch: some resources failed"
	}
	return fmt.Sprintf("partial fetch: %s", strings.Join(e.Details, "; "))
}
