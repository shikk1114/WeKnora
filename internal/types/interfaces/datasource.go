package interfaces

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
)

// DataSourceService defines the interface for data source management operations
type DataSourceService interface {
	// CreateDataSource creates a new data source configuration
	CreateDataSource(ctx context.Context, ds *types.DataSource) (*types.DataSource, error)

	// GetDataSource retrieves a data source by ID
	GetDataSource(ctx context.Context, id string) (*types.DataSource, error)

	// ListDataSources lists all data sources for a knowledge base
	ListDataSources(ctx context.Context, kbID string) ([]*types.DataSource, error)

	// UpdateDataSource updates an existing data source
	UpdateDataSource(ctx context.Context, ds *types.DataSource) (*types.DataSource, error)

	// PatchDataSourceSyncSettings writes only the selected sync settings.
	PatchDataSourceSyncSettings(
		ctx context.Context,
		before, after *types.DataSource,
		fields []string,
	) (
		*types.DataSource,
		error,
	)
	// DeleteDataSource deletes a data source (soft delete)
	DeleteDataSource(ctx context.Context, id string) error

	// UpdateDataSourceCredentials replaces the connector credential map.
	// DataSource credentials are per-connector atomic — there is no
	// individual-field PUT, the whole map gets replaced. Returns the updated
	// data source so the caller can re-fetch the redacted shape.
	UpdateDataSourceCredentials(
		ctx context.Context, id string, credentials map[string]interface{},
	) (*types.DataSource, error)

	// ClearDataSourceCredentials wipes the connector credential map.
	// Idempotent on already-empty credentials.
	ClearDataSourceCredentials(ctx context.Context, id string) error

	// ValidateConnection tests the connection to an external data source
	ValidateConnection(ctx context.Context, dsID string) error

	// ValidateCredentials tests connectivity using raw credentials without persisting anything.
	// This is used by the frontend "Test Connection" button before creating a data source.
	ValidateCredentials(ctx context.Context, connectorType string, credentials map[string]interface{}) error

	// ValidateLocalFolderSettings tests candidate settings without reading or
	// mutating a saved row. Editing a local-folder source must validate the new
	// root before /migrate-root, otherwise a renamed directory is checked
	// against the old (now missing) path and the migration can never be saved.
	ValidateLocalFolderSettings(ctx context.Context, settings map[string]interface{}) error

	// ListLocalFolderResourcesPreview lists the selectable folders under a
	// candidate root taken from the editor form, without reading the saved row.
	// Step 2 of the local-folder editor must list through the path the user just
	// typed: after the directory is renamed, listing through the stored root
	// fails, the picker stays empty, and the user can never reach /migrate-root.
	ListLocalFolderResourcesPreview(
		ctx context.Context, settings map[string]interface{}, parentID string,
	) ([]types.Resource, error)

	// ListAvailableResources lists resources available for sync in the external system.
	// parentID enables lazy loading: "" lists the top level, a resource ExternalID lists its children.
	ListAvailableResources(ctx context.Context, dsID string, parentID string) ([]types.Resource, error)

	// ListAvailableResourcesPage requests one page on connectors that support cursor pagination.
	ListAvailableResourcesPage(
		ctx context.Context, dsID, parentID, cursor string, pageSize int,
	) ([]types.Resource, string, error)

	// ResolveResourceAncestors returns the deduplicated ExternalIDs of every
	// ancestor that must be expanded to reveal the given (possibly deeply nested)
	// resources in a lazily-loaded picker. Used to restore an existing selection
	// when editing a data source.
	ResolveResourceAncestors(ctx context.Context, dsID string, resourceIDs []string) ([]string, error)

	// ManualSync triggers an immediate sync for a data source
	ManualSync(ctx context.Context, dsID string) (*types.SyncLog, error)

	// ForceRebuild 强制重建：忽略游标指纹，把数据源范围内全部文件重新登记并重新解析。
	// 低频维护动作，用于解析器/分片/向量模型变更后重建索引。
	ForceRebuild(ctx context.Context, dsID string) (*types.SyncLog, error)

	// RetryFailedDocuments 只重试本数据源下解析失败的文档，不触发全树扫描。
	// 返回提交重新解析的文档数。
	RetryFailedDocuments(ctx context.Context, dsID string) (int, error)

	// PurgeMissingLocalFolderDocuments 立即清理已超过保留期的失效文档（本地目录数据源）。
	// dryRun=true 只统计不删除。返回受影响文档数。
	PurgeMissingLocalFolderDocuments(ctx context.Context, dsID string, dryRun bool) (int, error)

	// CountMissingLocalFolderDocuments 统计本地目录数据源当前所有失效文档（不分是否到期）。
	CountMissingLocalFolderDocuments(ctx context.Context, dsID string) (int, error)

	// GetLocalFolderStatus 返回本地目录失效/已排除文档计数，limit>0 时附明细。
	GetLocalFolderStatus(ctx context.Context, dsID string, limit int) (*types.LocalFolderStatus, error)

	// PreviewLocalFolderFilterImpact 用候选 settings 做保存前只读影响面预览。
	PreviewLocalFolderFilterImpact(ctx context.Context, dsID string, settings map[string]interface{}) (*types.LocalFolderImpact, error)

	// MigrateLocalFolderRoot 把数据源指向新根目录，按相对路径承接旧文档。
	MigrateLocalFolderRoot(ctx context.Context, dsID string, settings map[string]interface{}) (adopted, missing int, err error)

	// PauseDataSource pauses a data source's scheduled syncs
	PauseDataSource(ctx context.Context, id string) error

	// ResumeDataSource resumes a paused data source
	ResumeDataSource(ctx context.Context, id string) error

	// GetSyncLogs retrieves sync history for a data source
	GetSyncLogs(ctx context.Context, dsID string, limit int, offset int) ([]*types.SyncLog, error)

	// GetSyncLog retrieves a specific sync log entry
	GetSyncLog(ctx context.Context, syncLogID string) (*types.SyncLog, error)

	// ProcessSync handles the actual sync operation (called by asynq task)
	ProcessSync(ctx context.Context, task *asynq.Task) error
}

// DataSourceRepository defines database access patterns for data sources
type DataSourceRepository interface { // Create inserts a new data source record
	Create(ctx context.Context, ds *types.DataSource) error

	// FindByID retrieves a data source by ID
	FindByID(ctx context.Context, id string) (*types.DataSource, error)

	// FindByKnowledgeBase lists all data sources for a knowledge base
	FindByKnowledgeBase(ctx context.Context, kbID string) ([]*types.DataSource, error)

	// Update updates an existing data source
	Update(ctx context.Context, ds *types.DataSource) error

	// UpdateStatus changes only the lifecycle status, leaving sync progress
	// written by an in-flight worker intact.
	UpdateStatus(ctx context.Context, id, status string) error

	// PatchSyncSettings updates named settings, checking the original config when replacing resource selection.
	PatchSyncSettings(ctx context.Context, ds *types.DataSource, expectedConfig types.JSON, fields []string) error

	// UpdateSyncState updates only fields produced by a sync run.
	UpdateSyncState(ctx context.Context, ds *types.DataSource) error

	// Delete performs a soft delete
	Delete(ctx context.Context, id string) error

	// FindActive retrieves all active data sources (used for scheduling)
	FindActive(ctx context.Context) ([]*types.DataSource, error)
}

// LocalFolderRootLister 是可选能力：仓储能列出同一租户下所有本地目录数据源时实现它。
// 单独开一个接口而不是塞进 DataSourceRepository，是为了不破坏既有测试替身；
// 服务层按类型断言使用，缺少该能力时只跳过多余的"根目录重叠"校验。
type LocalFolderRootLister interface {
	FindLocalFolderByTenant(ctx context.Context, tenantID uint64) ([]*types.DataSource, error)
}

// SyncLogRepository defines database access patterns for sync logs
type SyncLogRepository interface {
	// Create inserts a new sync log entry
	Create(ctx context.Context, log *types.SyncLog) error

	// FindByID retrieves a sync log by ID
	FindByID(ctx context.Context, id string) (*types.SyncLog, error)

	// FindByDataSource lists sync logs for a data source with pagination
	FindByDataSource(ctx context.Context, dsID string, limit int, offset int) ([]*types.SyncLog, error)

	// FindLatest retrieves the most recent sync log for a data source
	FindLatest(ctx context.Context, dsID string) (*types.SyncLog, error)

	// HasRunningSync checks if a data source has any sync currently in "running" status.
	// Used to prevent overlapping sync executions.
	HasRunningSync(ctx context.Context, dsID string) (bool, error)

	// Update updates an existing sync log entry
	Update(ctx context.Context, log *types.SyncLog) error

	// TouchRunningSync records worker acceptance before the first connector call.
	TouchRunningSync(ctx context.Context, log *types.SyncLog) (bool, error)

	// FinishUnqueuedSync settles an untouched log and, for a manual sync,
	// records the error only if the source still matches the submitted snapshot.
	FinishUnqueuedSync(ctx context.Context, log *types.SyncLog, source *types.DataSource) error

	// UpdateResult updates only fields produced by a sync run.
	UpdateResult(ctx context.Context, log *types.SyncLog) error

	// CancelPendingByDataSource marks all non-terminal sync logs for a data source as canceled.
	CancelPendingByDataSource(ctx context.Context, dsID string) error

	// CleanupOldLogs deletes expired terminal logs using each source's policy.
	// Failed logs of live sources are retained because they may be awaiting retry.
	// defaultRetentionDays applies to missing sources and unset policies.
	CleanupOldLogs(ctx context.Context, defaultRetentionDays int) error
}
