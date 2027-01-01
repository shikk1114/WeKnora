package datasource

import (
	"context"
	"strings"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/types"
)

// [local-folder] 二开：本地目录连接器读的是"这台机器上的路径"，只有在后端与
// 用户同机（桌面壳，desktop build tag）时才有意义。Web / 企业部署里暴露它，
// 等于把一个"按路径读本机任意目录"的入口开给远程用户，因此进程级默认关闭，
// 由 container 在启动时按桌面形态（或显式环境变量）打开。
//
// 默认值保持 true 是为了不改变既有单测与库内既有数据源的可用性；真正的
// 生产判断只发生在 container 的 registerLocalFolderAvailability 一处。
var localFolderEnabled atomic.Bool

func init() {
	localFolderEnabled.Store(true)
}

// SetLocalFolderEnabled publishes the process-wide availability of the
// local-folder connector. Container wiring owns this value.
func SetLocalFolderEnabled(enabled bool) {
	localFolderEnabled.Store(enabled)
}

// LocalFolderEnabled reports whether new local-folder bindings are allowed.
func LocalFolderEnabled() bool {
	return localFolderEnabled.Load()
}

// Connector is the interface that all external data source connectors must implement.
// Each connector (Feishu, Notion, Confluence, etc.) provides an implementation of this interface.
type Connector interface {
	// Type returns the connector type identifier (e.g., "feishu", "notion")
	Type() string

	// Validate verifies that the provided configuration is valid by testing connectivity
	// and checking credentials. Returns error if validation fails.
	Validate(ctx context.Context, config *types.DataSourceConfig) error

	// ListResources lists available resources that can be synced (documents, spaces, folders, etc.)
	// Returns a list of Resource objects that the user can select for syncing.
	//
	// parentID controls lazy (on-demand) loading of hierarchical resources:
	//   - parentID == "" → return the top-level resources (e.g. Feishu wiki spaces).
	//   - parentID != "" → return only the direct children of that resource.
	// Connectors whose listing is already flat or returns the full tree in a single
	// call may ignore parentID for the root call and return an empty slice for any
	// non-empty parentID.
	ListResources(ctx context.Context, config *types.DataSourceConfig, parentID string) ([]types.Resource, error)

	// ResolveResourceAncestors resolves, for each of the given resource IDs, the
	// ExternalIDs of every ancestor whose direct children must be loaded so a
	// lazily-loaded picker can reveal a pre-existing (possibly deeply nested)
	// selection. The returned set is deduplicated and unordered.
	//
	// It exists so connectors that load their tree one level at a time (e.g. the
	// Feishu wiki) can expose, in O(depth) per selection, the path back to the
	// root without re-traversing the whole tree. Connectors that already return
	// the full tree (Notion) or a flat list (Yuque) have nothing to reveal and
	// return an empty slice.
	ResolveResourceAncestors(
		ctx context.Context, config *types.DataSourceConfig, resourceIDs []string,
	) ([]string, error)

	// FetchAll performs a full sync of the specified resources.
	// Returns all items from the given resource IDs.
	FetchAll(ctx context.Context, config *types.DataSourceConfig, resourceIDs []string) ([]types.FetchedItem, error)

	// FetchIncremental performs an incremental sync based on the provided cursor.
	// Returns items that have changed since the last sync, a new cursor for the next sync,
	// and an error if the operation fails.
	FetchIncremental(ctx context.Context, config *types.DataSourceConfig, cursor *types.SyncCursor) ([]types.FetchedItem, *types.SyncCursor, error)
}

// PagedResourceConnector exposes a single page for interactive browsing.
// A non-empty next cursor indicates more pages, even when all items in this
// page were filtered out. The cursor belongs to the same source and parent.
type PagedResourceConnector interface {
	Connector
	ListResourcesPage(
		ctx context.Context, config *types.DataSourceConfig, parentID, cursor string, pageSize int,
	) ([]types.Resource, string, error)
}

// ValidateCredentials uses a discovery-only check when the connector offers one.
// Other connectors use their regular configuration validation.
func ValidateCredentials(ctx context.Context, connector Connector, config *types.DataSourceConfig) error {
	if validator, ok := connector.(interface {
		ValidateCredentials(context.Context, *types.DataSourceConfig) error
	}); ok {
		return validator.ValidateCredentials(ctx, config)
	}
	return connector.Validate(ctx, config)
}

// StreamHandler receives items and progress checkpoints emitted during a
// streaming fetch. The service implements it to ingest each item as it arrives
// (bounding memory to one item instead of the whole wiki) and to persist the
// connector cursor at page boundaries, so a sync that times out mid-traversal
// resumes from the last checkpoint instead of restarting from scratch
// (Tencent/WeKnora#2136).
type StreamHandler interface {
	// Emit ingests a single fetched item. Returning an error aborts the
	// stream: the connector stops fetching and propagates the error, since a
	// failed ingest means the sync is failing and further API calls are wasted.
	Emit(ctx context.Context, item types.FetchedItem) error

	// Checkpoint persists the cursor reached so far. The cursor is only valid
	// for the duration of the call (the connector may keep mutating its backing
	// maps afterwards), so implementations must serialize it synchronously.
	//
	// The cursor MUST be a complete resumable snapshot, not a delta: resuming
	// from it must reproduce all progress so far. This is what lets the service
	// treat a checkpoint as a safe restart point and, for a full sync, drop the
	// prior baseline without losing already-synced state.
	Checkpoint(ctx context.Context, cursor *types.SyncCursor) error
}

// StreamingConnector is an optional interface. Connectors that implement it let
// the service interleave fetch→ingest→checkpoint so a large sync persists
// incrementally and resumes after a timeout, rather than holding every item in
// memory and losing all progress on retry. Connectors that do not implement it
// fall back to FetchAll / FetchIncremental unchanged.
type StreamingConnector interface {
	Connector

	// FetchStream walks the configured resources starting from cursor (nil =
	// from the beginning / full sync), calling h.Emit for each changed item and
	// h.Checkpoint at page boundaries. It returns the final cursor for the next
	// sync. Nodes already recorded in cursor at their current edit time are
	// skipped, which is what makes a resumed sync converge.
	FetchStream(
		ctx context.Context, config *types.DataSourceConfig,
		cursor *types.SyncCursor, h StreamHandler,
	) (*types.SyncCursor, error)
}

// FullStreamingConnector lets a streaming connector re-fetch every item while
// retaining the previous cursor exclusively for safe deletion reconciliation.
type FullStreamingConnector interface {
	StreamingConnector

	FetchFullStream(
		ctx context.Context, config *types.DataSourceConfig,
		cursor *types.SyncCursor, h StreamHandler,
	) (*types.SyncCursor, error)
}

// ItemFailureIsolatingConnector is an optional interface for streaming
// connectors whose cursor tracks items independently (such as a per-node or
// per-file map rather than a linear offset or commit SHA).
//
// When implemented and returning true, StreamHandler.Emit may return an error
// matching errors.Is(err, ErrItemIngestFailed) for an individual item's ingest
// failure without aborting the stream. The connector must keep that item's
// cursor entry unadvanced so it retries on a later sync, and continue syncing
// remaining items and resources. Any other Emit error remains fatal.
type ItemFailureIsolatingConnector interface {
	StreamingConnector

	IsolatesItemIngestFailures() bool
}

// UnchangedItemRecorder is an optional StreamHandler capability implemented by
// the service's streaming handler. Connectors that skip already-up-to-date
// items via their cursor fast-path may call RecordUnchangedItem so the service
// can tell a quiet incremental round (healthy items already synced, only a
// lingering failed item retried) apart from a round where every item failed.
type UnchangedItemRecorder interface {
	RecordUnchanged()
}

// RecordUnchangedItem notifies h that one in-scope item matched the persisted
// cursor and was skipped as already up to date. No-op when h does not
// implement UnchangedItemRecorder.
func RecordUnchangedItem(h StreamHandler) {
	if r, ok := h.(UnchangedItemRecorder); ok {
		r.RecordUnchanged()
	}
}

// forceReparseCtxKey 是 WithForceReparse 注入的进程内信号，不持久化到游标。
type forceReparseCtxKey struct{}

// WithForceReparse 告诉基于增量指纹跳过未变化条目的连接器：本轮即使指纹
// 命中也要重新产出条目（用户显式触发的“强制重建”）。删除对账基线不受影响，
// 连接器仍应保留上一轮清单用于识别源端消失的文件。
func WithForceReparse(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, forceReparseCtxKey{}, true)
}

// ForceReparseEnabled 报告本轮是否要求忽略增量指纹与失败退避快路径。
func ForceReparseEnabled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(forceReparseCtxKey{}).(bool)
	return enabled
}

// retryPathsCtxKey 是"这些路径上一轮已产出但后续处理失败、要求本轮重扫"的
// 进程内信号，不持久化到游标。
type retryPathsCtxKey struct{}

// WithRetryPaths 告诉基于增量指纹跳过未变化条目的连接器：这些源端路径即使
// mtime/size 没变也必须重新产出。典型场景是本地目录的文件已经入过库、但后台
// 解析失败，游标里却留着它的指纹，不重扫就永远停在 failed（DT-1）。
//
// 路径语义由连接器决定（本地目录用相对路径）。空列表返回原 ctx，不产生额外分配。
func WithRetryPaths(ctx context.Context, paths []string) context.Context {
	if ctx == nil || len(paths) == 0 {
		return ctx
	}
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		if p = strings.TrimSpace(p); p != "" {
			set[p] = true
		}
	}
	if len(set) == 0 {
		return ctx
	}
	return context.WithValue(ctx, retryPathsCtxKey{}, set)
}

// RetryPaths 返回本轮需要忽略指纹强制重扫的路径集合；没有则返回 nil。
func RetryPaths(ctx context.Context) map[string]bool {
	if ctx == nil {
		return nil
	}
	set, _ := ctx.Value(retryPathsCtxKey{}).(map[string]bool)
	return set
}

// prerequisiteReadyCtxKey 是"这些扩展名对应的前置模型已就绪"的进程内信号。
type prerequisiteReadyCtxKey struct{}

// WithPrerequisiteReady 告诉连接器：这些扩展名（不带点、小写）对应的前置模型
// 当前已可用，游标里标了"待重放"的条目可以真正重投了。
//
// 不注入（或未包含某扩展名）时，连接器必须跳过待重放条目而不是每轮硬试，
// 否则未配模型的知识库会在每轮同步里重复发出注定被拒的请求（DT-5）。
func WithPrerequisiteReady(ctx context.Context, exts []string) context.Context {
	if ctx == nil || len(exts) == 0 {
		return ctx
	}
	set := make(map[string]bool, len(exts))
	for _, e := range exts {
		if e = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(e), ".")); e != "" {
			set[e] = true
		}
	}
	if len(set) == 0 {
		return ctx
	}
	return context.WithValue(ctx, prerequisiteReadyCtxKey{}, set)
}

// PrerequisiteReady 报告某扩展名（不带点）的前置模型本轮是否已就绪。
func PrerequisiteReady(ctx context.Context, ext string) bool {
	if ctx == nil {
		return false
	}
	set, _ := ctx.Value(prerequisiteReadyCtxKey{}).(map[string]bool)
	if len(set) == 0 {
		return false
	}
	return set[strings.ToLower(strings.TrimPrefix(ext, "."))]
}

// FullSyncWithCursor is optional. The batch sync path uses it for ForceFull and
// sync_mode=full so a connector can re-fetch every document while still
// reconciling deletions against the previous cursor. Connectors that omit it
// keep FetchAll's no-cursor behaviour and therefore cannot emit deletions on a
// full sync.
type FullSyncWithCursor interface {
	FetchAllFromCursor(
		ctx context.Context,
		config *types.DataSourceConfig,
		resourceIDs []string,
		cursor *types.SyncCursor,
	) ([]types.FetchedItem, *types.SyncCursor, error)
}

// ConnectorRegistry manages the registration and lookup of available connectors
type ConnectorRegistry struct {
	connectors map[string]Connector
}

// NewConnectorRegistry creates a new connector registry
func NewConnectorRegistry() *ConnectorRegistry {
	return &ConnectorRegistry{
		connectors: make(map[string]Connector),
	}
}

// Register registers a connector with the registry
func (r *ConnectorRegistry) Register(connector Connector) error {
	if connector == nil {
		return ErrConnectorNil
	}
	if connector.Type() == "" {
		return ErrConnectorTypeEmpty
	}
	r.connectors[connector.Type()] = connector
	return nil
}

// Get retrieves a connector by type
func (r *ConnectorRegistry) Get(connectorType string) (Connector, error) {
	connector, exists := r.connectors[connectorType]
	if !exists {
		return nil, ErrConnectorNotFound
	}
	return connector, nil
}

// List returns all registered connector types
func (r *ConnectorRegistry) List() []string {
	types := make([]string, 0, len(r.connectors))
	for t := range r.connectors {
		types = append(types, t)
	}
	return types
}

// ConnectorMetadata provides metadata about available connectors
type ConnectorMetadata struct {
	Type         string   `json:"type"`
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	Icon         string   `json:"icon,omitempty"`
	Priority     int      `json:"priority"`     // Priority order for UI display (lower = higher priority)
	AuthType     string   `json:"auth_type"`    // "oauth2", "api_key", "token", etc.
	Capabilities []string `json:"capabilities"` // "incremental", "webhook", "deletion_sync", etc.
}

// GetConnectorMetadata returns metadata for all available connectors
// This is used by the frontend to display connector options
var ConnectorMetadataRegistry = map[string]ConnectorMetadata{
	types.ConnectorTypeFeishu: {
		Type:         types.ConnectorTypeFeishu,
		Name:         "Feishu (飞书)",
		Description:  "Sync documents, wikis, and content from Feishu",
		Priority:     0,
		AuthType:     "oauth2",
		Capabilities: []string{"incremental", "deletion_sync"},
	},
	types.ConnectorTypeLark: {
		Type:         types.ConnectorTypeLark,
		Name:         "Lark",
		Description:  "Sync documents, wikis, and content from Lark (Feishu international)",
		Priority:     0,
		AuthType:     "oauth2",
		Capabilities: []string{"incremental", "deletion_sync"},
	},
	types.ConnectorTypeFeishuDrive: {
		Type:         types.ConnectorTypeFeishuDrive,
		Name:         "Feishu Drive (飞书云盘)",
		Description:  "Sync documents and files from a Feishu Drive folder",
		Priority:     0,
		AuthType:     "oauth2",
		Capabilities: []string{"incremental", "deletion_sync"},
	},
	types.ConnectorTypeLarkDrive: {
		Type:         types.ConnectorTypeLarkDrive,
		Name:         "Lark Drive",
		Description:  "Sync documents and files from a Lark Drive folder",
		Priority:     0,
		AuthType:     "oauth2",
		Capabilities: []string{"incremental", "deletion_sync"},
	},
	types.ConnectorTypeNotion: {
		Type:         types.ConnectorTypeNotion,
		Name:         "Notion",
		Description:  "Sync pages and databases from Notion",
		Priority:     1,
		AuthType:     "api_key",
		Capabilities: []string{"incremental"},
	},
	types.ConnectorTypeConfluence: {
		Type:         types.ConnectorTypeConfluence,
		Name:         "Confluence",
		Description:  "Sync spaces and pages from Atlassian Confluence",
		Priority:     2,
		AuthType:     "api_key",
		Capabilities: []string{"incremental", "deletion_sync"},
	},
	types.ConnectorTypeYuque: {
		Type:         types.ConnectorTypeYuque,
		Name:         "Yuque (语雀)",
		Description:  "Sync knowledge bases and documents from Yuque",
		Priority:     3,
		AuthType:     "api_key",
		Capabilities: []string{"incremental"},
	},
	types.ConnectorTypeIMA: {
		Type:         types.ConnectorTypeIMA,
		Name:         "Tencent IMA (ima.qq.com)",
		Description:  "Sync knowledge bases and documents from Tencent IMA",
		Priority:     3,
		AuthType:     "api_key",
		Capabilities: []string{"incremental", "deletion_sync"},
	},
	types.ConnectorTypeGitHub: {
		Type:         types.ConnectorTypeGitHub,
		Name:         "GitHub",
		Description:  "Sync repositories, wikis, and issues from GitHub",
		Priority:     4,
		AuthType:     "oauth2",
		Capabilities: []string{"incremental"},
	},
	types.ConnectorTypeGoogleDrive: {
		Type:         types.ConnectorTypeGoogleDrive,
		Name:         "Google Drive",
		Description:  "Sync documents and files from Google Drive",
		Priority:     5,
		AuthType:     "oauth2",
		Capabilities: []string{"incremental"},
	},
	types.ConnectorTypeOneDrive: {
		Type:         types.ConnectorTypeOneDrive,
		Name:         "OneDrive / SharePoint",
		Description:  "Sync documents and files from Microsoft OneDrive",
		Priority:     6,
		AuthType:     "oauth2",
		Capabilities: []string{"incremental"},
	},
	types.ConnectorTypeDingTalk: {
		Type:         types.ConnectorTypeDingTalk,
		Name:         "DingTalk (钉钉)",
		Description:  "Sync online documents from DingTalk knowledge bases",
		Priority:     7,
		AuthType:     "oauth2",
		Capabilities: []string{"incremental", "deletion_sync"},
	},
	types.ConnectorTypeWebCrawler: {
		Type:         types.ConnectorTypeWebCrawler,
		Name:         "Web Crawler (Sitemap)",
		Description:  "Crawl websites via Sitemap.xml",
		Priority:     9,
		AuthType:     "none",
		Capabilities: []string{},
	},
	types.ConnectorTypeSlack: {
		Type:         types.ConnectorTypeSlack,
		Name:         "Slack",
		Description:  "Sync channel messages and files from Slack",
		Priority:     10,
		AuthType:     "oauth2",
		Capabilities: []string{"incremental"},
	},
	types.ConnectorTypeIMAP: {
		Type:         types.ConnectorTypeIMAP,
		Name:         "Email (IMAP)",
		Description:  "Sync email content from IMAP servers",
		Priority:     11,
		AuthType:     "password",
		Capabilities: []string{},
	},
	types.ConnectorTypeRSS: {
		Type:         types.ConnectorTypeRSS,
		Name:         "RSS / Atom Feed",
		Description:  "Sync articles from RSS/Atom feeds",
		Priority:     12,
		AuthType:     "custom",
		Capabilities: []string{"incremental"},
	},
	types.ConnectorTypeGitLab: {
		Type:         types.ConnectorTypeGitLab,
		Name:         "GitLab",
		Description:  "Sync files from GitLab projects",
		Priority:     8,
		AuthType:     "token",
		Capabilities: []string{"incremental", "hierarchical"},
	},
	types.ConnectorTypeSeafile: {
		Type:         types.ConnectorTypeSeafile,
		Name:         "Seafile",
		Description:  "Sync folders and files from Seafile libraries",
		Priority:     13,
		AuthType:     "token",
		Capabilities: []string{"incremental", "hierarchical", "deletion_sync"},
	},
	types.ConnectorTypeNextcloud: {
		Type:         types.ConnectorTypeNextcloud,
		Name:         "Nextcloud",
		Description:  "Sync folders and files from Nextcloud over WebDAV",
		Priority:     14,
		AuthType:     "password",
		Capabilities: []string{"incremental", "hierarchical", "deletion_sync"},
	},
	types.ConnectorTypeWecomDrive: {
		Type:         types.ConnectorTypeWecomDrive,
		Name:         "WeCom Drive (企业微信微盘)",
		Description:  "Sync WeCom Drive files, online documents and spreadsheets using a WeCom bot",
		Priority:     15,
		AuthType:     "api_key",
		Capabilities: []string{"incremental", "hierarchical"},
	},
	// [local-folder] 二开：第 20 个连接器。不需要账号授权，绑定的是本机目录；
	// 文件不复制、不改名、不改结构，文档只保存指向原文件的只读引用。
	types.ConnectorTypeLocalFolder: {
		Type:        types.ConnectorTypeLocalFolder,
		Name:        "本地文件夹 (Local Folder)",
		Description: "Reference a folder on this machine in place — no copy, no rename, no restructuring",
		Priority:    16,
		AuthType:    "none",
		Capabilities: []string{
			"incremental", "hierarchical", "read_only", "no_auth",
		},
	},
}

// ListAvailableConnectors returns all available connector metadata
// sorted by priority
func ListAvailableConnectors() []ConnectorMetadata {
	metadata := make([]ConnectorMetadata, 0, len(ConnectorMetadataRegistry))
	for _, meta := range ConnectorMetadataRegistry {
		// [local-folder] 二开：非桌面形态不下发该类型，前端"添加数据源"里
		// 就不会出现本地文件夹卡片；服务端另有创建校验兜底。
		if meta.Type == types.ConnectorTypeLocalFolder && !LocalFolderEnabled() {
			continue
		}
		metadata = append(metadata, meta)
	}

	// Sort by priority (insertion sort for simplicity)
	for i := 1; i < len(metadata); i++ {
		key := metadata[i]
		j := i - 1
		for j >= 0 && metadata[j].Priority > key.Priority {
			metadata[j+1] = metadata[j]
			j--
		}
		metadata[j+1] = key
	}

	return metadata
}
