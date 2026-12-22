package types

import (
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrDataSourceSettingsConflict means the saved connector changed during a selection update.
var ErrDataSourceSettingsConflict = errors.New("data source configuration changed; reload before retrying")

// [local-folder] 二开：配置里缺 root_path 时返回该错误，读取端据此报"数据源未绑定目录"。
// ErrLocalFolderRootMissing means a local_folder data source has no usable
// root_path in its settings, so its references cannot be resolved to disk.
var ErrLocalFolderRootMissing = errors.New("local_folder data source has no root_path configured")

// Data source types and constants
const (
	// Connector types
	ConnectorTypeFeishu = "feishu"
	// ConnectorTypeLark is Feishu's international edition (open.larksuite.com).
	// It shares the Feishu connector; only the API host and tenant differ.
	ConnectorTypeLark = "lark"
	// ConnectorTypeFeishuDrive is the Feishu Drive (云盘) mode: syncs documents
	// under a user-supplied Drive folder_token, as opposed to a Wiki space.
	// Shares the feishu connector package; only resource enumeration + fetch differ.
	ConnectorTypeFeishuDrive = "feishu_drive"
	// ConnectorTypeLarkDrive is the Lark (international) Drive mode, the
	// international counterpart of ConnectorTypeFeishuDrive.
	ConnectorTypeLarkDrive   = "lark_drive"
	ConnectorTypeNotion      = "notion"
	ConnectorTypeConfluence  = "confluence"
	ConnectorTypeYuque       = "yuque"
	ConnectorTypeGitHub      = "github"
	ConnectorTypeGoogleDrive = "google_drive"
	ConnectorTypeOneDrive    = "onedrive"
	ConnectorTypeDingTalk    = "dingtalk"
	ConnectorTypeWecomDrive  = "wecom_drive"
	ConnectorTypeWebCrawler  = "web_crawler"
	ConnectorTypeSlack       = "slack"
	ConnectorTypeIMAP        = "imap"
	ConnectorTypeRSS         = "rss"
	ConnectorTypeGitLab      = "gitlab"
	ConnectorTypeIMA         = "ima"
	ConnectorTypeSeafile     = "seafile"
	ConnectorTypeNextcloud   = "nextcloud"
	// [local-folder] 二开：本地目录数据源类型。复用官方连接器框架（调度/日志/冲突策略/状态机），
	// 不新增任何数据表。
	// ConnectorTypeLocalFolder syncs a directory the user already keeps on this
	// machine. Items are ingested by reference: the file stays where it is (no
	// copy, no rename, no directory restructuring) and the knowledge row holds a
	// read-only "localfolder://" path instead of a stored copy.
	ConnectorTypeLocalFolder = "local_folder"

	// Sync modes
	SyncModeIncremental = "incremental"
	SyncModeFull        = "full"

	// Data source status
	DataSourceStatusActive  = "active"
	DataSourceStatusPaused  = "paused"
	DataSourceStatusError   = "error"
	DataSourceStatusDeleted = "deleted"

	// Sync log status
	SyncLogStatusRunning  = "running"
	SyncLogStatusSuccess  = "success"
	SyncLogStatusPartial  = "partial"
	SyncLogStatusFailed   = "failed"
	SyncLogStatusCanceled = "canceled"

	// Conflict resolution strategies
	ConflictStrategyOverwrite = "overwrite"
	ConflictStrategySkip      = "skip"
)

// DataSource represents a configured external data source for synchronization
type DataSource struct {
	// Unique identifier
	ID string `json:"id" gorm:"type:varchar(36);primaryKey"`

	// Workspace ID for multi-workspace isolation
	TenantID uint64 `json:"tenant_id" gorm:"index"`

	// Target knowledge base ID
	KnowledgeBaseID string `json:"knowledge_base_id" gorm:"index"`

	// User-friendly name
	Name string `json:"name"`

	// Connector type (feishu, notion, confluence, etc.)
	Type string `json:"type" gorm:"type:varchar(50);index"`

	// Encrypted configuration (API credentials, tokens, etc.)
	// Stored as JSON with AES-256-GCM encryption
	Config JSON `json:"config" gorm:"type:jsonb"`

	// Cron expression for scheduled syncs (e.g., "0 */6 * * *" = every 6 hours)
	SyncSchedule string `json:"sync_schedule"`

	// Sync mode: "incremental" (recommended) or "full"
	SyncMode string `json:"sync_mode" gorm:"type:varchar(20);default:'incremental'"`

	// Current status: active, paused, error
	Status string `json:"status" gorm:"type:varchar(32);default:'active'"`

	// Conflict resolution strategy: overwrite or skip
	ConflictStrategy string `json:"conflict_strategy" gorm:"type:varchar(32);default:'overwrite'"`

	// Whether to sync deletions from source
	SyncDeletions bool `json:"sync_deletions" gorm:"default:true"`

	// Last successful sync timestamp
	LastSyncAt *time.Time `json:"last_sync_at"`

	// Cursor or state for incremental sync (connector-specific)
	LastSyncCursor JSON `json:"last_sync_cursor" gorm:"type:jsonb"`

	// Summary of last sync result
	LastSyncResult JSON `json:"last_sync_result" gorm:"type:jsonb"`

	// Error message if status is "error"
	ErrorMessage string `json:"error_message"`

	// Consecutive sync failures since the last successful run. Used by the
	// scheduler to back off automatic retries instead of hammering a broken
	// source every cron tick.
	ErrorRetryCount int `json:"error_retry_count,omitempty" gorm:"default:0"`

	// Earliest time the scheduler may retry an error-state source. Nil means
	// retry on the next tick.
	ErrorRetryAt *time.Time `json:"error_retry_at,omitempty"`

	// Number of days to keep sync logs (default: 30)
	SyncLogRetentionDays int `json:"sync_log_retention_days" gorm:"default:30"`

	// Creation timestamp
	CreatedAt time.Time `json:"created_at"`

	// Last update timestamp
	UpdatedAt time.Time `json:"updated_at"`

	// Soft delete timestamp
	DeletedAt gorm.DeletedAt `json:"deleted_at" gorm:"index"`

	// Total items synced (not stored in DB, calculated on query)
	TotalItemsSynced int64 `json:"total_items_synced" gorm:"-"`

	// Latest sync log (not stored in DB, populated on query)
	LatestSyncLog *SyncLog `json:"latest_sync_log" gorm:"-"`

	// Headline sync log drives the card's "+N / ~N / -N" pills. It is the most
	// recent run in the last five that actually moved something, so a minute
	// schedule idling at "0 changes" does not erase the last real result.
	// Status and time still come from LatestSyncLog.
	HeadlineSyncLog *SyncLog `json:"headline_sync_log,omitempty" gorm:"-"`
}

// TableName specifies the table name for DataSource
func (d *DataSource) TableName() string {
	return "data_sources"
}

// BeforeCreate hook to generate UUID
func (d *DataSource) BeforeCreate(tx *gorm.DB) error {
	if d.ID == "" {
		d.ID = uuid.New().String()
	}
	return nil
}

// SyncLog records the execution of a sync task
type SyncLog struct {
	// Unique identifier
	ID string `json:"id" gorm:"type:varchar(36);primaryKey" extensions:"x-agent=sync_log_id"`

	// Reference to the data source
	DataSourceID string `json:"data_source_id" gorm:"index" extensions:"x-agent"`

	// Workspace ID
	TenantID uint64 `json:"tenant_id" gorm:"index"`

	// Sync status: running, success, partial, failed, canceled
	Status string `json:"status" gorm:"type:varchar(32);index" extensions:"x-agent"`

	// Sync start time
	StartedAt time.Time `json:"started_at" extensions:"x-agent"`

	// Sync completion time
	FinishedAt *time.Time `json:"finished_at" extensions:"x-agent"`

	// Total items fetched from source
	ItemsTotal int `json:"items_total" extensions:"x-agent"`

	// New items created in knowledge base
	ItemsCreated int `json:"items_created" extensions:"x-agent"`

	// Existing items updated
	ItemsUpdated int `json:"items_updated" extensions:"x-agent"`

	// Items deleted from knowledge base
	ItemsDeleted int `json:"items_deleted" extensions:"x-agent"`

	// Items skipped (no changes detected)
	ItemsSkipped int `json:"items_skipped" extensions:"x-agent"`

	// Items that failed to sync
	ItemsFailed int `json:"items_failed" extensions:"x-agent"`

	// Error details if status is "failed"
	ErrorMessage string `json:"error_message"`

	// Detailed sync result (JSON-encoded)
	Result JSON `json:"result" gorm:"type:jsonb"`

	// Creation timestamp (usually same as StartedAt)
	CreatedAt time.Time `json:"created_at"`

	// Last update timestamp
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName specifies the table name for SyncLog
func (s *SyncLog) TableName() string {
	return "sync_logs"
}

// BeforeCreate hook to generate UUID
func (s *SyncLog) BeforeCreate(tx *gorm.DB) error {
	if s.ID == "" {
		s.ID = uuid.New().String()
	}
	if s.StartedAt.IsZero() {
		s.StartedAt = time.Now().UTC()
	}
	return nil
}

// DataSourceConfig represents the unencrypted configuration structure
// Each connector type will have its own specific fields.
//
// Credential management lives in the dedicated /credentials subresource
// (see internal/handler/datasource_credentials.go). Secret values are never
// included in API responses — handlers serialize via dto.NewDataSourceResponse
// which strips the Credentials map by construction.
type DataSourceConfig struct {
	// Common fields applicable to most connectors
	Type string `json:"type"`

	// OAuth/API credentials (varies by connector)
	Credentials map[string]interface{} `json:"credentials"`

	// Selected resource IDs to sync (e.g., folder IDs, space IDs)
	ResourceIDs []string `json:"resource_ids"`

	// Connector-specific configuration
	Settings map[string]interface{} `json:"settings"`
}

// HasCredentials reports whether the credentials map carries any value at
// all. Used by the Update path and by the credential subresource to decide
// whether to run live-connector validation.
func (d DataSourceConfig) HasCredentials() bool {
	return len(d.Credentials) > 0
}

// HasConfiguredCredentials reports whether user-facing secret credentials are
// stored. RSS feed URLs are non-secret configuration (settings); only
// auth_headers count as credentials for that connector.
func (d DataSourceConfig) HasConfiguredCredentials(connectorType string) bool {
	if len(d.Credentials) == 0 {
		return false
	}
	switch connectorType {
	case ConnectorTypeRSS:
		raw, ok := d.Credentials["auth_headers"]
		if !ok {
			return false
		}
		s, ok := raw.(string)
		return ok && strings.TrimSpace(s) != ""
	default:
		return len(d.Credentials) > 0
	}
}

// StripNonSecretCredentials removes non-secret values mistakenly stored in the
// credentials map before persistence.
func (d *DataSourceConfig) StripNonSecretCredentials(connectorType string) {
	if d == nil || d.Credentials == nil {
		return
	}
	switch connectorType {
	case ConnectorTypeRSS:
		delete(d.Credentials, "feed_urls")
		if len(d.Credentials) == 0 {
			d.Credentials = nil
		}
	}
}

// Resource represents a syncable resource (document, folder, space) from external system
type Resource struct {
	// Unique identifier in the external system
	ExternalID string `json:"external_id" extensions:"x-agent"`

	// Display name
	Name string `json:"name" extensions:"x-agent"`

	// Resource type (document, folder, space, page, etc.)
	Type string `json:"type" extensions:"x-agent"`

	// Optional description
	Description string `json:"description" extensions:"x-agent"`

	// URL to access in external system
	URL string `json:"url"`

	// Last modified time in external system
	ModifiedAt time.Time `json:"modified_at"`

	// For hierarchical resources (parent ID if applicable)
	ParentID string `json:"parent_id,omitempty" extensions:"x-agent"`

	// Whether this resource has children that can be expanded
	HasChildren bool `json:"has_children,omitempty" extensions:"x-agent"`

	// Additional metadata
	Metadata map[string]interface{} `json:"metadata,omitempty"`
}

// FetchedItem represents a single document/content item fetched from external source
type FetchedItem struct {
	// RetryOnFailure requires streaming ingestion to reject recorded failures
	// before a connector checkpoints this item. Existing connectors retain their
	// best-effort handling unless they explicitly opt in.
	RetryOnFailure bool `json:"retry_on_failure,omitempty"`

	// Unique ID in the external system
	ExternalID string `json:"external_id"`

	// Title of the content
	Title string `json:"title"`

	// Content in bytes (Markdown format preferred)
	Content []byte `json:"content"`

	// MIME type (text/markdown, text/html, application/pdf, etc.)
	ContentType string `json:"content_type"`

	// Suggested file name
	FileName string `json:"file_name"`

	// Original URL in external system
	URL string `json:"url"`

	// When last modified in external system
	UpdatedAt time.Time `json:"updated_at"`

	// When created in external system. Zero when the source does not expose it.
	CreatedAt time.Time `json:"created_at"`

	// Additional metadata to preserve
	Metadata map[string]string `json:"metadata"`

	// Whether the item was deleted in the source
	IsDeleted bool `json:"is_deleted"`

	// [local-folder] 二开：文件仍在磁盘上，但当前过滤规则把它挡在扫描范围外。
	// 它与 IsDeleted 互斥：已排除文档保留索引、停用召回，不进保留期清理；
	// 规则恢复后重新登记并恢复召回。
	Excluded        bool   `json:"excluded,omitempty"`
	ExclusionReason string `json:"exclusion_reason,omitempty"`

	// Source resource ID (e.g., folder ID this document belongs to)
	SourceResourceID string `json:"source_resource_id"`

	// ReplacesSubtree, when true, tells ingestion to reconcile this item's
	// sub-items: after the parent is (re)ingested, every existing knowledge item
	// whose external_id starts with SubtreeChildPrefix(ExternalID) that is NOT
	// listed in SubtreeKeep is deleted as stale. Used by connectors that fan one
	// source node out into a parent document plus attachment/image sub-items
	// (e.g. Feishu docx).
	//
	// PRECONDITIONS the sweep relies on — a connector setting this MUST honour:
	//   1. Child external_ids are built with SubtreeChildID, so they share the
	//      '#' prefix the sweep matches. A child ID without that prefix is never
	//      swept (silently orphaned); an unrelated item that happens to start
	//      with the prefix would be wrongly swept.
	//   2. The parent is emitted (streaming) / listed (batch) no later than its
	//      children, and SubtreeKeep already names every still-present child when
	//      the parent is ingested. The sweep runs at parent-ingest time against
	//      the PRIOR sync's children, so a child emitted after its parent's sweep
	//      but absent from SubtreeKeep could be deleted right after being added.
	ReplacesSubtree bool `json:"replaces_subtree,omitempty"`

	// SubtreeKeep lists the external_ids of sub-items that still exist in the
	// source this sync. Consulted only when ReplacesSubtree is true: the sweep
	// preserves these children even if they could not be re-ingested this cycle
	// (transient download/parse failure, or an unclassifiable filename), so a
	// still-present attachment never loses its previously-synced good copy. Only
	// children absent from this set — genuinely removed from the source — are
	// swept.
	//
	// CONTRACT: an empty (or nil) SubtreeKeep with ReplacesSubtree=true means
	// "keep nothing" and sweeps EVERY existing child under the prefix. That is
	// correct for a node whose attachments all vanished, so a connector setting
	// ReplacesSubtree MUST populate SubtreeKeep with every child still present.
	// The field is consumed in-process (fetch → ingest, no serialization), so
	// nil and empty are equivalent here; the omitempty tag is for API/debug
	// exposure only and must not be relied on to distinguish "unset" from "empty".
	SubtreeKeep []string `json:"subtree_keep,omitempty"`

	// [local-folder] 二开：以下三个字段是"引用式条目"的载体；官方连接器不填，
	// 因此对既有 FetchedItem 序列化与消费链路无影响（omitempty）。
	// LocalPath marks an item whose bytes stay on the user's disk instead of
	// travelling through Content or URL. It is the cleaned, '/'-separated path
	// relative to the data source root (ConnectorTypeLocalFolder). Content must
	// be empty: ingestion registers a read-only reference and never copies,
	// renames or restructures the file.
	LocalPath string `json:"local_path,omitempty"`

	// LocalSize and LocalModTime describe the referenced file. Size fills the
	// knowledge row and quota accounting; ModTime drives incremental sync and
	// "changed on disk" detection.
	LocalSize    int64     `json:"local_size,omitempty"`
	LocalModTime time.Time `json:"local_mod_time,omitempty"`
}

// [local-folder] 二开：登记引用式文件时的入参，只描述"哪个数据源下的哪个相对路径"。
// ExternalFileRef describes one file that is referenced in place instead of
// being ingested as a copy. RelPath is always '/'-separated and relative to the
// bound data source root; FileName is the display name (base name), FolderPath
// the knowledge-side folder used for the UI tree.
type ExternalFileRef struct {
	DataSourceID string
	RelPath      string
	FileName     string
	FolderPath   string
	Size         int64
	ModTime      time.Time
}

// SubtreeChildID builds the external_id of a sub-item fanned out from a parent
// source node — e.g. a docx node's attachment or embedded image. The shape is
// "<parentExternalID>#<kind>#<token>". The '#' separator is the contract the
// subtree sweep depends on (see SubtreeChildPrefix and FetchedItem.ReplacesSubtree):
// producers MUST build child IDs with this helper so the producer and the sweep
// consumer share one source of truth. kind is a short discriminator ("file",
// "image"); token is the source system's id for the child and is assumed to be
// '#'-free (Feishu/Notion/etc. tokens are).
func SubtreeChildID(parentExternalID, kind, token string) string {
	return parentExternalID + "#" + kind + "#" + token
}

// SubtreeChildPrefix is the external_id prefix that matches every child of a
// parent node built with SubtreeChildID. The sweep deletes prior children whose
// external_id starts with this prefix and are absent from SubtreeKeep. It must
// move in lockstep with SubtreeChildID: both encode the same '#' separator.
func SubtreeChildPrefix(parentExternalID string) string {
	return parentExternalID + "#"
}

// SyncCursor represents the position/state for incremental sync
// Connector-specific structure allows flexibility
type SyncCursor struct {
	// Timestamp of last sync
	LastSyncTime time.Time `json:"last_sync_time"`

	// Connector-specific cursor (e.g., pagination token, offset, etc.)
	ConnectorCursor map[string]interface{} `json:"connector_cursor"`

	// Hash of the last full sync to detect schema changes
	LastSchemaHash string `json:"last_schema_hash"`
}

// SyncSkipReason describes files the scanner intentionally skipped, with a
// bounded sample of relative paths. Unlike per-item failures these do not make
// the sync fail, but users need to know why files did not enter the KB.
type SyncSkipReason struct {
	Key     string   `json:"key"`
	Count   int      `json:"count"`
	Samples []string `json:"samples,omitempty"`
}

// SyncResult summarizes the outcome of a sync operation
type SyncResult struct {
	// Total items processed
	Total int `json:"total"`

	// Items created
	Created int `json:"created"`

	// Items updated
	Updated int `json:"updated"`

	// Items deleted
	Deleted int `json:"deleted"`

	// Items skipped (no changes)
	Skipped int `json:"skipped"`

	// Items that failed
	Failed int `json:"failed"`

	// Scan-level skip reasons (unsupported extension, too large, hidden, etc.).
	// These are not per-document failures; they explain why files never entered
	// the pipeline.
	SkipReasons []SyncSkipReason `json:"skip_reasons,omitempty"`

	// Deleted items whose KB deletion failed (a subset of Failed). Past the
	// connector cursor, so normally only a later full sync retries them.
	DeletionFailed int `json:"deletion_failed,omitempty"`

	// [local-folder] 二开：因过滤规则收窄而退出扫描范围、但仍保留索引的文档数。
	Excluded int `json:"excluded,omitempty"`

	// [local-folder] 二开：扫描到但指纹未变、因而没有重新解析的条目数。
	// 单独成字段而不是并入 Total/Skipped：Total/Skipped 只统计本轮真正进入
	// 处理管道的条目，日志抽屉用独立一行展示这部分，避免"扫了 244 个、一个没变"
	// 的轮次显示成 total=0，让人分不清"没扫到"和"扫到了没变化"。
	Unchanged int `json:"unchanged,omitempty"`

	// 已排除文档样本（capped），用于同步日志与影响面核对。
	ExcludedItems []SyncExcludedItem `json:"excluded_items,omitempty"`

	// Per-item failure samples (capped), shown in the sync-log UI.
	Errors []SyncItemError `json:"errors,omitempty"`

	// Per-item source-deletion samples (capped), shown in the sync-log UI.
	DeletedItems []SyncDeletedItem `json:"deleted_items,omitempty"`

	// Updated cursor for next incremental sync
	NextCursor *SyncCursor `json:"next_cursor,omitempty"`
}

// MetaKeySelectedResourceDeleted marks an IsDeleted FetchedItem emitted when a
// directly selected resource in config.resource_ids has been deleted upstream.
const MetaKeySelectedResourceDeleted = "selected_resource_deleted"

// [local-folder] 二开：本地目录源文件消失时写到文档 metadata 的标记。
// 它把"源文件不在了"与"用户手动停用了这篇文档"区分开：
// 只有带这个标记的文档，才会在源文件回到原路径时被同步自动恢复。
const MetaKeyLocalFolderSourceMissing = "local_folder_source_missing"

// [local-folder] 二开：文件仍在磁盘上，但被当前过滤规则排除。
// 与 source_missing 互斥：excluded 只停用召回、保留索引，不计入保留期清理；
// 规则恢复后同步会清除该标记并恢复召回。
const MetaKeyLocalFolderExcluded = "local_folder_excluded"

// [local-folder] 二开：登记引用时把数据源的根目录一起写进文档 metadata。
// 解绑后重新绑定同一目录时，只有根目录一致才"认领"遗留文档行（改指向、不新增），
// 换绑到另一份同名目录时按新文件处理，避免把旧文档偷偷指向别处的同名文件。
const MetaKeyLocalFolderRoot = "local_folder_root"

// [local-folder] 二开：登记时记下文件的修改时间（Unix 纳秒）。
// 文件改名后 mtime 不变、旧路径消失，用它把新旧两条路径认成同一份文件；
// 只比大小不够——同一目录里同大小的文件很容易有多份。
const MetaKeyLocalFolderModified = "local_modified"

// [local-folder] 二开：登记时记下内容指纹（大小 + 首尾各 4KB 的 SHA-256 前缀）。
// "移动 + 改名"时旧文件名已经对不上，只能靠它证明新路径就是原来那份文件；
// 没有指纹的旧行不参与这类匹配，宁可退化为删 + 新建。
const MetaKeyLocalFolderContentFP = "local_content_fp"

// [local-folder] 二开：用户在界面上把文档从知识库移除、但磁盘文件保留时打的墓碑标记。
// 软删行保留这个标记，同步遇到同路径同内容的文件就不再重新登记回来；
// 文件大小或修改时间变了，说明是"另一份内容"，放弃墓碑、按新文件重建。
const MetaKeyLocalFolderUserRemoved = "local_folder_user_removed"

// [local-folder] 二开：目录被解绑后给遗留文档行打的标记。
// 文档与索引都保留，但原文件已无法访问；重绑同一目录并认领时清除。
const MetaKeyLocalFolderUnbound = "local_folder_unbound"

// SyncDeletedItem records one document or selected resource deleted in the
// external source system, surfaced in the sync-log drawer and resource picker.
type SyncDeletedItem struct {
	ExternalID       string `json:"external_id,omitempty"`
	SourceResourceID string `json:"source_resource_id,omitempty"`
	Title            string `json:"title,omitempty"`
}

// SyncExcludedItem is one document that left the scan scope because of a
// current filter, while its source file is still on disk.
type SyncExcludedItem struct {
	ExternalID string `json:"external_id,omitempty"`
	Title      string `json:"title,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// LocalFolderDocument 描述一篇本地目录文档在“失效/已排除”维度上的状态。
type LocalFolderDocument struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	ExternalID     string `json:"external_id"`
	LocalPath      string `json:"local_path"`
	State          string `json:"state"` // missing | excluded
	MissingSince   string `json:"missing_since,omitempty"`
	ExcludedReason string `json:"excluded_reason,omitempty"`
	Expired        bool   `json:"expired"`
}

// LocalFolderImpact 是保存新过滤规则前的只读影响面预览。
type LocalFolderImpact struct {
	Excluded int                     `json:"excluded"`
	Items    []LocalFolderImpactItem `json:"items,omitempty"`
}

type LocalFolderImpactItem struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// LocalFolderStatus 是数据源卡片与清理确认框共用的一次性汇总。
type LocalFolderStatus struct {
	Missing       int `json:"missing"`
	Excluded      int `json:"excluded"`
	Expired       int `json:"expired"`
	RetentionDays int `json:"retention_days"`
	// NextExpiryAt 是最近一篇“尚未到期”的失效文档的到期时间（RFC3339）。
	// 清理干跑返回 0 时，界面用它解释“还要等多久”，而不是只给一句没有到期文档。
	NextExpiryAt string                `json:"next_expiry_at,omitempty"`
	Items        []LocalFolderDocument `json:"items,omitempty"`
	Total        int                   `json:"total"`
}

// SyncItemError is one user-facing failure sample. It carries a stable i18n
// Code (+ interpolation Params) so the frontend localises it to the viewer's
// language, plus a Message fallback for clients without the key. The raw API
// status/body/log_id is never stored here — that stays in the server logs.
type SyncItemError struct {
	// Title is the document title (user content, not translated).
	Title string `json:"title,omitempty"`
	// Code is a stable key the frontend maps to a localized string, e.g.
	// "feishu_rate_limited" → datasource.syncError.feishu_rate_limited.
	Code string `json:"code,omitempty"`
	// Params are interpolation values for the localized string, e.g. {"code":"1663"}.
	Params map[string]string `json:"params,omitempty"`
	// Message is a human fallback used when the client has no i18n key for Code.
	Message string `json:"message,omitempty"`
}

// Display renders the sample as a single plain string for server-side use
// (logs, fatal-error detail). The localised UI string is built on the frontend
// from Code/Params; this is only a non-localised fallback.
func (e SyncItemError) Display() string {
	switch {
	case e.Title != "" && e.Message != "":
		return e.Title + ": " + e.Message
	case e.Message != "":
		return e.Message
	default:
		return e.Title
	}
}

// UnmarshalJSON keeps old sync logs readable: historically each error was a
// plain JSON string, so a bare string decodes into Message.
func (e *SyncItemError) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		e.Message = s
		return nil
	}
	type alias SyncItemError
	var a alias
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*e = SyncItemError(a)
	return nil
}

// DataSourceSyncPayload represents the asynq task payload for data source sync
type DataSourceSyncPayload struct {
	TracingContext
	Initiator TaskInitiator `json:"initiator,omitempty"`
	// Trigger distinguishes a user-requested run from a scheduler-created run.
	Trigger string `json:"trigger,omitempty"`
	// Language is the requester's locale for manual syncs; scheduled syncs
	// leave it empty and use the deployment default.
	Language string `json:"language,omitempty"`

	// Data source ID to sync
	DataSourceID string `json:"data_source_id"`

	// Workspace ID
	TenantID uint64 `json:"tenant_id"`

	// Sync log ID (for tracking)
	SyncLogID string `json:"sync_log_id"`

	// Force full sync even if incremental mode is configured
	ForceFull bool `json:"force_full"`

	// Maximum number of items to fetch (0 = unlimited)
	MaxItems int `json:"max_items,omitempty"`
}

// ToJSON converts a DataSourceConfig to the JSON blob stored in
// DataSource.Config.
//
// When SYSTEM_AES_KEY is configured, every string value inside
// Credentials is AES-256-GCM encrypted before serialization. Non-string
// values (numbers, bools, nested objects) pass through untouched. This is
// the only write path through which credentials reach the DB (the GORM
// JSON type itself is a byte passthrough), so encrypting here is
// sufficient to keep DataSource.Config at rest fully encrypted.
//
// Encryption operates on a shallow copy of Credentials to avoid mutating
// the caller's in-memory map (subsequent reads would otherwise see
// ciphertext).
func (d *DataSourceConfig) ToJSON() (JSON, error) {
	if d == nil {
		return nil, nil
	}
	out := *d
	if key := utils.GetAESKey(); key != nil && len(out.Credentials) > 0 {
		encCreds := make(map[string]interface{}, len(out.Credentials))
		for k, v := range out.Credentials {
			if s, ok := v.(string); ok && s != "" {
				if enc, err := utils.EncryptAESGCM(s, key); err == nil {
					encCreds[k] = enc
					continue
				}
			}
			encCreds[k] = v
		}
		out.Credentials = encCreds
	}
	bytes, err := json.Marshal(&out)
	if err != nil {
		return nil, err
	}
	return JSON(bytes), nil
}

// ToJSON converts a value to JSON type
func (r *SyncCursor) ToJSON() (JSON, error) {
	if r == nil {
		return nil, nil
	}
	bytes, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return JSON(bytes), nil
}

// ToJSON converts a value to JSON type
func (r *SyncResult) ToJSON() (JSON, error) {
	if r == nil {
		return nil, nil
	}
	bytes, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return JSON(bytes), nil
}

// ParseConfig deserializes DataSource.Config and decrypts any encrypted
// Credentials entries.
//
// DecryptStoredSecret transparently handles three cases per credential:
//   - empty string: untouched
//   - legacy plaintext (no enc:v1: prefix): returned as-is, so historical
//     rows continue to work without a migration step
//   - enc:v1: encrypted: decrypted with SYSTEM_AES_KEY; missing/rotated
//     key surfaces as an error so we fail loudly rather than handing
//     ciphertext to the upstream connector as the credential
func (d *DataSource) ParseConfig() (*DataSourceConfig, error) {
	if len(d.Config) == 0 {
		return nil, nil
	}
	var config DataSourceConfig
	if err := json.Unmarshal(d.Config, &config); err != nil {
		return nil, err
	}
	for k, v := range config.Credentials {
		s, ok := v.(string)
		if !ok || s == "" {
			continue
		}
		if plain, ok := utils.DecryptStoredSecretLenient(s); ok {
			config.Credentials[k] = plain
			continue
		}
		// Same rationale as the other Scan paths: don't fail the load —
		// blank the field so the row stays visible. ParseConfig callers
		// then see an empty credential string; HasCredentials() returns
		// false; the UI surfaces "credential not configured" and the
		// user can re-enter without losing the rest of the data source.
		log.Printf(
			"[crypto] datasource credential %q: decrypt failed (SYSTEM_AES_KEY missing/rotated?), treating as unconfigured",
			k,
		)
		config.Credentials[k] = ""
	}
	return &config, nil
}

// ParseSyncCursor parses the cursor JSON
func (d *DataSource) ParseSyncCursor() (*SyncCursor, error) {
	if len(d.LastSyncCursor) == 0 {
		return nil, nil
	}
	var cursor SyncCursor
	if err := json.Unmarshal(d.LastSyncCursor, &cursor); err != nil {
		return nil, err
	}
	return &cursor, nil
}

// ParseSyncResult parses the result JSON
func (d *DataSource) ParseSyncResult() (*SyncResult, error) {
	if len(d.LastSyncResult) == 0 {
		return nil, nil
	}
	var result SyncResult
	if err := json.Unmarshal(d.LastSyncResult, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// ParseSyncLogResult parses the result JSON from sync log
func (s *SyncLog) ParseResult() (*SyncResult, error) {
	if len(s.Result) == 0 {
		return nil, nil
	}
	var result SyncResult
	if err := json.Unmarshal(s.Result, &result); err != nil {
		return nil, err
	}
	return &result, nil
}
