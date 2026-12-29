package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/application/access"
	apprepo "github.com/Tencent/WeKnora/internal/application/repository"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/datasource"
	werrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/tracing/langfuse"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	secutils "github.com/Tencent/WeKnora/internal/utils"
	"github.com/hibiken/asynq"
)

// DataSourceService implements the DataSourceService interface
type DataSourceService struct {
	dsRepo            interfaces.DataSourceRepository
	syncLogRepo       interfaces.SyncLogRepository
	knowledgeService  interfaces.KnowledgeService
	kbService         interfaces.KnowledgeBaseService
	taskEnqueuer      interfaces.TaskEnqueuer
	connectorRegistry *datasource.ConnectorRegistry
	scheduler         *datasource.Scheduler
	tenantRepo        interfaces.TenantRepository
	tagService        interfaces.KnowledgeTagService
	audit             interfaces.AuditLogService
	// manualSyncMu serialises "check no running sync + create running log" per
	// data source. HasRunningSync alone is a TOCTOU check: two clicks in the
	// same process can both pass it before either log row is inserted.
	manualSyncMu sync.Map
	// localSyncSlots bounds concurrent local-folder syncs in this process.
	// Multiple KBs scheduled on the same minute would otherwise scan several
	// large trees at once and spike disk/CPU/docreader pressure.
	localSyncSlots chan struct{}
	// forceRebuildAt records the last accepted force-rebuild per data source so
	// a second click inside forceRebuildCooldown is rejected instead of enqueuing
	// another full re-parse of the whole tree.
	forceRebuildAt sync.Map
}

// NewDataSourceService creates a new data source service
func NewDataSourceService(
	dsRepo interfaces.DataSourceRepository,
	syncLogRepo interfaces.SyncLogRepository,
	knowledgeService interfaces.KnowledgeService,
	kbService interfaces.KnowledgeBaseService,
	taskEnqueuer interfaces.TaskEnqueuer,
	connectorRegistry *datasource.ConnectorRegistry,
	scheduler *datasource.Scheduler,
	tenantRepo interfaces.TenantRepository,
	tagService interfaces.KnowledgeTagService,
	audit interfaces.AuditLogService,
) interfaces.DataSourceService {
	return &DataSourceService{
		dsRepo:            dsRepo,
		syncLogRepo:       syncLogRepo,
		knowledgeService:  knowledgeService,
		kbService:         kbService,
		taskEnqueuer:      taskEnqueuer,
		connectorRegistry: connectorRegistry,
		scheduler:         scheduler,
		tenantRepo:        tenantRepo,
		tagService:        tagService,
		audit:             audit,
		localSyncSlots:    make(chan struct{}, localSyncConcurrency()),
	}
}

// localSyncConcurrency 控制同一进程内同时执行的本地目录同步数。
// 桌面版默认 1，避免多个大目录同时全树扫描；服务端可用环境变量调到 2–4。
func localSyncConcurrency() int {
	const (
		defaultLimit = 1
		maxLimit     = 4
	)
	raw := strings.TrimSpace(os.Getenv("WEKNORA_LOCAL_SYNC_CONCURRENCY"))
	if raw == "" {
		return defaultLimit
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return defaultLimit
	}
	if n > maxLimit {
		return maxLimit
	}
	return n
}

// acquireLocalSyncSlot 等待一个本地目录同步槽位。返回的 release 必须调用。
func (s *DataSourceService) acquireLocalSyncSlot(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return func() {}, err
	}
	if s.localSyncSlots == nil {
		return func() {}, nil
	}
	if len(s.localSyncSlots) >= cap(s.localSyncSlots) {
		logger.Infof(ctx, "[local-folder] waiting for a sync slot (running=%d limit=%d)",
			len(s.localSyncSlots), cap(s.localSyncSlots))
	}
	select {
	case s.localSyncSlots <- struct{}{}:
		return func() { <-s.localSyncSlots }, nil
	case <-ctx.Done():
		return func() {}, ctx.Err()
	}
}

// CreateDataSource creates a new data source configuration
func (s *DataSourceService) CreateDataSource(ctx context.Context, ds *types.DataSource) (*types.DataSource, error) {
	if ds == nil {
		return nil, datasource.ErrDataSourceInvalid
	}
	if err := datasource.ValidateSyncSchedule(ds.SyncSchedule); err != nil {
		return nil, err
	}

	// Validate knowledge base exists
	kb, err := s.kbService.GetKnowledgeBaseByID(ctx, ds.KnowledgeBaseID)
	if err != nil || kb == nil {
		return nil, datasource.ErrKnowledgeBaseNotFound
	}
	if kb.TenantID != ds.TenantID {
		return nil, datasource.ErrKnowledgeBaseNotFound
	}

	// Validate connector type
	_, err = s.connectorRegistry.Get(ds.Type)
	if err != nil {
		return nil, err
	}

	// [local-folder] 二开：本地目录读的是本机路径，非桌面形态一律拒绝新建，
	// 即便调用方绕过前端直接打 API 也拿不到这个能力。
	if ds.Type == types.ConnectorTypeLocalFolder && !datasource.LocalFolderEnabled() {
		return nil, datasource.ErrLocalFolderDisabled
	}

	// [local-folder] 二开：本地目录是"引用本机文件"，与云端数据源"托管副本"是两套
	// 删除与同步语义。为保证一个知识库内文档来源单一，二者不允许共存，
	// 且本地目录最多绑定一个。
	if err := s.checkLocalFolderBinding(ctx, ds); err != nil {
		return nil, err
	}
	// [local-folder] 二开：同一租户内根目录不能互相包含，否则同一文件会被两个库重复入库。
	if err := s.checkLocalFolderRootOverlap(ctx, ds); err != nil {
		return nil, err
	}

	// Validate configuration
	if cfg, err := ds.ParseConfig(); err == nil && cfg != nil {
		cfg.StripNonSecretCredentials(ds.Type)
		// [local-folder] 二开：源文件删除后的处理缺省落 30 天，写进配置而不是只靠
		// 代码默认，这样界面回读、改配、导出时都能看到实际生效的值。
		// 本地目录不再使用 sync_deletions：若调用方仍传 true 且没给保留期，按
		// "立即清理"迁移，保持旧行为；其余情况一律强制关闭。
		if ds.Type == types.ConnectorTypeLocalFolder {
			if cfg.Settings == nil {
				cfg.Settings = map[string]interface{}{}
			}
			if _, ok := cfg.Settings[SettingLocalFolderMissingRetentionDays]; !ok {
				if ds.SyncDeletions {
					cfg.Settings[SettingLocalFolderMissingRetentionDays] = LocalFolderImmediatePurge
				} else {
					cfg.Settings[SettingLocalFolderMissingRetentionDays] = LocalFolderDefaultMissingRetentionDays
				}
			}
			ds.SyncDeletions = false
		}
		if blob, err := cfg.ToJSON(); err == nil {
			ds.Config = blob
		}
	}
	normalizeLocalFolderDeletionPolicy(ds, ds.Type)
	if err := s.validateDataSourceConfig(ctx, ds, ds.Status == types.DataSourceStatusPaused); err != nil {
		return nil, err
	}

	// Create in database
	if err := s.dsRepo.Create(ctx, ds); err != nil {
		logger.Errorf(ctx, "failed to create data source: %v", err)
		return nil, err
	}

	// Register cron schedule if configured
	if ds.SyncSchedule != "" && ds.Status == types.DataSourceStatusActive {
		if err := s.scheduler.AddOrUpdate(ds); err != nil {
			logger.Warnf(ctx, "failed to register cron for ds=%s: %v", ds.ID, err)
		}
	}

	logger.Infof(ctx, "data source created: id=%s type=%s kb=%s", ds.ID, ds.Type, ds.KnowledgeBaseID)
	recordKBActivity(ctx, s.audit, ds.TenantID, ds.KnowledgeBaseID, types.AuditActionDataSourceCreated,
		"data_source", ds.ID, types.AuditOutcomeSuccess,
		map[string]any{"name": ds.Name, "type": ds.Type})
	return ds, nil
}

// GetDataSource retrieves a data source by ID
func (s *DataSourceService) GetDataSource(ctx context.Context, id string) (*types.DataSource, error) {
	ds, err := s.dsRepo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return ds, nil
}

// ListDataSources lists all data sources for a knowledge base
func (s *DataSourceService) ListDataSources(ctx context.Context, kbID string) ([]*types.DataSource, error) {
	dataSources, err := s.dsRepo.FindByKnowledgeBase(ctx, kbID)
	if err != nil {
		logger.Errorf(ctx, "failed to list data sources: %v", err)
		return nil, err
	}

	// Attach latest sync log to each data source. One query per source returns
	// the newest five rows, which is also the window the card headline looks at.
	for _, ds := range dataSources {
		recent, _ := s.syncLogRepo.FindByDataSource(ctx, ds.ID, headlineSyncLogWindow, 0)
		if len(recent) > 0 {
			ds.LatestSyncLog = recent[0]
			// The card headline keeps the last run that actually moved items, so
			// a 1-minute local-folder schedule sitting at "0 changes" does not
			// wipe the +N the user is looking at. Status/running still read
			// LatestSyncLog.
			ds.HeadlineSyncLog = pickHeadlineSyncLog(recent)
		}
	}

	return dataSources, nil
}

// headlineSyncLogWindow bounds how far back the card headline looks. Five runs
// covers a few idle cycles of the fastest (1-minute) schedule without letting
// an old result linger forever.
const headlineSyncLogWindow = 5

// pickHeadlineSyncLog returns the most recent run that processed at least one
// item, falling back to the newest run when every recent run was a no-op.
func pickHeadlineSyncLog(logs []*types.SyncLog) *types.SyncLog {
	if len(logs) == 0 {
		return nil
	}
	for _, log := range logs {
		if log != nil && log.ItemsTotal > 0 {
			return log
		}
	}
	if logs[0] != nil {
		return logs[0]
	}
	return nil
}

// UpdateDataSource updates an existing data source
func (s *DataSourceService) UpdateDataSource(ctx context.Context, ds *types.DataSource) (*types.DataSource, error) {
	return s.updateDataSource(ctx, ds, nil, nil)
}

// PatchDataSourceSyncSettings preserves worker state and settings omitted by the caller.
func (s *DataSourceService) PatchDataSourceSyncSettings(
	ctx context.Context, before, after *types.DataSource, fields []string,
) (*types.DataSource, error) {
	if before == nil || after == nil || before.ID != after.ID || len(fields) == 0 {
		return nil, datasource.ErrDataSourceInvalid
	}
	return s.updateDataSource(ctx, after, before, fields)
}

func (s *DataSourceService) updateDataSource(
	ctx context.Context, ds, before *types.DataSource, fields []string,
) (*types.DataSource, error) {
	if ds == nil || ds.ID == "" {
		return nil, datasource.ErrDataSourceInvalid
	}

	// Verify data source exists
	existing, err := s.dsRepo.FindByID(ctx, ds.ID)
	if err != nil {
		return nil, err
	}

	if ds.KnowledgeBaseID == "" {
		ds.KnowledgeBaseID = existing.KnowledgeBaseID
	}
	if ds.KnowledgeBaseID != existing.KnowledgeBaseID {
		return nil, fmt.Errorf("changing knowledge base is not allowed")
	}

	if ds.TenantID == 0 {
		ds.TenantID = existing.TenantID
	}
	if ds.TenantID != existing.TenantID {
		return nil, datasource.ErrDataSourceInvalid
	}
	if err := datasource.ValidateSyncSchedule(ds.SyncSchedule); err != nil {
		return nil, err
	}

	// Credentials NEVER flow through this endpoint — they live behind the
	// /credentials subresource. Force-preserve the stored credentials map
	// regardless of what the body says. Log a warning if a stale caller
	// passes one so we can spot them and migrate later. Non-credential
	// fields of Config (Type / ResourceIDs / Settings) flow through.
	var mergedCfg, existingParsedCfg *types.DataSourceConfig
	if len(ds.Config) > 0 {
		incomingCfg, parseIncErr := ds.ParseConfig()
		existingCfg, parseExErr := existing.ParseConfig()
		if parseIncErr == nil && parseExErr == nil && incomingCfg != nil {
			if incomingCfg.HasCredentials() {
				logger.Warnf(ctx,
					"deprecated: credentials in PUT /datasource/%s body are ignored; use PUT /credentials instead",
					secutils.SanitizeForLog(ds.ID))
			}
			merged := *incomingCfg
			if existingCfg != nil {
				merged.Credentials = existingCfg.Credentials
			} else {
				merged.Credentials = nil
			}
			merged.StripNonSecretCredentials(ds.Type)
			if blob, err := merged.ToJSON(); err == nil {
				ds.Config = blob
			}
			mergedCfg = &merged
			existingParsedCfg = existingCfg
		}
	}

	// Validate new configuration if non-credential fields changed. Skip
	// when there are no stored credentials yet (validators would fail with
	// no token to call the live API) and when the parsed config is
	// structurally identical.
	configActuallyChanged := true
	if mergedCfg != nil && existingParsedCfg != nil {
		configActuallyChanged = !reflect.DeepEqual(*mergedCfg, *existingParsedCfg)
	}
	hasCreds := mergedCfg != nil && mergedCfg.HasConfiguredCredentials(ds.Type)
	// Paused drafts can pass credentials-only validation before a sync scope is selected.
	connectorType := ds.Type
	if connectorType == "" {
		connectorType = existing.Type
	}
	// [local-folder] 二开：本地目录只用"源文件删除后"一个开关，sync_deletions 强制关闭；
	// 旧配置里勾着同步删除且没写保留期的，归一化为"立即清理"，行为不变但不走硬删分支。
	normalizeLocalFolderDeletionPolicy(ds, connectorType)
	// [local-folder] 二开：允许继续维护既有本地目录源（改规则、改策略、解绑），
	// 但不允许在非桌面形态把别的类型改成它，否则等于绕过创建闸门。
	if connectorType == types.ConnectorTypeLocalFolder &&
		existing.Type != types.ConnectorTypeLocalFolder &&
		!datasource.LocalFolderEnabled() {
		return nil, datasource.ErrLocalFolderDisabled
	}
	activatingDraft := existing.Status == types.DataSourceStatusPaused && ds.Status == types.DataSourceStatusActive &&
		(connectorType == types.ConnectorTypeDingTalk || connectorType == types.ConnectorTypeWecomDrive)
	// [local-folder] 二开：本地目录没有 credentials，不能用 hasCreds 决定是否校验；
	// 改排除规则、扫描上限、根路径时同样要过 connector.Validate，否则非法值
	// 会被静默保存，直到下一轮同步才炸。
	needsValidation := activatingDraft ||
		(connectorType == types.ConnectorTypeLocalFolder && configActuallyChanged) ||
		(hasCreds && (ds.Type != existing.Type || configActuallyChanged))
	if needsValidation {
		candidate := *ds
		candidate.Type = connectorType
		if len(candidate.Config) == 0 {
			candidate.Config = existing.Config
		}
		if err := s.validateDataSourceConfig(ctx, &candidate, false); err != nil {
			return nil, err
		}
	}

	if before != nil {
		err = s.dsRepo.PatchSyncSettings(ctx, ds, before.Config, fields)
	} else {
		err = s.dsRepo.Update(ctx, ds)
	}
	if err != nil {
		logger.Errorf(ctx, "failed to update data source: %v", err)
		return nil, err
	}

	if before != nil {
		// Schedule from current persisted status, never the handler's stale snapshot.
		ds, err = s.dsRepo.FindByID(ctx, ds.ID)
		if err != nil {
			return nil, err
		}
	}

	// Update cron schedule
	if err := s.scheduler.AddOrUpdate(ds); err != nil {
		logger.Warnf(ctx, "failed to update cron for ds=%s: %v", ds.ID, err)
	}

	logger.Infof(ctx, "data source updated: id=%s", ds.ID)
	recordKBActivity(ctx, s.audit, ds.TenantID, ds.KnowledgeBaseID, types.AuditActionDataSourceUpdated,
		"data_source", ds.ID, types.AuditOutcomeSuccess,
		map[string]any{"name": ds.Name, "type": ds.Type, "changed_fields": []string{"settings"}})
	return ds, nil
}

// UpdateDataSourceCredentials replaces the connector credential map. This is
// a single atomic write; the previous credential set is discarded entirely
// (callers cannot patch individual keys because half-configured connector
// auth is meaningless). Validate the live connection before persisting.
func (s *DataSourceService) UpdateDataSourceCredentials(
	ctx context.Context, id string, credentials map[string]interface{},
) (*types.DataSource, error) {
	if id == "" {
		return nil, datasource.ErrDataSourceInvalid
	}
	existing, err := s.dsRepo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	parsed, err := existing.ParseConfig()
	if err != nil {
		return nil, err
	}
	if parsed == nil {
		parsed = &types.DataSourceConfig{Type: existing.Type}
	}
	updated := *existing
	botChanged := false
	if existing.Type == types.ConnectorTypeWecomDrive {
		oldID, _ := parsed.Credentials["bot_id"].(string)
		newID, _ := credentials["bot_id"].(string)
		botChanged = strings.TrimSpace(oldID) != strings.TrimSpace(newID)
		if botChanged {
			// The editor saves the new scope in a second request. If that fails,
			// the new bot must never sync the previous bot's selection.
			updated.Status = types.DataSourceStatusPaused
			parsed.ResourceIDs = nil
			delete(parsed.Settings, "wecom_names")
		}
	}
	parsed.Credentials = credentials
	parsed.StripNonSecretCredentials(existing.Type)
	blob, err := parsed.ToJSON()
	if err != nil {
		return nil, err
	}
	updated.Config = blob
	draft := updated.Type == types.ConnectorTypeWecomDrive && updated.Status == types.DataSourceStatusPaused
	if err := s.validateDataSourceConfig(ctx, &updated, draft); err != nil {
		return nil, err
	}
	if err := s.dsRepo.Update(ctx, &updated); err != nil {
		return nil, err
	}
	changedFields := []string{"credentials"}
	if botChanged {
		changedFields = append(changedFields, "resource_ids", "status")
		if s.scheduler != nil {
			s.scheduler.Remove(id)
		}
	}
	logger.Infof(ctx, "DataSource credentials updated: id=%s", secutils.SanitizeForLog(id))
	recordKBActivity(ctx, s.audit, existing.TenantID, existing.KnowledgeBaseID, types.AuditActionDataSourceUpdated,
		"data_source", existing.ID, types.AuditOutcomeSuccess,
		map[string]any{"name": existing.Name, "type": existing.Type, "changed_fields": changedFields})
	return &updated, nil
}

// ClearDataSourceCredentials wipes the connector credential map without
// touching any other config field. Idempotent.
func (s *DataSourceService) ClearDataSourceCredentials(ctx context.Context, id string) error {
	if id == "" {
		return datasource.ErrDataSourceInvalid
	}
	existing, err := s.dsRepo.FindByID(ctx, id)
	if err != nil {
		return err
	}
	parsed, err := existing.ParseConfig()
	if err != nil {
		return err
	}
	if parsed == nil {
		return nil
	}
	parsed.StripNonSecretCredentials(existing.Type)
	if !parsed.HasConfiguredCredentials(existing.Type) {
		blob, err := parsed.ToJSON()
		if err != nil {
			return err
		}
		existing.Config = blob
		return s.dsRepo.Update(ctx, existing)
	}
	parsed.Credentials = nil
	blob, err := parsed.ToJSON()
	if err != nil {
		return err
	}
	existing.Config = blob
	if err := s.dsRepo.Update(ctx, existing); err != nil {
		return err
	}
	logger.Infof(ctx, "DataSource credentials cleared by user: id=%s", secutils.SanitizeForLog(id))
	recordKBActivity(ctx, s.audit, existing.TenantID, existing.KnowledgeBaseID, types.AuditActionDataSourceUpdated,
		"data_source", existing.ID, types.AuditOutcomeSuccess,
		map[string]any{"name": existing.Name, "type": existing.Type, "changed_fields": []string{"credentials"}})
	return nil
}

// DeleteDataSource deletes a data source (soft delete)
func (s *DataSourceService) DeleteDataSource(ctx context.Context, id string) error {
	// Verify data source exists
	existing, err := s.dsRepo.FindByID(ctx, id)
	if err != nil {
		return err
	}

	if err := s.dsRepo.Delete(ctx, id); err != nil {
		logger.Errorf(ctx, "failed to delete data source: %v", err)
		return err
	}
	// [local-folder] 二开：解绑后原文件不再可访问，给遗留文档行打标记，
	// 让列表显示「目录已解绑」，而不是继续显示「已完成」。
	if existing.Type == types.ConnectorTypeLocalFolder {
		s.markLocalFolderDocsUnbound(ctx, existing)
	}

	// Remove cron schedule
	s.scheduler.Remove(id)

	// Cancel any pending/running sync logs so queued asynq tasks won't retry
	if err := s.syncLogRepo.CancelPendingByDataSource(ctx, id); err != nil {
		logger.Warnf(ctx, "failed to cancel pending sync logs for ds=%s: %v", id, err)
	}

	logger.Infof(ctx, "data source deleted: id=%s", id)
	recordKBActivity(ctx, s.audit, existing.TenantID, existing.KnowledgeBaseID, types.AuditActionDataSourceDeleted,
		"data_source", existing.ID, types.AuditOutcomeSuccess,
		map[string]any{"name": existing.Name, "type": existing.Type})
	return nil
}

// checkLocalFolderBinding 保证"一个知识库最多绑定一个本地目录数据源，且不与其它类型共存"。
// 非本地目录类型且库里没有本地目录时直接放行，对官方 19 个连接器零影响。
func (s *DataSourceService) checkLocalFolderBinding(ctx context.Context, ds *types.DataSource) error {
	if ds.Type != types.ConnectorTypeLocalFolder {
		existing, err := s.dsRepo.FindByKnowledgeBase(ctx, ds.KnowledgeBaseID)
		if err != nil {
			return err
		}
		for _, other := range existing {
			if other.Type == types.ConnectorTypeLocalFolder {
				return werrors.NewBadRequestError(
					"该知识库已绑定本地目录数据源，不能再添加其它类型的数据源；请先解绑本地目录")
			}
		}
		return nil
	}
	existing, err := s.dsRepo.FindByKnowledgeBase(ctx, ds.KnowledgeBaseID)
	if err != nil {
		return err
	}
	for _, other := range existing {
		if other.Type == types.ConnectorTypeLocalFolder {
			return werrors.NewBadRequestError("该知识库已绑定本地目录数据源，一个知识库最多绑定一个")
		}
		if other.ID != ds.ID {
			return werrors.NewBadRequestError(
				"该知识库已有其它数据源，本地目录数据源不能与之共存；请先解绑现有数据源")
		}
	}
	return nil
}

// ValidateConnection tests the connection to an external data source
func (s *DataSourceService) ValidateConnection(ctx context.Context, dsID string) error {
	ds, err := s.GetDataSource(ctx, dsID)
	if err != nil {
		return err
	}
	if ds.Type == types.ConnectorTypeWecomDrive && ds.Status == types.DataSourceStatusPaused {
		// A failed check and subsequent recovery must not resume a paused source.
		return s.validateDataSourceConfig(ctx, ds, true)
	}

	// Get connector
	connector, err := s.connectorRegistry.Get(ds.Type)
	if err != nil {
		return err
	}

	// Parse configuration
	config, err := ds.ParseConfig()
	if err != nil {
		return datasource.ErrInvalidConfig
	}

	// Validate connection
	if err := connector.Validate(ctx, config); err != nil {
		if errors.Is(err, datasource.ErrRateLimited) {
			// A temporary quota error must not disable scheduled syncs.
			return err
		}
		// Update data source with error
		markDataSourceSyncError(ds, false, err.Error())
		_ = s.dsRepo.Update(ctx, ds)
		return err
	}

	// Clear error if it was previously in error state and re-register its cron
	// schedule (mirrors the sync-recovery path so peers restore scheduling too).
	if ds.Status == types.DataSourceStatusError {
		ds.Status = types.DataSourceStatusActive
		ds.ErrorMessage = ""
		ds.ErrorRetryCount = 0
		ds.ErrorRetryAt = nil
		if uerr := s.dsRepo.Update(ctx, ds); uerr == nil && s.scheduler != nil {
			if serr := s.scheduler.AddOrUpdate(ds); serr != nil {
				logger.Warnf(ctx, "failed to restore cron after connection validation for ds=%s: %v", ds.ID, serr)
			}
		}
	}

	return nil
}

func (s *DataSourceService) resourceConnector(
	ctx context.Context, dsID string,
) (datasource.Connector, *types.DataSourceConfig, error) {
	ds, err := s.GetDataSource(ctx, dsID)
	if err != nil {
		return nil, nil, err
	}
	connector, err := s.connectorRegistry.Get(ds.Type)
	if err != nil {
		return nil, nil, err
	}
	config, err := ds.ParseConfig()
	if err != nil {
		return nil, nil, datasource.ErrInvalidConfig
	}
	return connector, config, nil
}

// ListAvailableResourcesPage requests only the specified page, never falling
// back to an unbounded listing when a caller requested a bounded response.
func (s *DataSourceService) ListAvailableResourcesPage(
	ctx context.Context, dsID, parentID, cursor string, pageSize int,
) ([]types.Resource, string, error) {
	connector, config, err := s.resourceConnector(ctx, dsID)
	if err != nil {
		return nil, "", err
	}
	paged, ok := connector.(datasource.PagedResourceConnector)
	if !ok {
		return nil, "", datasource.ErrInvalidConfig
	}
	return paged.ListResourcesPage(ctx, config, parentID, cursor, pageSize)
}

// ListAvailableResources lists resources available for sync in the external system.
// parentID enables lazy (on-demand) loading of hierarchical resources: pass "" to
// list the top level, or a resource's ExternalID to list only its direct children.
func (s *DataSourceService) ListAvailableResources(
	ctx context.Context, dsID string, parentID string,
) ([]types.Resource, error) {
	connector, config, err := s.resourceConnector(ctx, dsID)
	if err != nil {
		return nil, err
	}
	// List resources
	resources, err := connector.ListResources(ctx, config, parentID)
	if err != nil {
		logger.Errorf(ctx, "failed to list resources: %v", err)
		return nil, err
	}

	return resources, nil
}

// ResolveResourceAncestors resolves the ancestor ExternalIDs needed to reveal the
// given resources in a lazily-loaded picker (see the connector method for details).
func (s *DataSourceService) ResolveResourceAncestors(
	ctx context.Context, dsID string, resourceIDs []string,
) ([]string, error) {
	if len(resourceIDs) == 0 {
		return []string{}, nil
	}

	connector, config, err := s.resourceConnector(ctx, dsID)
	if err != nil {
		return nil, err
	}
	ancestors, err := connector.ResolveResourceAncestors(ctx, config, resourceIDs)
	if err != nil {
		logger.Errorf(ctx, "failed to resolve resource ancestors: %v", err)
		return nil, err
	}

	return ancestors, nil
}

// lockManualSync returns an unlock func for the per-source manual-sync mutex.
func (s *DataSourceService) lockManualSync(dsID string) func() {
	value, _ := s.manualSyncMu.LoadOrStore(dsID, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// 同步触发来源，持久化进 DataSourceSyncPayload.Trigger。
const (
	syncTriggerManual  = "manual"
	syncTriggerRebuild = "rebuild"
)

// ManualSync triggers an immediate sync for a data source
func (s *DataSourceService) ManualSync(ctx context.Context, dsID string) (*types.SyncLog, error) {
	return s.enqueueSync(ctx, dsID, false, syncTriggerManual)
}

// ForceRebuild 强制重建索引：丢掉游标、把范围内全部文件重新登记并重新解析。
// 与"立即同步"共用互斥与运行中检查，避免两条任务同时改同一份游标。
//
// 加冷却窗口：这是"整库重灌"级别的动作，连点会把每篇文档重复解析多遍。
// 窗口内再次提交直接拒绝，并把还要等多久告诉调用方。
func (s *DataSourceService) ForceRebuild(ctx context.Context, dsID string) (*types.SyncLog, error) {
	if err := s.checkForceRebuildCooldown(dsID); err != nil {
		return nil, err
	}
	syncLog, err := s.enqueueSync(ctx, dsID, true, syncTriggerRebuild)
	if err != nil {
		return nil, err
	}
	s.forceRebuildAt.Store(dsID, time.Now())
	return syncLog, nil
}

// forceRebuildCooldown 两次强制重建之间的最短间隔。
const forceRebuildCooldown = 10 * time.Minute

// checkForceRebuildCooldown 返回带人话说明的冷却错误（含剩余等待时间）。
func (s *DataSourceService) checkForceRebuildCooldown(dsID string) error {
	value, ok := s.forceRebuildAt.Load(dsID)
	if !ok {
		return nil
	}
	last, ok := value.(time.Time)
	if !ok {
		return nil
	}
	wait := forceRebuildCooldown - time.Since(last)
	if wait <= 0 {
		return nil
	}
	// 向上取整到秒，避免出现"还要等 0 秒"这种读数
	wait = wait.Truncate(time.Second) + time.Second
	return fmt.Errorf("%w: 距离上次强制重建不足 %d 分钟，请在 %d 分 %02d 秒后再试",
		datasource.ErrForceRebuildTooSoon, int(forceRebuildCooldown/time.Minute),
		int(wait/time.Minute), int(wait%time.Minute/time.Second))
}

func (s *DataSourceService) enqueueSync(ctx context.Context, dsID string, forceFull bool, trigger string) (*types.SyncLog, error) {
	ds, err := s.GetDataSource(ctx, dsID)
	if err != nil {
		return nil, err
	}

	if ds.Status != types.DataSourceStatusActive &&
		ds.Status != types.DataSourceStatusError &&
		ds.Status != types.DataSourceStatusPaused {
		return nil, datasource.ErrDataSourceNotActive
	}

	// C13: 同一进程内的双击/双标签页请求在这里串行化，避免两次检查-创建
	// 交错产生两条 running 日志。跨进程/跨标签页的"已有运行中同步"不再硬拒绝：
	// 上游新版用 FinishUnqueuedSync + worker 的 TouchRunningSync 做幂等收尾，
	// 硬拒绝会让"运行中日志已死但状态未收尾"的数据源永久点不动同步。
	unlock := s.lockManualSync(dsID)
	defer unlock()

	// Create sync log
	syncLog := &types.SyncLog{
		DataSourceID: dsID,
		TenantID:     ds.TenantID,
		Status:       types.SyncLogStatusRunning,
		StartedAt:    time.Now().UTC(),
	}

	if err := s.syncLogRepo.Create(ctx, syncLog); err != nil {
		logger.Errorf(ctx, "failed to create sync log: %v", err)
		return nil, err
	}

	// Enqueue sync task
	payload := &types.DataSourceSyncPayload{
		DataSourceID: dsID,
		TenantID:     ds.TenantID,
		SyncLogID:    syncLog.ID,
		ForceFull:    forceFull,
		Initiator:    types.TaskInitiatorFromContext(ctx),
		Trigger:      trigger,
		Language:     types.LanguageFromContextOrDefault(ctx),
	}
	langfuse.InjectTracing(ctx, payload)

	payloadJSON, _ := json.Marshal(payload)
	task := asynq.NewTask(types.TypeDataSourceSync, payloadJSON,
		// The scheduler owns retry timing through error_retry_at (15m/1h/6h).
		// Letting asynq also retry the task increments error_retry_count on each
		// quick internal retry, so a single failure could jump straight to the
		// six-hour tier. One persistent retry owner, not two.
		asynq.Queue(types.QueueSync), asynq.MaxRetry(0), asynq.Timeout(datasource.SyncTimeout(ds)))

	info, err := s.taskEnqueuer.Enqueue(task)
	if err != nil {
		logger.Errorf(ctx, "failed to enqueue sync task: %v", err)
		syncLog.Status = types.SyncLogStatusFailed
		syncLog.FinishedAt = timePtr(time.Now().UTC())
		syncLog.ErrorMessage = err.Error()
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if saveErr := s.syncLogRepo.FinishUnqueuedSync(cleanupCtx, syncLog, ds); saveErr != nil {
			return nil, errors.Join(err, fmt.Errorf("record sync enqueue failure: %w", saveErr))
		}
		recordKBActivity(ctx, s.audit, ds.TenantID, ds.KnowledgeBaseID, types.AuditActionDataSourceSyncFailed,
			"data_source", ds.ID, types.AuditOutcomeFailed,
			map[string]any{"name": ds.Name, "type": ds.Type, "sync_log_id": syncLog.ID, "trigger": trigger})
		return nil, err
	}

	logger.Infof(ctx, "sync task enqueued: ds=%s syncLog=%s", dsID, syncLog.ID)
	recordKBActivity(ctx, s.audit, ds.TenantID, ds.KnowledgeBaseID, types.AuditActionDataSourceSyncStarted,
		"data_source", ds.ID, types.AuditOutcomeAccepted,
		map[string]any{
			"name": ds.Name, "type": ds.Type, "sync_log_id": syncLog.ID,
			"task_id": info.ID, "trigger": trigger, "processing_status": "pending",
		})
	return syncLog, nil
}

// RetryFailedDocuments 只重试本数据源下解析失败的文档：逐个提交重新解析，
// 不触发全树扫描，也不动游标。用于一批文档因 docreader 抖动失败后的批量补跑。
func (s *DataSourceService) RetryFailedDocuments(ctx context.Context, dsID string) (int, error) {
	ds, err := s.GetDataSource(ctx, dsID)
	if err != nil {
		return 0, err
	}
	if ds.KnowledgeBaseID == "" {
		return 0, fmt.Errorf("%w: 数据源未绑定知识库", datasource.ErrInvalidConfig)
	}
	root := localFolderRootPath(ds)
	if root == "" {
		return 0, fmt.Errorf("%w: 数据源缺少根目录配置", datasource.ErrInvalidConfig)
	}

	// 重新解析走的是知识库写权限校验（RequireKBWrite）。入口层已经校验过 Admin
	// 与数据源归属，这里按"服务端已受理的任务"补齐该知识库的写授权。
	kb, kbErr := s.kbService.GetKnowledgeBaseByID(ctx, ds.KnowledgeBaseID)
	if kbErr != nil {
		return 0, fmt.Errorf("read knowledge base: %w", kbErr)
	}
	ctx, err = access.WithKBTaskWrite(ctx, kb, ds.TenantID)
	if err != nil {
		return 0, fmt.Errorf("%w: data source KB does not belong to its tenant", datasource.ErrInvalidConfig)
	}

	retried := 0
	page := 1
	for page <= 20 { // 上限 20 页 × 200 = 4000 篇，足够覆盖单数据源的失败面
		res, err := s.knowledgeService.ListPagedKnowledgeByKnowledgeBaseID(ctx, ds.KnowledgeBaseID,
			&types.Pagination{Page: page, PageSize: 200},
			types.KnowledgeListFilter{ParseStatus: types.ParseStatusFailed})
		if err != nil {
			return retried, err
		}
		docs, _ := res.Data.([]*types.Knowledge)
		if len(docs) == 0 {
			break
		}
		for _, k := range docs {
			// 同一个知识库可能挂多个本地目录数据源，只重试属于本数据源的失败文档。
			// 旧版记录没有 metadata.datasource_id，退回 channel 判断保持兼容（FG-5）。
			if !datasource.LocalKnowledgeOwnedBy(ds.ID, k.Channel, k.GetMetadata()) {
				continue
			}
			if _, err := s.knowledgeService.ReparseKnowledge(ctx, k.ID, nil); err != nil {
				logger.Errorf(ctx, "retry failed document %s: %v", k.ID, err)
				continue
			}
			retried++
		}
		if int64(page*200) >= res.Total {
			break
		}
		page++
	}
	return retried, nil
}

// localFolderRootPath 见同文件下方定义（返回数据源 settings 里的根目录）。

// PauseDataSource pauses a data source's scheduled syncs
func (s *DataSourceService) PauseDataSource(ctx context.Context, id string) error {
	ds, err := s.GetDataSource(ctx, id)
	if err != nil {
		return err
	}

	ds.Status = types.DataSourceStatusPaused
	if err := s.dsRepo.UpdateStatus(ctx, id, types.DataSourceStatusPaused); err != nil {
		logger.Errorf(ctx, "failed to pause data source: %v", err)
		return err
	}

	// Remove cron schedule
	s.scheduler.Remove(id)

	logger.Infof(ctx, "data source paused: id=%s", id)
	recordKBActivity(ctx, s.audit, ds.TenantID, ds.KnowledgeBaseID, types.AuditActionDataSourcePaused,
		"data_source", ds.ID, types.AuditOutcomeSuccess, map[string]any{"name": ds.Name, "type": ds.Type})
	return nil
}

// ResumeDataSource resumes a paused data source
func (s *DataSourceService) ResumeDataSource(ctx context.Context, id string) error {
	ds, err := s.GetDataSource(ctx, id)
	if err != nil {
		return err
	}
	if err := datasource.ValidateSyncSchedule(ds.SyncSchedule); err != nil {
		return err
	}
	if ds.Type == types.ConnectorTypeWecomDrive && ds.Status == types.DataSourceStatusPaused {
		if err := s.validateDataSourceConfig(ctx, ds, false); err != nil {
			return err
		}
	}

	ds.Status = types.DataSourceStatusActive
	if err := s.dsRepo.UpdateStatus(ctx, id, types.DataSourceStatusActive); err != nil {
		logger.Errorf(ctx, "failed to resume data source: %v", err)
		return err
	}

	// Re-register cron schedule
	if err := s.scheduler.AddOrUpdate(ds); err != nil {
		logger.Warnf(ctx, "failed to re-register cron for ds=%s: %v", ds.ID, err)
	}

	// C12：恢复后立即补一轮，用户不必等到下一个 30 分钟周期才看到变化。
	// 已有同步在跑时 ManualSync 会返回 ErrSyncAlreadyRunning，忽略即可。
	// taskEnqueuer 为空只出现在单元测试/裁剪部署：此时仅恢复调度，不补跑。
	if s.taskEnqueuer != nil {
		if _, syncErr := s.ManualSync(ctx, id); syncErr != nil {
			logger.Infof(ctx, "resume sync skipped for ds=%s: %v", id, syncErr)
		}
	}

	logger.Infof(ctx, "data source resumed: id=%s", id)
	recordKBActivity(ctx, s.audit, ds.TenantID, ds.KnowledgeBaseID, types.AuditActionDataSourceResumed,
		"data_source", ds.ID, types.AuditOutcomeSuccess, map[string]any{"name": ds.Name, "type": ds.Type})
	return nil
}

// GetSyncLogs retrieves sync history for a data source
func (s *DataSourceService) GetSyncLogs(ctx context.Context, dsID string, limit int, offset int) ([]*types.SyncLog, error) {
	logs, err := s.syncLogRepo.FindByDataSource(ctx, dsID, limit, offset)
	if err != nil {
		logger.Errorf(ctx, "failed to get sync logs: %v", err)
		return nil, err
	}
	return logs, nil
}

// GetSyncLog retrieves a specific sync log entry
func (s *DataSourceService) GetSyncLog(ctx context.Context, syncLogID string) (*types.SyncLog, error) {
	log, err := s.syncLogRepo.FindByID(ctx, syncLogID)
	if err != nil {
		return nil, err
	}
	return log, nil
}

// syncCompletionPersisted reports whether the data-source completion write for
// this round finished. updateSyncRunResult writes the terminal log first, so the
// log alone cannot prove completion. LastSyncAt must belong to this round, and
// a pending resync marker still requires the post-completion cleanup write.
func syncCompletionPersisted(ds *types.DataSource, syncLog *types.SyncLog) bool {
	if ds.LastSyncAt == nil || ds.LastSyncAt.Before(syncLog.StartedAt) {
		return false
	}
	config, err := ds.ParseConfig()
	if err != nil {
		return false
	}
	return !resyncRequired(config)
}

// ProcessSync handles the actual sync operation (called by asynq task)
func (s *DataSourceService) ProcessSync(ctx context.Context, task *asynq.Task) error {
	var payload types.DataSourceSyncPayload
	if err := json.Unmarshal(task.Payload(), &payload); err != nil {
		logger.Errorf(ctx, "failed to unmarshal sync payload: %v", err)
		return err
	}
	ctx = payload.Initiator.Apply(ctx)
	if payload.Language != "" {
		ctx = context.WithValue(ctx, types.LanguageContextKey, payload.Language)
	}
	taskID, _ := asynq.GetTaskID(ctx)
	ctx = withKBActivityTask(ctx, taskID, payload.Trigger)

	logger.Infof(ctx, "processing data source sync: ds=%s syncLog=%s", payload.DataSourceID, payload.SyncLogID)

	// Get sync log. It is loaded before the data source so that a redelivery of
	// an already finished round is recognised even when the data source has been
	// deleted in the meantime, instead of having its log rewritten to canceled.
	syncLog, err := s.syncLogRepo.FindByID(ctx, payload.SyncLogID)
	if errors.Is(err, datasource.ErrSyncLogNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read sync log: %w", err)
	}

	// Canceled rounds were stopped on purpose and have no completion write to
	// verify. Keep recognizing them before the data-source lookup so deletion
	// cannot rewrite the log.
	if syncLog.Status == types.SyncLogStatusCanceled {
		logger.Infof(ctx, "sync log already finished, skipping replay: ds=%s syncLog=%s status=%s",
			payload.DataSourceID, payload.SyncLogID, syncLog.Status)
		return nil
	}

	// Get data source
	ds, err := s.GetDataSource(ctx, payload.DataSourceID)
	sourceMissing := errors.Is(err, datasource.ErrDataSourceNotFound)
	if err != nil && !sourceMissing {
		return fmt.Errorf("read data source for sync: %w", err)
	}
	terminalResult := syncLog.Status == types.SyncLogStatusSuccess || syncLog.Status == types.SyncLogStatusPartial
	if sourceMissing {
		if terminalResult {
			// The source is gone, so there is no completion write left to repair.
			// Preserve the finished log rather than rewriting it as canceled.
			logger.Infof(ctx, "sync log already finished, skipping replay: ds=%s syncLog=%s status=%s",
				payload.DataSourceID, payload.SyncLogID, syncLog.Status)
			return nil
		}
		logger.Warnf(ctx, "data source not found, cancelling sync: ds=%s", payload.DataSourceID)
		return s.cancelSyncLog(ctx, syncLog, "data source has been deleted")
	}

	// A terminal log without its source completion must fall through so an
	// asynq retry can finish the writes. failed and running also fall through:
	// failed resumes from its cursor, and running is the attempt to recover.
	if terminalResult && syncCompletionPersisted(ds, syncLog) {
		logger.Infof(ctx, "sync log already finished, skipping replay: ds=%s syncLog=%s status=%s",
			payload.DataSourceID, payload.SyncLogID, syncLog.Status)
		return nil
	}

	kb, kbErr := s.kbService.GetKnowledgeBaseByID(ctx, ds.KnowledgeBaseID)
	if kbErr != nil {
		if !errors.Is(kbErr, apprepo.ErrKnowledgeBaseNotFound) {
			return fmt.Errorf("read knowledge base for sync: %w", kbErr)
		}
		logger.Warnf(ctx, "knowledge base not found, cancelling sync: kb=%s ds=%s",
			ds.KnowledgeBaseID, payload.DataSourceID)
		return s.cancelSyncLog(ctx, syncLog, "knowledge base has been deleted")
	}

	ctx, err = access.WithKBTaskWrite(ctx, kb, ds.TenantID)
	if err != nil {
		return fmt.Errorf("%w: data source KB does not belong to its tenant", asynq.SkipRetry)
	}
	if syncLog.Status == types.SyncLogStatusRunning {
		if syncLog.DataSourceID != ds.ID || syncLog.TenantID != ds.TenantID {
			return fmt.Errorf("sync log does not belong to data source: %w", asynq.SkipRetry)
		}
		ok, err := s.syncLogRepo.TouchRunningSync(ctx, syncLog)
		if err != nil || !ok {
			return err
		}
	}
	wasPaused := ds.Status == types.DataSourceStatusPaused
	ctx = withLocalFolderClaimState(ctx, ds)

	// Get connector
	connector, err := s.connectorRegistry.Get(ds.Type)
	if err != nil {
		logger.Errorf(ctx, "connector not found: type=%s", ds.Type)
		syncLog.Status = types.SyncLogStatusFailed
		syncLog.FinishedAt = timePtr(time.Now().UTC())
		syncLog.ErrorMessage = fmt.Sprintf("Connector not found: %s", ds.Type)
		_ = s.syncLogRepo.Update(ctx, syncLog)
		markDataSourceSyncError(ds, wasPaused, syncLog.ErrorMessage)
		_ = s.dsRepo.UpdateSyncState(ctx, ds)
		return err
	}

	// Parse configuration
	config, err := ds.ParseConfig()
	if err != nil {
		logger.Errorf(ctx, "failed to parse config: %v", err)
		syncLog.Status = types.SyncLogStatusFailed
		syncLog.FinishedAt = timePtr(time.Now().UTC())
		syncLog.ErrorMessage = fmt.Sprintf("Invalid configuration: %v", err)
		_ = s.syncLogRepo.Update(ctx, syncLog)
		markDataSourceSyncError(ds, wasPaused, syncLog.ErrorMessage)
		_ = s.dsRepo.UpdateSyncState(ctx, ds)
		return err
	}
	// [local-folder] 二开：同一进程内限制本地目录同步并发，防止多个
	// 大目录在同一分钟一起全树扫描。等待期间该任务仍显示 running，
	// 日志写明正在等槽位，避免用户误以为卡死。
	if ds.Type == types.ConnectorTypeLocalFolder {
		releaseSlot, slotErr := s.acquireLocalSyncSlot(ctx)
		if slotErr != nil {
			return slotErr
		}
		defer releaseSlot()
	}

	// [local-folder] 二开："立即清理"档位在每轮同步开始时先把已经标记失效的文档清掉。
	// 已经失效的文档不参与扫描比对（读文件失败就跳过），否则切换到立即清理后
	// 这些存量文档永远等不到删除。
	if ds.Type == types.ConnectorTypeLocalFolder && localFolderRetentionDays(ds) < 0 {
		if n, err := s.purgeExpiredMissingLocalFolderKnowledge(ctx, ds, false); err != nil {
			logger.Warnf(ctx, "purge missing documents at sync start failed: %v", err)
		} else if n > 0 {
			logger.Infof(ctx, "[local-folder] immediate purge removed %d missing document(s) at sync start", n)
		}
	}

	// [local-folder] 二开：把"上一轮已产出、但后台解析失败"的路径交回连接器重扫（DT-1）。
	// 异步解析结果对游标不可见，文件 mtime 不变就永远不会重来；这里按 30 分钟窗口
	// 限流后重新产出，既让失败文档能自愈，又不会让坏文件每轮硬重试。
	if ds.Type == types.ConnectorTypeLocalFolder {
		if retryPaths := s.localFolderFailedRetryPaths(ctx, ds); len(retryPaths) > 0 {
			logger.Infof(ctx, "[local-folder] re-emitting %d document(s) whose parse failed earlier",
				len(retryPaths))
			ctx = datasource.WithRetryPaths(ctx, retryPaths)
		}
		// [local-folder] 二开：告诉连接器哪些前置模型（图片 VLM / 音频 ASR）已就绪，
		// 让游标里"曾因缺模型被拒"的条目在普通增量同步里就能补进来，
		// 而不是逼用户对整个知识库强制重建（DT-5）。
		if readyExts := s.localFolderPrerequisiteReadyExts(ctx, ds); len(readyExts) > 0 {
			ctx = datasource.WithPrerequisiteReady(ctx, readyExts)
		}
	}

	// Streaming path: connectors that support it interleave fetch→ingest→
	// checkpoint so a large sync bounds memory and resumes after a timeout
	// instead of restarting (Tencent/WeKnora#2136). Others fall back below.
	if sc, ok := connector.(datasource.StreamingConnector); ok {
		return s.processSyncStreaming(ctx, sc, ds, syncLog, config, payload, wasPaused)
	}

	// Fetch items based on sync mode
	var items []types.FetchedItem
	var nextCursor *types.SyncCursor
	var fetchErr error

	if payload.ForceFull || ds.SyncMode == types.SyncModeFull {
		if full, ok := connector.(datasource.FullSyncWithCursor); ok {
			cursor, _ := ds.ParseSyncCursor()
			items, nextCursor, fetchErr = full.FetchAllFromCursor(ctx, config, config.ResourceIDs, cursor)
		} else {
			items, fetchErr = connector.FetchAll(ctx, config, config.ResourceIDs)
		}
		logger.Infof(ctx, "full sync fetched %d items", len(items))
	} else {
		// Incremental sync
		cursor, _ := ds.ParseSyncCursor()
		items, nextCursor, fetchErr = connector.FetchIncremental(ctx, config, cursor)
		logger.Infof(ctx, "incremental sync fetched %d items", len(items))
	}

	var fetchWarnings []string
	var partialFetch *datasource.PartialFetchError
	if errors.As(fetchErr, &partialFetch) {
		fetchWarnings = partialFetch.Details
		fetchErr = nil
	}

	if fetchErr != nil {
		// Persist connector cursor even when fetch failed so transient outages
		// (e.g. RSS feed downtime) do not force a full re-ingest on recovery.
		if nextCursor != nil {
			if cursorJSON, cerr := nextCursor.ToJSON(); cerr == nil {
				ds.LastSyncCursor = cursorJSON
				if uerr := s.dsRepo.UpdateSyncState(ctx, ds); uerr != nil {
					logger.Warnf(ctx, "failed to persist sync cursor after fetch error: %v", uerr)
				}
			}
		}
		logger.Errorf(ctx, "fetch operation failed: %v", fetchErr)
		syncLog.Status = types.SyncLogStatusFailed
		syncLog.FinishedAt = timePtr(time.Now().UTC())
		syncLog.ErrorMessage = fmt.Sprintf("Fetch failed: %v", fetchErr)
		_ = s.syncLogRepo.Update(ctx, syncLog)
		markDataSourceSyncError(ds, wasPaused, syncLog.ErrorMessage)
		_ = s.dsRepo.UpdateSyncState(ctx, ds)
		return fetchErr
	}

	// Process fetched items and write to knowledge base
	result := &types.SyncResult{
		Total: len(items),
	}
	if ds.Type == types.ConnectorTypeLocalFolder && nextCursor != nil {
		result.SkipReasons = localFolderCursorSkipReasons(nextCursor)
	}

	// Set tenant context so KnowledgeService can resolve tenant info correctly
	ctx = context.WithValue(ctx, types.TenantIDContextKey, ds.TenantID)

	tenant, err := s.tenantRepo.GetTenantByID(ctx, ds.TenantID)
	if err != nil {
		logger.Errorf(ctx, "failed to get tenant info: %v", err)
		syncLog.Status = types.SyncLogStatusFailed
		syncLog.FinishedAt = timePtr(time.Now().UTC())
		syncLog.ErrorMessage = fmt.Sprintf("Failed to get tenant info: %v", err)
		_ = s.syncLogRepo.Update(ctx, syncLog)
		markDataSourceSyncError(ds, wasPaused, syncLog.ErrorMessage)
		_ = s.dsRepo.UpdateSyncState(ctx, ds)
		return err
	}
	ctx = context.WithValue(ctx, types.TenantInfoContextKey, tenant)

	// Auto-tag: find or create a tag for this data source so synced items are easily identifiable
	autoTagIDs := s.resolveAutoTagIDs(ctx, ds)

	var ingestErr error
	nonBlockingFailures := 0
	for _, item := range items {
		item := item
		nonBlocking, err := s.applyFetchedItem(withKBActivitySuppressed(ctx), ds, &item, autoTagIDs, result)
		if nonBlocking || errors.Is(err, ErrInvalidFileType) {
			nonBlockingFailures++
		} else if err != nil && ingestErr == nil {
			ingestErr = err
		}
	}

	resultJSON, _ := result.ToJSON()
	if ingestErr != nil {
		// Keep the previous cursor so a retry can recover items the sink did not accept.
		s.updateSyncRunResult(ctx, ds, syncLog, result, resultJSON,
			types.SyncLogStatusFailed, ingestErr.Error(), wasPaused)
		return ingestErr
	}
	if err := allFetchedItemsFailedError(result, nonBlockingFailures); err != nil {
		logger.Errorf(ctx, "data source sync failed while processing fetched items: %v", err)
		s.updateSyncRunResult(ctx, ds, syncLog, result, resultJSON, types.SyncLogStatusFailed, err.Error(), wasPaused)
		return err
	}

	// [local-folder] 二开：每轮成功同步后清一次到期失效文档。
	// 放在这里而不是单开定时任务，是因为只有"本轮扫描确实读到了目录"才敢确认失效；
	// 目录离线时同步会整轮跳过删除判定，也就不会误清。
	if ds.Type == types.ConnectorTypeLocalFolder {
		if purged, perr := s.purgeExpiredMissingLocalFolderKnowledge(ctx, ds, false); perr != nil {
			logger.Warnf(ctx, "[local-folder] purge expired missing documents failed: %v", perr)
		} else if purged > 0 {
			logger.Infof(ctx, "[local-folder] purged %d expired missing document(s)", purged)
		}
	}

	// Update cursor for next incremental sync
	if nextCursor != nil {
		cursorJSON, _ := nextCursor.ToJSON()
		ds.LastSyncCursor = cursorJSON
	}

	ds.LastSyncAt = timePtr(time.Now().UTC())
	syncStatus := types.SyncLogStatusSuccess
	syncErrorMessage := ""
	if len(fetchWarnings) > 0 {
		syncStatus = types.SyncLogStatusPartial
		syncErrorMessage = fmt.Sprintf("Some feeds failed: %s", strings.Join(fetchWarnings, "; "))
		for _, w := range fetchWarnings {
			result.Errors = append(result.Errors, types.SyncItemError{Message: w})
		}
		resultJSON, _ = result.ToJSON()
	}
	if result.Failed > 0 {
		// Per-document failures flip the sync to partial so the drawer shows
		// which docs didn't make it (mirrors the streaming path). Deletion
		// failures additionally only retry on a later full sync.
		syncStatus = types.SyncLogStatusPartial
		if syncErrorMessage != "" {
			syncErrorMessage += "; "
		}
		syncErrorMessage += fmt.Sprintf("%d document(s) failed to sync", result.Failed)
		if result.DeletionFailed > 0 {
			syncErrorMessage += fmt.Sprintf(
				"; %d deletion failure(s) will only retry on the next full sync", result.DeletionFailed)
		}
	}
	if err := s.updateSyncRunResult(
		ctx, ds, syncLog, result, resultJSON, syncStatus, syncErrorMessage, wasPaused,
	); err != nil {
		return err
	}

	logger.Infof(ctx, "data source sync completed: ds=%s created=%d updated=%d deleted=%d",
		payload.DataSourceID, syncLog.ItemsCreated, syncLog.ItemsUpdated, syncLog.ItemsDeleted)

	return nil
}

// resolveAutoTagIDs finds or creates the per-data-source tag applied to every
// synced item so results are identifiable in the KB. A tag failure is
// non-fatal: the sync proceeds untagged.
func (s *DataSourceService) resolveAutoTagIDs(ctx context.Context, ds *types.DataSource) []string {
	autoTagIDs := []string{}
	if autoTag, tagErr := s.tagService.FindOrCreateTagByName(ctx, ds.KnowledgeBaseID, ds.Name); tagErr != nil {
		logger.Warnf(ctx, "failed to find/create auto-tag %q: %v (proceeding without tag)", ds.Name, tagErr)
	} else if autoTag != nil {
		autoTagIDs = append(autoTagIDs, autoTag.ID)
		logger.Infof(ctx, "using auto-tag %q (id=%s) for data source sync", ds.Name, autoTag.ID)
	}
	return autoTagIDs
}

// maxSyncResultErrors bounds the per-item error sample retained in
// SyncResult.Errors. That slice is persisted as jsonb and returned in every
// sync-log list response, so an unbounded list on a sync that fails thousands of
// documents means multi-MB DB rows and payloads. The accurate failure count
// lives in SyncResult.Failed (a bounded int); this list only keeps a sample for
// display (Tencent/WeKnora#2136 / #1262).
const maxSyncResultErrors = 100

// recordSyncError appends an error sample to result.Errors, capped at
// maxSyncResultErrors. Callers still increment result.Failed for the exact count.
func recordSyncError(result *types.SyncResult, item types.SyncItemError) {
	if len(result.Errors) < maxSyncResultErrors {
		result.Errors = append(result.Errors, item)
	}
}

// recordSyncSkipReason merges a per-item skip into the scan-level reason list.
// Local-folder vaults can contain thousands of images; without this, every one
// becomes an individual failure and the card reports a huge red failure count.
func recordSyncSkipReason(result *types.SyncResult, key, sample string) {
	if result == nil || key == "" {
		return
	}
	for i := range result.SkipReasons {
		if result.SkipReasons[i].Key != key {
			continue
		}
		result.SkipReasons[i].Count++
		if sample != "" && len(result.SkipReasons[i].Samples) < 10 {
			result.SkipReasons[i].Samples = append(result.SkipReasons[i].Samples, sample)
		}
		return
	}
	reason := types.SyncSkipReason{Key: key, Count: 1}
	if sample != "" {
		reason.Samples = []string{sample}
	}
	result.SkipReasons = append(result.SkipReasons, reason)
}

// recordSyncDeletedItem appends a source-deleted item sample to
// result.DeletedItems (capped at maxSyncResultErrors and deduplicated),
// resolving a human-readable title from the item, KB row, or prior sync result.
func recordSyncDeletedItem(
	result *types.SyncResult, ds *types.DataSource,
	existing *types.Knowledge, item *types.FetchedItem,
) {
	if result == nil || item == nil || len(result.DeletedItems) >= maxSyncResultErrors {
		return
	}
	for _, d := range result.DeletedItems {
		if d.ExternalID == item.ExternalID && d.SourceResourceID == item.SourceResourceID {
			return
		}
	}
	result.DeletedItems = append(result.DeletedItems, types.SyncDeletedItem{
		ExternalID:       item.ExternalID,
		SourceResourceID: item.SourceResourceID,
		Title:            resolveDeletedItemTitle(ds, existing, item),
	})
}

func resolveDeletedItemTitle(
	ds *types.DataSource, existing *types.Knowledge, item *types.FetchedItem,
) string {
	if t := strings.TrimSpace(item.Title); t != "" {
		return t
	}
	if existing != nil {
		if t := strings.TrimSpace(existing.Title); t != "" {
			return t
		}
		if t := strings.TrimSpace(existing.FileName); t != "" {
			return t
		}
	}
	if ds != nil && len(ds.LastSyncResult) > 0 {
		var prev types.SyncResult
		if err := json.Unmarshal(ds.LastSyncResult, &prev); err == nil {
			if item.ExternalID != "" {
				for _, d := range prev.DeletedItems {
					if d.Title != "" && d.ExternalID == item.ExternalID {
						return d.Title
					}
				}
			}
			if item.SourceResourceID != "" {
				matchedTitle := ""
				ambiguous := false
				for _, d := range prev.DeletedItems {
					if d.Title == "" || d.SourceResourceID != item.SourceResourceID {
						continue
					}
					if matchedTitle == "" {
						matchedTitle = d.Title
					} else if matchedTitle != d.Title {
						ambiguous = true
						break
					}
				}
				if matchedTitle != "" && !ambiguous {
					return matchedTitle
				}
			}
		}
	}
	return ""
}

// syncErrorItemLabel formats a user-facing item label for sync error samples.
// When FileName carries a folder path (e.g. Feishu Drive/Wiki path-qualified
// names) and Title is a bare name, combine them so operators can immediately
// locate the failing file.
func syncErrorItemLabel(item *types.FetchedItem) string {
	if item == nil {
		return ""
	}
	title := strings.TrimSpace(item.Title)
	fileName := strings.TrimSpace(item.FileName)
	if fileName != "" {
		folder, base := types.SplitKnowledgeRelativePath(fileName)
		if folder != "" {
			if title == "" {
				if base != "" {
					return folder + "/" + base
				}
				return fileName
			}
			if !strings.Contains(title, "/") {
				return folder + "/" + title
			}
		}
	}
	if title != "" {
		return title
	}
	return fileName
}

// isGlobalIngestAbortError reports whether an ingestion error reflects a
// workspace/context-level failure that affects all remaining items and must
// abort streaming immediately rather than isolating per item.
func isGlobalIngestAbortError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var quotaErr *types.StorageQuotaExceededError
	return errors.As(err, &quotaErr)
}

// fetchFailureSyncError maps a connector error item into a structured, user-
// facing sample. Connectors that classify their errors (Feishu) provide a stable
// i18n code + params via metadata so the frontend localises it to the viewer's
// language; the raw status/body/log_id never leaves the server logs. Connectors
// without codes keep the raw text as a Message fallback. Best practice per
// Airbyte/Fivetran/Onyx: humanised, actionable, localised UI; raw detail in logs.
func fetchFailureSyncError(item *types.FetchedItem, rawMsg string) types.SyncItemError {
	e := types.SyncItemError{Title: syncErrorItemLabel(item)}
	if code := item.Metadata["error_reason_code"]; code != "" {
		e.Code = code
		if v := item.Metadata["error_reason_code_value"]; v != "" {
			e.Params = map[string]string{"code": v}
		}
		e.Message = item.Metadata["error_reason"] // fallback if the client lacks the key
	} else {
		e.Message = rawMsg
	}
	return e
}

// [local-folder] 二开：把"源文件在/不在"落到文档的启用状态上。
// missing=true  → 停用（检索不再命中，正文、切片、向量全部保留）
// missing=false → 恢复启用，但只对带标记的文档生效，用户手动停用的不受影响
func (s *DataSourceService) setLocalFolderSourceMissing(
	ctx context.Context, knowledge *types.Knowledge, missing bool,
) error {
	if knowledge == nil || knowledge.ID == "" {
		return nil
	}
	meta := map[string]interface{}{}
	if len(knowledge.Metadata) > 0 {
		_ = json.Unmarshal(knowledge.Metadata, &meta)
	}
	status := "enabled"
	if missing {
		// 只在"第一次确认缺失"时记起点：后续每轮同步重复确认不刷新它，
		// 否则保留期会被永远推迟，失效文档永远清不掉。
		if _, exists := meta[types.MetaKeyLocalFolderSourceMissing]; !exists {
			meta[MetaKeyLocalFolderMissingSince] = time.Now().UTC().Format(time.RFC3339)
		}
		delete(meta, types.MetaKeyLocalFolderExcluded)
		delete(meta, "local_folder_excluded_reason")
		meta[types.MetaKeyLocalFolderSourceMissing] = "true"
		status = "disabled"
	} else {
		if _, wasMissing := meta[types.MetaKeyLocalFolderSourceMissing]; !wasMissing {
			if _, wasExcluded := meta[types.MetaKeyLocalFolderExcluded]; !wasExcluded {
				return nil
			}
		}
		delete(meta, types.MetaKeyLocalFolderSourceMissing)
		delete(meta, MetaKeyLocalFolderMissingSince)
		delete(meta, types.MetaKeyLocalFolderExcluded)
		delete(meta, "local_folder_excluded_reason")
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return s.knowledgeService.GetRepository().UpdateKnowledgeColumns(ctx, knowledge.ID, map[string]interface{}{
		"enable_status": status,
		"metadata":      types.JSON(raw),
		"updated_at":    time.Now(),
	})
}

// applyLocalFolderUpdate 处理"引用式文档的源文件变了 / 从消失中回来"。
// 与云端数据源的区别：没有可复制的字节，文件原地不动，因此只做两件事——
// 刷新 metadata 里的大小与时间（消失标记顺手清掉、停用的文档恢复启用），
// 再让原文件重新解析一遍。
func (s *DataSourceService) applyLocalFolderUpdate(
	ctx context.Context, ds *types.DataSource, existing *types.Knowledge,
	item *types.FetchedItem, metadata map[string]string,
) (bool, error) {
	meta := map[string]interface{}{}
	if len(existing.Metadata) > 0 {
		_ = json.Unmarshal(existing.Metadata, &meta)
	}
	for k, v := range metadata {
		meta[k] = v
	}
	wasMissing := meta[types.MetaKeyLocalFolderSourceMissing] != nil
	wasExcluded := meta[types.MetaKeyLocalFolderExcluded] != nil
	delete(meta, types.MetaKeyLocalFolderSourceMissing)
	delete(meta, MetaKeyLocalFolderMissingSince)
	delete(meta, types.MetaKeyLocalFolderExcluded)
	delete(meta, "local_folder_excluded_reason")
	raw, err := json.Marshal(meta)
	if err != nil {
		return true, fmt.Errorf("marshal local folder metadata: %w", err)
	}
	columns := map[string]interface{}{
		"metadata":   types.JSON(raw),
		"updated_at": time.Now(),
	}
	if wasMissing || wasExcluded {
		columns["enable_status"] = "enabled"
		logger.Infof(ctx, "[local-folder] source file %s is back in scope, re-enabling knowledge %s",
			item.LocalPath, existing.ID)
	}
	if err := s.knowledgeService.GetRepository().UpdateKnowledgeColumns(ctx, existing.ID, columns); err != nil {
		return true, fmt.Errorf("update local folder metadata: %w", err)
	}
	if _, err := s.knowledgeService.ReparseKnowledge(ctx, existing.ID, nil); err != nil {
		return true, fmt.Errorf("reparse local file: %w", err)
	}
	s.sweepStaleSubtree(ctx, ds, item)
	return true, nil
}

// localFolderRootPath 读取本地目录数据源的根目录（唯一来源：settings.root_path）。
// 读取失败返回空串，调用方据此跳过"认领"，退化为普通新增。
func localFolderRootPath(ds *types.DataSource) string {
	if ds == nil {
		return ""
	}
	cfg, err := ds.ParseConfig()
	if err != nil || cfg == nil {
		return ""
	}
	root, _ := cfg.Settings["root_path"].(string)
	return strings.TrimSpace(root)
}

// sameLocalFolderRoot 判断两个根目录是否指向同一位置。
// Windows 路径大小写不敏感，Linux 敏感，因此只在 Windows 上忽略大小写。
func sameLocalFolderRoot(a, b string) bool {
	a = filepath.Clean(strings.TrimSpace(a))
	b = filepath.Clean(strings.TrimSpace(b))
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// adoptLocalFolderFile 处理"解绑后重新绑定同一目录"的场景。
//
// 背景：删除数据源只是软删 data_sources 那一行，文档行与切片按既定语义保留；
// 而引用路径里带数据源 ID，新数据源再扫同一目录时去重键不命中，会重复登记一份。
//
// 认领条件（全部满足才接管，任一不满足就按新文件登记）：
//  1. 同租户、同知识库内存在 external_id 相同的文档行（本地目录的 external_id 就是相对路径）；
//  2. 该行是 localfolder:// 引用，且相对路径与本次扫描一致；
//  3. 该行指向的旧数据源已经删除（仍存活的数据源不抢它的文档）；
//  4. 目录身份成立，二选一：
//     a) 旧行登记的 local_folder_root 与新数据源根目录相同；或
//     b) 旧行是第七批之前写入的（没有 root 字段），但 local_size 与磁盘文件大小一致。
//
// 接管动作：只改"指向"和元数据，切片与向量沿用，随后重新解析一遍让正文跟上磁盘。
// 同时把同一相对路径下其余"孤儿代"一并清理，避免旧版本留下的多代重复继续叠加。
func (s *DataSourceService) adoptLocalFolderFile(
	ctx context.Context, ds *types.DataSource, item *types.FetchedItem, metadata map[string]string,
) (bool, error) {
	if s.knowledgeService == nil || ds == nil || item == nil {
		return false, nil
	}
	repo := s.knowledgeService.GetRepository()
	if repo == nil || item.LocalPath == "" || item.ExternalID == "" {
		return false, nil
	}
	// external_id 在本地目录里就是相对路径，前缀查询可以一次拿到同路径的所有代
	// （旧版本重复登记可能留下多行），再用精确相等与目录身份逐条筛。
	candidates, err := repo.FindByMetadataKeyPrefix(
		ctx, ds.TenantID, ds.KnowledgeBaseID, "external_id", item.ExternalID)
	if err != nil {
		return false, fmt.Errorf("look up adoptable local file: %w", err)
	}
	newRoot := localFolderRootPath(ds)
	var chosen *types.Knowledge
	var chosenMeta map[string]interface{}
	chosenRootMatched := false
	var staleIDs []string
	for _, cand := range candidates {
		if cand == nil || cand.ID == "" {
			continue
		}
		meta := map[string]interface{}{}
		if len(cand.Metadata) > 0 {
			_ = json.Unmarshal(cand.Metadata, &meta)
		}
		if ext, _ := meta["external_id"].(string); ext != item.ExternalID {
			continue
		}
		oldDSID, oldRel, parseErr := filesvc.ParseLocalFolderPath(cand.FilePath)
		if parseErr != nil || oldDSID == ds.ID || oldRel != item.LocalPath {
			continue
		}
		// 旧数据源仍在：说明它不是"解绑遗留"，不接管。
		if _, dsErr := s.dsRepo.FindByID(ctx, oldDSID); dsErr == nil {
			continue
		} else if !errors.Is(dsErr, datasource.ErrDataSourceNotFound) {
			continue
		}
		oldRoot, _ := meta[types.MetaKeyLocalFolderRoot].(string)
		rootMatched := oldRoot != "" && newRoot != "" && sameLocalFolderRoot(oldRoot, newRoot)
		legacyMatched := oldRoot == "" &&
			legacyLocalSizeMatches(meta, item.LocalSize) &&
			strings.EqualFold(strings.TrimSpace(cand.Title), strings.TrimSpace(item.FileName))
		if !rootMatched && !legacyMatched {
			continue
		}
		switch {
		case chosen == nil:
			chosen, chosenMeta, chosenRootMatched = cand, meta, rootMatched
		case rootMatched && !chosenRootMatched:
			// 有根目录证据的行优先作为承接行，旧行降级为待清理。
			staleIDs = append(staleIDs, chosen.ID)
			chosen, chosenMeta, chosenRootMatched = cand, meta, true
		default:
			staleIDs = append(staleIDs, cand.ID)
		}
	}
	if chosen == nil {
		return false, nil
	}

	newPath, err := filesvc.BuildLocalFolderPath(ds.ID, item.LocalPath)
	if err != nil {
		return false, fmt.Errorf("build adopted local path: %w", err)
	}
	merged := chosenMeta
	for k, v := range metadata {
		merged[k] = v
	}
	wasMissing := merged[types.MetaKeyLocalFolderSourceMissing] != nil
	delete(merged, types.MetaKeyLocalFolderSourceMissing)
	wasMissing = wasMissing || merged[types.MetaKeyLocalFolderUnbound] != nil
	delete(merged, types.MetaKeyLocalFolderUnbound)
	raw, err := json.Marshal(merged)
	if err != nil {
		return false, fmt.Errorf("marshal adopted metadata: %w", err)
	}
	columns := map[string]interface{}{
		"file_path":  newPath,
		"file_hash":  calculateStr(newPath),
		"file_size":  item.LocalSize,
		"metadata":   types.JSON(raw),
		"updated_at": time.Now(),
	}
	if wasMissing {
		columns["enable_status"] = "enabled"
	}
	if err := repo.UpdateKnowledgeColumns(ctx, chosen.ID, columns); err != nil {
		return false, fmt.Errorf("re-point adopted local file: %w", err)
	}
	// 同一相对路径的其它"孤儿代"已经没有任何数据源指向，留着只会让列表继续翻倍。
	for _, id := range staleIDs {
		if id == chosen.ID {
			continue
		}
		if delErr := s.knowledgeService.DeleteKnowledge(ctx, id); delErr != nil {
			logger.Warnf(ctx, "[local-folder] failed to retire stale duplicate %s: %v", id, delErr)
			continue
		}
		if hErr := repo.HardDeleteKnowledge(ctx, ds.TenantID, id); hErr != nil {
			logger.Warnf(ctx, "[local-folder] failed to hard-delete stale duplicate %s: %v", id, hErr)
			continue
		}
		logger.Infof(ctx, "[local-folder] retired stale duplicate knowledge %s for %s", id, item.LocalPath)
	}
	if _, err := s.knowledgeService.ReparseKnowledge(ctx, chosen.ID, nil); err != nil {
		return true, fmt.Errorf("reparse adopted local file: %w", err)
	}
	logger.Infof(ctx,
		"[local-folder] adopted orphan knowledge %s: %s -> datasource %s (root=%s)",
		chosen.ID, chosen.FilePath, ds.ID, newRoot)
	return true, nil
}

// adoptLocalFolderRename 保留旧入口，实际识别逻辑见 datasource_local_folder_relocate.go。
// 现在的范围已扩到跨目录移动、移动+改名与整目录移动，且重绑后不再重解析。
func (s *DataSourceService) adoptLocalFolderRename(
	ctx context.Context, ds *types.DataSource, item *types.FetchedItem, metadata map[string]string,
) (bool, error) {
	return s.adoptLocalFolderRelocation(ctx, ds, item, metadata)
}

// markLocalFolderDocsUnbound 在解绑本地目录数据源后，给仍指向它的文档行打标记。
// 只改 metadata，不动解析状态与索引：解绑默认保留索引（见方案 §7），
// 重绑同一目录并认领时由 adopt* 清掉这个标记。
func (s *DataSourceService) markLocalFolderDocsUnbound(ctx context.Context, ds *types.DataSource) {
	if s.knowledgeService == nil || s.knowledgeService.GetRepository() == nil || ds == nil {
		return
	}
	root := localFolderRootPath(ds)
	if root == "" {
		return
	}
	repo := s.knowledgeService.GetRepository()
	rows, err := repo.FindLocalFolderByRootAndSize(ctx, ds.TenantID, ds.KnowledgeBaseID, root, 0)
	if err != nil {
		logger.Warnf(ctx, "[local-folder] list rows for unbound mark: %v", err)
		return
	}
	marked := 0
	for _, row := range rows {
		if row == nil {
			continue
		}
		dsID, _, parseErr := filesvc.ParseLocalFolderPath(row.FilePath)
		if parseErr != nil || dsID != ds.ID {
			continue
		}
		meta := map[string]interface{}{}
		if len(row.Metadata) > 0 {
			_ = json.Unmarshal(row.Metadata, &meta)
		}
		if meta[types.MetaKeyLocalFolderSourceMissing] != nil {
			// 源文件本来就已缺失，保留更强的「源文件已删除」提示。
			continue
		}
		if v, _ := meta[types.MetaKeyLocalFolderUnbound].(string); v == "true" {
			continue
		}
		meta[types.MetaKeyLocalFolderUnbound] = "true"
		raw, marshalErr := json.Marshal(meta)
		if marshalErr != nil {
			continue
		}
		if updateErr := repo.UpdateKnowledgeColumns(ctx, row.ID, map[string]interface{}{
			"metadata": types.JSON(raw),
		}); updateErr != nil {
			logger.Warnf(ctx, "[local-folder] mark unbound for %s: %v", row.ID, updateErr)
			continue
		}
		marked++
	}
	if marked > 0 {
		logger.Infof(ctx, "[local-folder] marked %d document(s) as unbound (ds=%s)", marked, ds.ID)
	}
}

// backfillLocalFolderFingerprints 给早期登记、metadata 里还没有 mtime 的文档行补指纹。
// 只补磁盘上仍能 stat 到的文件；补不上的行（源文件已不在）保持原样，等用户处理。
func (s *DataSourceService) backfillLocalFolderFingerprints(ctx context.Context, ds *types.DataSource) {
	if s.knowledgeService == nil || s.knowledgeService.GetRepository() == nil || ds == nil {
		return
	}
	root := localFolderRootPath(ds)
	if root == "" {
		return
	}
	repo := s.knowledgeService.GetRepository()
	rows, err := repo.FindLocalFolderByRootAndSize(ctx, ds.TenantID, ds.KnowledgeBaseID, root, 0)
	if err != nil {
		logger.Warnf(ctx, "[local-folder] list rows for fingerprint backfill: %v", err)
		return
	}
	filled := 0
	for _, row := range rows {
		if row == nil {
			continue
		}
		dsID, rel, parseErr := filesvc.ParseLocalFolderPath(row.FilePath)
		if parseErr != nil || dsID != ds.ID {
			continue
		}
		meta := map[string]interface{}{}
		if len(row.Metadata) > 0 {
			_ = json.Unmarshal(row.Metadata, &meta)
		}
		if mod, _ := meta[types.MetaKeyLocalFolderModified].(string); mod != "" &&
			meta[types.MetaKeyLocalFolderContentFP] != nil {
			continue
		}
		info, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
		if statErr != nil || info.IsDir() {
			continue
		}
		if mod, _ := meta[types.MetaKeyLocalFolderModified].(string); mod == "" {
			meta[types.MetaKeyLocalFolderModified] = strconv.FormatInt(info.ModTime().UnixNano(), 10)
		}
		if _, ok := meta[types.MetaKeyLocalFolderContentFP]; !ok {
			fp, fpErr := localFolderContentFingerprint(root, rel)
			if fpErr != nil || fp == "" {
				continue
			}
			meta[types.MetaKeyLocalFolderContentFP] = fp
		}
		raw, marshalErr := json.Marshal(meta)
		if marshalErr != nil {
			continue
		}
		if updateErr := repo.UpdateKnowledgeColumns(ctx, row.ID, map[string]interface{}{
			"metadata": types.JSON(raw),
		}); updateErr != nil {
			logger.Warnf(ctx, "[local-folder] backfill fingerprint for %s: %v", row.ID, updateErr)
			continue
		}
		filled++
	}
	if filled > 0 {
		logger.Infof(ctx, "[local-folder] backfilled mtime fingerprint for %d document(s)", filled)
	}
}

// legacyLocalSizeMatches 给第七批之前写入的文档行用：那时 metadata 里还没有
// local_folder_root，只能拿登记时的大小与磁盘当前大小比对，作为"同一个文件"的最低证据。
func legacyLocalSizeMatches(meta map[string]interface{}, size int64) bool {
	if size <= 0 || meta == nil {
		return false
	}
	raw, _ := meta["local_size"].(string)
	if strings.TrimSpace(raw) == "" {
		return false
	}
	return raw == fmt.Sprintf("%d", size)
}

// disableMissingLocalFolderFile 处理"扫描发现源文件不在了"的引用式文档。
// 找不到对应文档说明它从未登记成功，计入跳过即可。
func (s *DataSourceService) disableMissingLocalFolderFile(
	ctx context.Context, ds *types.DataSource, item *types.FetchedItem, result *types.SyncResult,
) error {
	if item.ExternalID == "" || s.knowledgeService == nil || s.knowledgeService.GetRepository() == nil {
		result.Skipped++
		return nil
	}
	existing, err := s.knowledgeService.GetRepository().FindByDataSourceExternalID(
		ctx, ds.TenantID, ds.KnowledgeBaseID, ds.ID, item.ExternalID,
	)
	if err != nil {
		result.Failed++
		logger.Errorf(ctx, "failed to look up local folder knowledge for %s: %v", item.ExternalID, err)
		return nil
	}
	if existing == nil {
		result.Skipped++
		return nil
	}
	meta := map[string]interface{}{}
	if len(existing.Metadata) > 0 {
		_ = json.Unmarshal(existing.Metadata, &meta)
	}
	// 已排除（文件还在）→ 源文件真的消失：必须把状态从 excluded 切到 missing，
	// 否则它永远不会进入保留期清理。
	// 注意不能用 EnableStatus=="disabled" 判定“已经失效”：解析失败、被用户手动
	// 停用的文档同样是 disabled，却还没有 missing 标记。只有已经写过
	// source_missing 的才跳过，否则会把“解析失败后又删了磁盘文件”的文档永远
	// 留在 disabled 状态、进不了保留期。
	if meta[types.MetaKeyLocalFolderSourceMissing] != nil {
		result.Skipped++
		return nil
	}
	if err := s.setLocalFolderSourceMissing(ctx, existing, true); err != nil {
		result.Failed++
		logger.Errorf(ctx, "failed to disable missing local file %s: %v", item.ExternalID, err)
		return nil
	}
	result.Skipped++
	logger.Warnf(ctx, "local file is gone, disabled knowledge %s (source missing): %s",
		existing.ID, item.LocalPath)
	return nil
}

// disableExcludedLocalFolderFile 处理“文件还在磁盘、但被当前规则排除”的文档。
// 不设置 missing_since，因此不会被保留期清理；规则恢复后重新登记即可恢复召回。
func (s *DataSourceService) disableExcludedLocalFolderFile(
	ctx context.Context, ds *types.DataSource, item *types.FetchedItem, result *types.SyncResult,
) error {
	if item.ExternalID == "" || s.knowledgeService == nil || s.knowledgeService.GetRepository() == nil {
		result.Skipped++
		return nil
	}
	existing, err := s.knowledgeService.GetRepository().FindByDataSourceExternalID(
		ctx, ds.TenantID, ds.KnowledgeBaseID, ds.ID, item.ExternalID,
	)
	if err != nil {
		result.Failed++
		logger.Errorf(ctx, "failed to look up excluded local file %s: %v", item.ExternalID, err)
		return nil
	}
	if existing == nil {
		result.Skipped++
		return nil
	}
	meta := map[string]interface{}{}
	if len(existing.Metadata) > 0 {
		_ = json.Unmarshal(existing.Metadata, &meta)
	}
	if meta[types.MetaKeyLocalFolderExcluded] != nil && existing.EnableStatus == "disabled" {
		result.Skipped++
		return nil
	}
	delete(meta, types.MetaKeyLocalFolderSourceMissing)
	delete(meta, MetaKeyLocalFolderMissingSince)
	meta[types.MetaKeyLocalFolderExcluded] = "true"
	if item.ExclusionReason != "" {
		meta["local_folder_excluded_reason"] = item.ExclusionReason
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		result.Failed++
		return nil
	}
	if err := s.knowledgeService.GetRepository().UpdateKnowledgeColumns(ctx, existing.ID, map[string]interface{}{
		"enable_status": "disabled",
		"metadata":      types.JSON(raw),
		"updated_at":    time.Now(),
	}); err != nil {
		result.Failed++
		logger.Errorf(ctx, "failed to mark local file excluded %s: %v", item.ExternalID, err)
		return nil
	}
	result.Excluded++
	if len(result.ExcludedItems) < maxSyncResultErrors {
		result.ExcludedItems = append(result.ExcludedItems, types.SyncExcludedItem{
			ExternalID: item.ExternalID,
			Title:      existing.Title,
			Reason:     item.ExclusionReason,
		})
	}
	logger.Infof(ctx, "local file still exists but is excluded by current rules: %s (%s)",
		item.LocalPath, item.ExclusionReason)
	return nil
}

// applyFetchedItem writes a single fetched item into the knowledge base and
// updates result counters. It is the shared core of the batch loop and the
// streaming handler so item classification (deleted / empty / ingest outcome)
// stays identical across both fetch paths. Unexpected ingestion errors are
// returned so callers do not acknowledge a cursor beyond an unaccepted item.
// The boolean marks oversized downloads that should not disable scheduled syncs.
func (s *DataSourceService) applyFetchedItem(
	ctx context.Context, ds *types.DataSource, item *types.FetchedItem,
	tagIDs []string, result *types.SyncResult,
) (nonBlockingFailure bool, ingestErr error) {
	// [local-folder] 二开：文件仍在磁盘、但被当前过滤规则排除。
	// 与“源文件缺失”严格分开：保留索引与向量，停用召回，不进保留期清理。
	if item.Excluded {
		return false, s.disableExcludedLocalFolderFile(ctx, ds, item, result)
	}
	if item.IsDeleted {
		// [local-folder] 二开：本地目录的源文件消失时按"源文件删除后"档位处理：
		// 保留类档位（7/30/90/永久）只把文档置为失效（不参与召回、正文与向量保留），
		// 文件回到原路径后自动恢复；"立即清理"档位（-1）才走下面的真实删除分支。
		// sync_deletions 对本地目录已强制关闭，不再参与这里的判断。
		localImmediate := item.LocalPath != "" &&
			ds.Type == types.ConnectorTypeLocalFolder &&
			localFolderRetentionDays(ds) < 0
		if item.LocalPath != "" && !localImmediate {
			return false, s.disableMissingLocalFolderFile(ctx, ds, item, result)
		}
		selectedDeleted := item.Metadata[types.MetaKeySelectedResourceDeleted] == "true"
		if !ds.SyncDeletions && !localImmediate {
			if selectedDeleted {
				var existing *types.Knowledge
				if s.knowledgeService != nil && s.knowledgeService.GetRepository() != nil && item.ExternalID != "" {
					existing, _ = s.knowledgeService.GetRepository().FindByDataSourceExternalID(
						ctx, ds.TenantID, ds.KnowledgeBaseID, ds.ID, item.ExternalID,
					)
				}
				result.Skipped++
				recordSyncDeletedItem(result, ds, existing, item)
			}
			// Sync deletion disabled: neither count nor delete.
			return false, nil
		}
		if item.ExternalID == "" {
			logger.Warnf(ctx, "skipping deletion for item %q: empty external_id", item.Title)
			result.Skipped++
			return false, nil
		}
		// Perform real KB deletion, scoped to items owned by this data source
		// so identical external IDs from different data sources cannot collide.
		repo := s.knowledgeService.GetRepository()
		existing, lookupErr := repo.FindByDataSourceExternalID(
			ctx, ds.TenantID, ds.KnowledgeBaseID, ds.ID, item.ExternalID,
		)
		if lookupErr != nil {
			logger.Errorf(ctx, "failed to find deleted knowledge for external_id=%s (ds=%s, kb=%s): %v",
				item.ExternalID, ds.ID, ds.KnowledgeBaseID, lookupErr)
			result.Failed++
			result.DeletionFailed++
			recordSyncError(result, types.SyncItemError{
				Title:   item.Title,
				Code:    "deletion_lookup_failed",
				Message: "Failed to look up the item before deletion; see server logs",
			})
			return false, nil
		}
		if existing == nil {
			// Deletion is idempotent: the source item may already have been
			// removed manually or by an earlier sync.
			s.sweepStaleSubtree(ctx, ds, item)
			result.Skipped++
			if selectedDeleted {
				recordSyncDeletedItem(result, ds, nil, item)
			}
			return false, nil
		}
		if deleteErr := s.knowledgeService.DeleteKnowledge(ctx, existing.ID); deleteErr != nil {
			// The cursor is already past this item, so a failed deletion normally
			// retries only on a later full sync. Counted separately so the
			// sync-log message can warn the operator about this gap.
			result.Failed++
			result.DeletionFailed++
			logger.Errorf(ctx, "failed to delete knowledge %s for external_id=%s (ds=%s): %v",
				existing.ID, item.ExternalID, ds.ID, deleteErr)
			recordSyncError(result, types.SyncItemError{
				Title:   item.Title,
				Code:    "deletion_failed",
				Message: "Deletion failed; see server logs",
			})
			return false, nil
		}
		if herr := repo.HardDeleteKnowledge(ctx, ds.TenantID, existing.ID); herr != nil {
			result.Failed++
			result.DeletionFailed++
			logger.Errorf(ctx, "failed to hard-delete knowledge %s for external_id=%s (ds=%s): %v",
				existing.ID, item.ExternalID, ds.ID, herr)
			recordSyncError(result, types.SyncItemError{
				Title:   item.Title,
				Code:    "deletion_failed",
				Message: "Deletion failed; see server logs",
			})
			return false, nil
		}
		s.sweepStaleSubtree(ctx, ds, item)
		result.Deleted++
		recordSyncDeletedItem(result, ds, existing, item)
		return false, nil
	}

	// [local-folder] 二开：本地目录条目刻意不带内容——它是"原地引用"，
	// 只有 LocalPath；若沿用"无 Content/URL 即跳过"的旧判定，目录里的
	// 文件会在这一步被全部丢弃（created=0/skipped=N）。
	if len(item.Content) == 0 && item.URL == "" && item.LocalPath == "" {
		// Check if this is an error item from the connector (failed to fetch content)
		if errMsg, hasErr := item.Metadata["error"]; hasErr {
			logger.Warnf(ctx, "item %q (external_id=%s) fetch failed: %s", item.Title, item.ExternalID, errMsg)
			result.Failed++
			recordSyncError(result, fetchFailureSyncError(item, errMsg))
			code := item.Metadata["error_reason_code"]
			return code == "dingtalk_document_too_large" || code == "wecom_drive_file_too_large", nil
		} else {
			logger.Infof(ctx, "skipping item %q (external_id=%s): no content or URL", item.Title, item.ExternalID)
			result.Skipped++
		}
		return false, nil
	}

	isUpdate, err := s.ingestItem(ctx, ds, item, tagIDs)
	if err != nil {
		itemLabel := syncErrorItemLabel(item)
		var dupErr *types.DuplicateKnowledgeError
		var appErr *werrors.AppError
		var quotaErr *types.StorageQuotaExceededError
		switch {
		case errors.As(err, &dupErr):
			// Duplicate file/URL is not a failure — count as skipped.
			logger.Infof(ctx, "item %q (external_id=%s) already exists, skipping", item.Title, item.ExternalID)
			result.Skipped++
		case errors.Is(err, ErrInvalidFileType):
			result.Failed++
			recordSyncError(result, types.SyncItemError{
				Title: itemLabel, Code: "unsupported_file_type", Message: "Unsupported file type",
			})
			return false, err
		case errors.Is(err, ErrInvalidURL):
			result.Failed++
			recordSyncError(result, types.SyncItemError{
				Title: itemLabel, Code: "invalid_url", Message: "Invalid or unsafe URL",
			})
			return true, nil
		case errors.Is(err, errInvalidJSONContent):
			result.Failed++
			recordSyncError(result, types.SyncItemError{
				Title:   itemLabel,
				Code:    "invalid_json_content",
				Message: "Invalid or empty JSON file content",
			})
			return true, nil
		case errors.As(err, &appErr) && appErr.Code == werrors.ErrImportPrerequisiteMissing:
			// A missing VLM/ASR prerequisite cannot succeed *right now*, but it is
			// pure configuration: once the operator binds a model the same bytes
			// import fine. Local-folder vaults often carry thousands of pasted
			// images; treating every one as a failure turns a healthy vault into
			// "16k failed" and hides a real defect.
			//
			// [local-folder] 二开（DT-5）：本地上传/目录的图片与音频改为"记跳过 +
			// 交回连接器记为待重放"。与官方的关键差别是游标不再把这类条目当
			// 永久拒绝：模型补齐后下一轮普通同步会自动补进来，不必全库重建。
			// 其他连接器（远程源）保持官方语义，避免把远端不可重放项也标成待重放。
			ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(item.FileName)), ".")
			if ds.Type == types.ConnectorTypeLocalFolder && (IsImageType(ext) || IsAudioType(ext)) {
				result.Skipped++
				reason := "image_requires_vlm"
				if IsAudioType(ext) {
					reason = "audio_requires_asr"
				}
				recordSyncSkipReason(result, reason, itemLabel)
				return false, fmt.Errorf("%w: %s", datasource.ErrPrerequisiteSkipped, appErr.Message)
			}
			result.Failed++
			recordSyncError(result, types.SyncItemError{
				Title:   itemLabel,
				Code:    "prerequisite_not_configured",
				Message: appErr.Message,
			})
			return true, nil
		case errors.As(err, &appErr) && appErr.Code == werrors.ErrValidation:
			// Filename or folder-path validation errors cannot succeed until
			// the source item is renamed; keep them visible without blocking
			// unrelated files or newly added directories.
			result.Failed++
			recordSyncError(result, types.SyncItemError{
				Title:   itemLabel,
				Code:    "invalid_item_name",
				Message: "File name or folder path contains invalid characters or exceeds the length limit",
			})
			return true, nil
		case errors.As(err, &quotaErr):
			logger.Warnf(ctx, "failed to ingest item %q (external_id=%s): %v", item.Title, item.ExternalID, err)
			result.Failed++
			recordSyncError(result, types.SyncItemError{
				Title:   itemLabel,
				Code:    "storage_quota_exceeded",
				Message: "Storage quota exceeded",
			})
			return false, &dataSourceIngestError{cause: err}
		default:
			logger.Warnf(ctx, "failed to ingest item %q (external_id=%s): %v", item.Title, item.ExternalID, err)
			result.Failed++
			recordSyncError(result, types.SyncItemError{
				Title:   itemLabel,
				Code:    "ingest_failed",
				Message: "Ingest failed; see server logs",
			})
			return false, &dataSourceIngestError{cause: err}
		}
	} else if isUpdate {
		result.Updated++
	} else {
		result.Created++
	}
	return false, nil
}

// streamStartCursor decides which cursor a streaming fetch should resume from.
// A user-triggered full sync on its first attempt drops the cursor so every
// item is re-fetched; a retried full sync (attempt > 0) and every incremental
// sync resume from the last persisted checkpoint so a timed-out run converges
// instead of restarting from scratch.
func streamStartCursor(ds *types.DataSource, forceFull bool, attempt int) (*types.SyncCursor, error) {
	if forceFull && attempt == 0 {
		return nil, nil
	}
	return ds.ParseSyncCursor()
}

// feishuSettingResyncRequired is the one-shot upgrade marker key. Legacy
// feishu/lark data sources are stamped by migration 000122 (sqlite 000040).
const feishuSettingResyncRequired = "resync_required"

// resyncRequired reads the one-shot upgrade marker out of parsed config
// Settings. Tolerates both bool and string encodings. The marker is stamped
// onto legacy feishu/lark data sources by migration 000122 (sqlite 000040)
// when the per-source parse_mode shipped; it upgrades their next sync — even
// a scheduled incremental one — to a full pass so existing documents re-ingest
// with folder paths and block-level parsing.
func resyncRequired(cfg *types.DataSourceConfig) bool {
	if cfg == nil {
		return false
	}
	switch v := cfg.Settings[feishuSettingResyncRequired].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	default:
		return false
	}
}

// clearResyncMarker removes the one-shot upgrade marker after the upgraded sync
// succeeded so it never fires again. Streaming path only: the feishu/lark
// connectors the migration tags all implement StreamingConnector.
func (s *DataSourceService) clearResyncMarker(ctx context.Context, ds *types.DataSource) {
	cfg, err := ds.ParseConfig()
	if err == nil && cfg.Settings[feishuSettingResyncRequired] == nil {
		return
	}
	// Re-read the row before writing: the upgraded sync may have run long, and
	// a full-row Update from the sync-start snapshot would silently revert
	// concurrent user edits (settings, resource_ids, schedule…). Only the
	// marker removal is ours to persist.
	fresh, err := s.dsRepo.FindByID(ctx, ds.ID)
	if err != nil {
		logger.Warnf(ctx, "failed to clear resync_required marker, re-read failed: ds=%s err=%v", ds.ID, err)
		return
	}
	cfg, err = fresh.ParseConfig()
	if err != nil {
		logger.Warnf(ctx, "failed to clear resync_required marker, config unreadable: ds=%s err=%v", ds.ID, err)
		return
	}
	if cfg.Settings[feishuSettingResyncRequired] == nil {
		return
	}
	delete(cfg.Settings, feishuSettingResyncRequired)
	blob, err := cfg.ToJSON()
	if err != nil {
		logger.Warnf(ctx, "failed to clear resync_required marker, config re-encode failed: ds=%s err=%v", ds.ID, err)
		return
	}
	beforeConfig := fresh.Config
	fresh.Config = blob
	if err := s.dsRepo.PatchSyncSettings(ctx, fresh, beforeConfig, []string{"config"}); err != nil {
		logger.Warnf(ctx, "failed to clear resync_required marker: ds=%s err=%v", ds.ID, err)
	}
}

// maxConsecutiveIsolatedIngestFailures caps how many consecutive unexpected
// item ingest failures an isolating streaming connector may skip before the
// sync aborts as a systemic storage/DB outage instead of burning remote API
// budget across the remaining tree.
const maxConsecutiveIsolatedIngestFailures = 10

// streamSyncHandler adapts a streaming fetch to the knowledge-base ingest path.
// Emit ingests each item as it arrives (bounding memory) and Checkpoint persists
// the connector cursor plus live progress counts at page boundaries.
type streamSyncHandler struct {
	svc       *DataSourceService
	ds        *types.DataSource
	tagIDs    []string
	result    *types.SyncResult
	syncLog   *types.SyncLog
	ingestErr error
	// Count separately from the capped error samples; unsupported and oversized
	// files must not disable future syncs, including runs with both failure types.
	nonBlockingFailures int
	// isolateItemFailures is true when the connector tracks per-item cursors
	// independently and honors datasource.ErrItemIngestFailed by leaving only
	// the failed item unadvanced instead of aborting the whole round.
	isolateItemFailures       bool
	consecutiveIngestFailures int
	// unchangedItems counts in-scope items skipped by the connector's cursor
	// fast-path as already up to date during this run.
	unchangedItems int
}

var _ datasource.UnchangedItemRecorder = (*streamSyncHandler)(nil)

// RecordUnchanged marks one in-scope item as verified unchanged via cursor.
func (h *streamSyncHandler) RecordUnchanged() {
	h.unchangedItems++
}

// Emit ingests one streamed item. Unexpected ingestion errors either isolate
// the single item (for ItemFailureIsolatingConnector, up to the consecutive
// failure cap) or abort the stream before the connector can checkpoint past it.
func (h *streamSyncHandler) Emit(ctx context.Context, item types.FetchedItem) error {
	if h.ingestErr != nil {
		return h.ingestErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	h.result.Total++
	failedBefore := h.result.Failed
	createdBefore := h.result.Created
	updatedBefore := h.result.Updated
	nonBlocking, err := h.svc.applyFetchedItem(withKBActivitySuppressed(ctx), h.ds, &item, h.tagIDs, h.result)
	if item.RetryOnFailure && h.result.Failed > failedBefore {
		h.ingestErr = fmt.Errorf("streamed item %q was not accepted; retry synchronization", item.ExternalID)
		return h.ingestErr
	}
	// [local-folder] 二开（DT-5）：前置模型缺失既不是失败、也不是"已入库"。
	// 必须在 nonBlocking 归一化之前返回，让连接器把条目转为待重放标记；
	// 若被吞成 nil，连接器会以为入库成功而推进指纹，模型补齐后再也回不来。
	if errors.Is(err, datasource.ErrPrerequisiteSkipped) {
		h.consecutiveIngestFailures = 0
		return err
	}
	if nonBlocking || errors.Is(err, ErrInvalidFileType) {
		h.nonBlockingFailures++
		err = nil
	}
	if err == nil {
		// WeCom Drive fingerprints accepted documents. Report even non-blocking
		// rejections so a failed import stays eligible for the next sync.
		if h.isolateItemFailures && h.ds.Type == types.ConnectorTypeWecomDrive && h.result.Failed > failedBefore {
			return datasource.ErrItemIngestFailed
		}
		if h.result.Created > createdBefore || h.result.Updated > updatedBefore {
			h.consecutiveIngestFailures = 0
		}
		return nil
	}
	if h.isolateItemFailures && !isGlobalIngestAbortError(err) {
		h.consecutiveIngestFailures++
		if h.consecutiveIngestFailures < maxConsecutiveIsolatedIngestFailures {
			return fmt.Errorf("%w: %w", datasource.ErrItemIngestFailed, err)
		}
	}
	h.ingestErr = err
	return h.ingestErr
}

// Checkpoint persists the connector cursor onto the data source and mirrors the
// running counts into the sync log so progress survives a crash and the UI can
// reflect a long sync mid-flight instead of jumping from 0 to done.
func (h *streamSyncHandler) Checkpoint(ctx context.Context, cursor *types.SyncCursor) error {
	if h.ingestErr != nil {
		return h.ingestErr
	}
	if cursor == nil {
		return nil
	}
	cursorJSON, err := cursor.ToJSON()
	if err != nil {
		return err
	}
	h.ds.LastSyncCursor = cursorJSON
	if err := h.svc.dsRepo.UpdateSyncState(ctx, h.ds); err != nil {
		return err
	}

	// Best-effort live progress; a failure here must not abort the sync.
	h.syncLog.ItemsTotal = h.result.Total
	h.syncLog.ItemsCreated = h.result.Created
	h.syncLog.ItemsUpdated = h.result.Updated
	h.syncLog.ItemsDeleted = h.result.Deleted
	h.syncLog.ItemsSkipped = h.result.Skipped
	h.syncLog.ItemsFailed = h.result.Failed
	if err := h.svc.syncLogRepo.UpdateResult(ctx, h.syncLog); err != nil {
		logger.Warnf(ctx, "failed to persist sync log progress at checkpoint: %v", err)
	}
	return nil
}

// streamingFetch dispatches to FetchFullStream when a connector can re-fetch
// every item while keeping the stored cursor as the deletion baseline. Other
// streaming connectors keep FetchStream, including force-full runs that drop
// the cursor on the first attempt via streamStartCursor.
func streamingFetch(
	ctx context.Context,
	sc datasource.StreamingConnector,
	config *types.DataSourceConfig,
	forceFull bool,
	startCursor, fullBaseline *types.SyncCursor,
	h datasource.StreamHandler,
) (*types.SyncCursor, error) {
	if forceFull {
		if full, ok := sc.(datasource.FullStreamingConnector); ok {
			return full.FetchFullStream(ctx, config, fullBaseline, h)
		}
	}
	return sc.FetchStream(ctx, config, startCursor, h)
}

// processSyncStreaming runs a sync through a StreamingConnector, ingesting each
// item as it arrives and checkpointing progress so the run is memory-bounded and
// resumable after a timeout.
func (s *DataSourceService) processSyncStreaming(
	ctx context.Context, sc datasource.StreamingConnector,
	ds *types.DataSource, syncLog *types.SyncLog,
	config *types.DataSourceConfig, payload types.DataSourceSyncPayload, wasPaused bool,
) error {
	// Tenant + auto-tag setup must precede fetching because the stream ingests
	// each item on the fly.
	ctx = context.WithValue(ctx, types.TenantIDContextKey, ds.TenantID)
	tenant, err := s.tenantRepo.GetTenantByID(ctx, ds.TenantID)
	if err != nil {
		logger.Errorf(ctx, "failed to get tenant info: %v", err)
		s.updateSyncRunResult(ctx, ds, syncLog, &types.SyncResult{}, nil,
			types.SyncLogStatusFailed, fmt.Sprintf("Failed to get tenant info: %v", err), wasPaused)
		return err
	}
	ctx = context.WithValue(ctx, types.TenantInfoContextKey, tenant)

	autoTagIDs := s.resolveAutoTagIDs(ctx, ds)

	forceFull := payload.ForceFull || ds.SyncMode == types.SyncModeFull
	if resyncRequired(config) {
		// One-shot legacy upgrade (design §7). The marker is cleared only
		// after the run succeeds below; a failure keeps it so the retry
		// resumes the upgraded pass from its checkpoint.
		forceFull = true
	}
	// 只有用户显式“强制重建”（trigger=rebuild）才要求本地目录连接器忽略指纹
	// 与失败退避，把全部文件重新投递解析。定时全量/全量模式轮次不在此列，
	// 仍由 localfolder 指纹保证“全量扫描不重解析”（S2），删除基线也不受影响。
	if payload.Trigger == syncTriggerRebuild {
		ctx = datasource.WithForceReparse(ctx)
	}
	attempt, maxRetry := taskRetryState(ctx)
	// 全量轮次首轮丢弃游标，让不支持 FullStreaming 的连接器也重新拉全量；
	// 支持 FullStreamingConnector 的连接器（本地目录、飞书、Confluence、Seafile、
	// Nextcloud）走 FetchFullStream，由连接器自己保留指纹表并把旧清单当删除基线，
	// 因此"全量模式"不会把未变化的文件重新解析一遍（S2 验证项）。
	startCursor, err := streamStartCursor(ds, forceFull, attempt)
	if err != nil {
		logger.Errorf(ctx, "failed to parse sync cursor: %v", err)
		s.updateSyncRunResult(ctx, ds, syncLog, &types.SyncResult{}, nil,
			types.SyncLogStatusFailed, fmt.Sprintf("Invalid cursor: %v", err), wasPaused)
		return err
	}

	// Throttling can interrupt a full sync before its first checkpoint.
	// Drive stamps LastSyncTime only after finishing a traversal. Never
	// resume a full sync from the preceding completed round.
	if forceFull && ds.Type == types.ConnectorTypeWecomDrive && startCursor != nil &&
		!startCursor.LastSyncTime.IsZero() && startCursor.LastSyncTime.Before(syncLog.StartedAt) {
		startCursor = nil
	}

	isolateItemFailures := false
	if iso, ok := sc.(datasource.ItemFailureIsolatingConnector); ok && iso.IsolatesItemIngestFailures() {
		isolateItemFailures = true
	}
	result := &types.SyncResult{}
	if ds.Type == types.ConnectorTypeWecomDrive && attempt > 0 && syncLog.Status == types.SyncLogStatusRunning {
		// The resumed scan skips accepted fingerprints. Retain their counts,
		// while letting this attempt re-evaluate failures.
		result.Created, result.Updated = syncLog.ItemsCreated, syncLog.ItemsUpdated
		result.Skipped = syncLog.ItemsSkipped
		result.Total = result.Created + result.Updated + result.Skipped
	}
	handler := &streamSyncHandler{
		svc:                 s,
		ds:                  ds,
		tagIDs:              autoTagIDs,
		result:              result,
		syncLog:             syncLog,
		isolateItemFailures: isolateItemFailures,
	}

	fullBaseline := startCursor
	// 全量轮次必须把已持久化的完整游标交给 FullStreamingConnector：它只作为
	// 删除对账基线（旧清单里有、本轮扫不到的判为消失）；指纹表是否复用由各
	// 连接器自己决定（本地目录保留指纹，未变化文件不重解析）。
	if forceFull {
		if _, ok := sc.(datasource.FullStreamingConnector); ok {
			baseline, cursorErr := ds.ParseSyncCursor()
			if cursorErr != nil {
				logger.Errorf(ctx, "failed to parse full-sync cursor: %v", cursorErr)
				s.updateSyncRunResult(ctx, ds, syncLog, result, nil,
					types.SyncLogStatusFailed, fmt.Sprintf("Invalid cursor: %v", cursorErr), wasPaused)
				return cursorErr
			}
			fullBaseline = baseline
		}
	}

	nextCursor, fetchErr := streamingFetch(ctx, sc, config, forceFull, startCursor, fullBaseline, handler)
	abortErrMsg := ""
	if handler.ingestErr != nil {
		// Do not publish a final cursor even if the connector ignored an Emit error.
		fetchErr = handler.ingestErr
		abortErrMsg = handler.ingestErr.Error()
	} else if fetchErr != nil {
		abortErrMsg = fmt.Sprintf("Fetch failed: %v", fetchErr)
	}
	if fetchErr != nil {
		// Keep the checkpoint and the running log while the queue retries.
		// The scheduler uses that log to avoid starting an overlapping sync.
		limited := errors.Is(fetchErr, datasource.ErrRateLimited)
		if limited && attempt < maxRetry {
			logger.Warnf(ctx, "data source rate limited, awaiting retry: ds=%s", ds.ID)
			return fetchErr
		}
		logger.Errorf(ctx, "streaming sync failed: %v", fetchErr)
		resultJSON, _ := result.ToJSON()
		// A temporary quota error must not take an active source off its schedule.
		preserveStatus := wasPaused || limited
		s.updateSyncRunResult(ctx, ds, syncLog, result, resultJSON,
			types.SyncLogStatusFailed, abortErrMsg, preserveStatus)
		return fetchErr
	}

	// [local-folder] 二开：游标命中"内容未变"的条目已由连接器走
	// RecordUnchangedItem 快路径登记，这里只按独立字段记数（result.Unchanged），
	// 不并入 Total/Skipped —— 这两个字段的口径是"本轮真正进入处理管道的条目"，
	// 日志抽屉用单独一行展示"扫到但未变化 N 项"。
	if ds.Type == types.ConnectorTypeLocalFolder && handler.unchangedItems > 0 {
		result.Unchanged = handler.unchangedItems
	}

	resultJSON, _ := result.ToJSON()
	// [local-folder] 二开：把扫描阶段被跳过的文件按类别/数量/示例带进同步结果。
	// 这些不是失败，单独放在 result.skip_reasons 里，供日志抽屉展示；状态仍
	// 由下面的 warnings 与 result.Failed 决定。
	if ds.Type == types.ConnectorTypeLocalFolder && nextCursor != nil {
		if reasons := localFolderCursorSkipReasons(nextCursor); len(reasons) > 0 {
			result.SkipReasons = reasons
			if b, merr := result.ToJSON(); merr == nil {
				resultJSON = b
			}
		}
	}
	// When the stream completed without aborting and at least one in-scope item
	// was already verified up to date via the cursor fast-path, a lingering
	// per-item failure is a partial sync rather than a total outage. Keeping
	// ds.Status active preserves scheduled incremental syncs so new/edited
	// documents keep syncing and the failed item retries on future ticks.
	if handler.unchangedItems == 0 {
		if err := allFetchedItemsFailedError(result, handler.nonBlockingFailures); err != nil {
			logger.Errorf(ctx, "streaming sync failed while processing fetched items: %v", err)
			_ = s.updateSyncRunResult(
				ctx, ds, syncLog, result, resultJSON, types.SyncLogStatusFailed, err.Error(), wasPaused,
			)
			return err
		}
	}

	// Persist the final cursor for the next incremental sync.
	if nextCursor != nil {
		if cursorJSON, cerr := nextCursor.ToJSON(); cerr == nil {
			ds.LastSyncCursor = cursorJSON
		}
	}
	ds.LastSyncAt = timePtr(time.Now().UTC())

	// Surface per-document failures as a partial sync (not silent success), so
	// the sync-log drawer's failure detail explains which docs didn't make it —
	// the visibility gap behind "status normal but not everything syncs"
	// (Tencent/WeKnora#2136). Fetch failures abort the stream before the failed
	// page is checkpointed, so the next run retries them; deletion failures are
	// past the cursor and only retry on a full sync in the normal case (see
	// applyFetchedItem).
	status := types.SyncLogStatusSuccess
	errMsg := ""
	if result.Failed > 0 {
		status = types.SyncLogStatusPartial
		errMsg = fmt.Sprintf("%d document(s) failed to sync", result.Failed)
		if result.DeletionFailed > 0 {
			errMsg += fmt.Sprintf("; %d deletion failure(s) will only retry on the next full sync", result.DeletionFailed)
		}
	}
	// [local-folder] 二开：扫描时被跳过的无权限目录/超长路径属于"没同步完整"，
	// 以前只在内部计数里躺着，用户看不到原因。这里提升为部分成功并写明路径样例。
	if warnings := localFolderCursorWarnings(nextCursor); len(warnings) > 0 {
		status = types.SyncLogStatusPartial
		if errMsg != "" {
			errMsg += "; "
		}
		errMsg += strings.Join(warnings, "; ")
	}
	if err := s.updateSyncRunResult(ctx, ds, syncLog, result, resultJSON, status, errMsg, wasPaused); err != nil {
		return err
	}
	// [local-folder] 二开：本轮之前的文档行没有 mtime 指纹，补齐后才能把"改名"认成更新。
	if ds.Type == types.ConnectorTypeLocalFolder {
		s.backfillLocalFolderFingerprints(ctx, ds)
	}
	// The upgraded full pass succeeded (success or partial — per-document
	// failures are a normal retryable condition): retire the marker so it
	// never fires again. Failed runs returned earlier and keep it.
	if resyncRequired(config) {
		s.clearResyncMarker(ctx, ds)
	}
	logger.Infof(ctx, "streaming sync completed: ds=%s created=%d updated=%d deleted=%d skipped=%d failed=%d",
		payload.DataSourceID, result.Created, result.Updated, result.Deleted, result.Skipped, result.Failed)
	return nil
}

// cancelSyncLog persists the canceled terminal state for a sync whose data
// source or knowledge base was deleted. The caller must return its error:
// an Asynq retry is the only path that can write the state after a transient
// failure, and acknowledging with the log still "running" leaves the round
// stuck until the next sync.
func (s *DataSourceService) cancelSyncLog(
	ctx context.Context, syncLog *types.SyncLog, message string,
) error {
	syncLog.Status = types.SyncLogStatusCanceled
	syncLog.FinishedAt = timePtr(time.Now().UTC())
	syncLog.ErrorMessage = message
	if err := s.syncLogRepo.Update(ctx, syncLog); err != nil {
		return fmt.Errorf("record canceled sync log: %w", err)
	}
	return nil
}

func mergeDeletedItems(cur, prev []types.SyncDeletedItem) []types.SyncDeletedItem {
	if len(prev) == 0 {
		return cur
	}
	out := make([]types.SyncDeletedItem, 0, min(len(cur)+len(prev), maxSyncResultErrors))
	for _, d := range cur {
		if len(out) >= maxSyncResultErrors {
			return out
		}
		out = append(out, d)
	}
	for _, p := range prev {
		if len(out) >= maxSyncResultErrors {
			break
		}
		seen := false
		for _, existing := range out {
			if existing.ExternalID == p.ExternalID && existing.SourceResourceID == p.SourceResourceID {
				seen = true
				break
			}
		}
		if !seen {
			out = append(out, p)
		}
	}
	return out
}

func (s *DataSourceService) updateSyncRunResult(
	ctx context.Context,
	ds *types.DataSource,
	syncLog *types.SyncLog,
	result *types.SyncResult,
	resultJSON types.JSON,
	status string,
	errorMessage string,
	preserveStatus bool,
) error {
	syncLog.ItemsTotal = result.Total
	syncLog.ItemsCreated = result.Created
	syncLog.ItemsUpdated = result.Updated
	syncLog.ItemsDeleted = result.Deleted
	syncLog.ItemsSkipped = result.Skipped
	syncLog.ItemsFailed = result.Failed
	syncLog.Status = status
	syncLog.FinishedAt = timePtr(time.Now().UTC())
	syncLog.ErrorMessage = errorMessage
	syncLog.Result = resultJSON
	logErr := s.syncLogRepo.UpdateResult(ctx, syncLog)
	if logErr != nil {
		logger.Errorf(ctx, "failed to update sync log: %v", logErr)
	}

	priorStatus := ds.Status
	if !preserveStatus {
		if status == types.SyncLogStatusFailed {
			ds.Status = types.DataSourceStatusError
			// [local-folder] 二开：连续失败按次数递增退避，供调度器择时重试。
			ds.ErrorRetryCount++
			ds.ErrorRetryAt = timePtr(time.Now().UTC().Add(datasource.ErrorRetryDelay(ds.ErrorRetryCount)))
		} else {
			ds.Status = types.DataSourceStatusActive
			// A successful/partial round clears the failure streak; the scheduler
			// then treats the source as healthy again.
			ds.ErrorRetryCount = 0
			ds.ErrorRetryAt = nil
		}
	}
	ds.ErrorMessage = errorMessage
	dsResultJSON := resultJSON
	if status == types.SyncLogStatusFailed && result != nil {
		if prev, err := ds.ParseSyncResult(); err == nil && prev != nil && len(prev.DeletedItems) > 0 {
			mergedItems := mergeDeletedItems(result.DeletedItems, prev.DeletedItems)
			if len(mergedItems) > len(result.DeletedItems) {
				merged := *result
				merged.DeletedItems = mergedItems
				if b, merr := merged.ToJSON(); merr == nil {
					dsResultJSON = b
				}
			}
		}
	}
	ds.LastSyncResult = dsResultJSON
	sourceErr := s.dsRepo.UpdateSyncState(ctx, ds)
	if sourceErr != nil {
		logger.Errorf(ctx, "failed to update data source: %v", sourceErr)
	} else if s.scheduler != nil && priorStatus == types.DataSourceStatusError &&
		ds.Status == types.DataSourceStatusActive {
		// Re-read persisted status so a concurrent PauseDataSource is never undone.
		if fresh, ferr := s.dsRepo.FindByID(ctx, ds.ID); ferr == nil && fresh != nil {
			if serr := s.scheduler.AddOrUpdate(fresh); serr != nil {
				logger.Warnf(ctx, "failed to restore cron schedule after sync recovery for ds=%s: %v", ds.ID, serr)
			}
		}
	}
	if err := errors.Join(logErr, sourceErr); err != nil {
		return fmt.Errorf("persist sync result: %w", err)
	}
	action := types.AuditActionDataSourceSyncCompleted
	outcome := types.AuditOutcomeSuccess
	if status == types.SyncLogStatusFailed {
		action = types.AuditActionDataSourceSyncFailed
		outcome = types.AuditOutcomeFailed
	} else if status == types.SyncLogStatusPartial {
		outcome = types.AuditOutcomePartial
	}
	recordKBActivity(ctx, s.audit, ds.TenantID, ds.KnowledgeBaseID, action,
		"data_source", ds.ID, outcome,
		map[string]any{
			"name": ds.Name, "type": ds.Type, "sync_log_id": syncLog.ID,
			"total": result.Total, "created": result.Created, "updated": result.Updated,
			"deleted": result.Deleted, "skipped": result.Skipped, "failed": result.Failed,
		})
	return nil
}

func allFetchedItemsFailedError(result *types.SyncResult, nonBlockingFailures int) error {
	if result == nil || result.Total == 0 {
		return nil
	}
	if result.Failed != result.Total || result.Created != 0 || result.Updated != 0 ||
		result.Deleted != 0 || result.Skipped != 0 {
		return nil
	}
	// An oversized or unsupported file will not recover by replaying the same
	// task. Keep the failure visible as a partial run. Oversized downloads retain
	// their connector revision until the source file is replaced. Other failures
	// still follows the existing failure/retry path, even beyond the sample cap.
	if nonBlockingFailures == result.Failed {
		return nil
	}

	detail := ""
	if len(result.Errors) > 0 {
		detail = result.Errors[0].Display()
		const maxDetailLen = 500
		if len(detail) > maxDetailLen {
			// Back off to a rune boundary: a partial multi-byte rune is invalid
			// UTF-8, which PostgreSQL rejects when the error is persisted.
			cut := maxDetailLen
			for cut > 0 && !utf8.RuneStart(detail[cut]) {
				cut--
			}
			detail = detail[:cut] + "..."
		}
	}
	if detail == "" {
		return fmt.Errorf("all fetched items failed during sync (%d/%d)", result.Failed, result.Total)
	}
	return fmt.Errorf("all fetched items failed during sync (%d/%d): %s", result.Failed, result.Total, detail)
}

// ValidateCredentials tests connectivity using raw credentials without persisting anything.
func (s *DataSourceService) ValidateCredentials(ctx context.Context, connectorType string, credentials map[string]interface{}) error {
	connector, err := s.connectorRegistry.Get(connectorType)
	if err != nil {
		return err
	}
	config := &types.DataSourceConfig{
		Type:        connectorType,
		Credentials: credentials,
	}
	return datasource.ValidateCredentials(ctx, connector, config)
}

// ValidateLocalFolderSettings validates a candidate settings map without
// touching any saved row. The editor uses it while editing: after a directory
// is renamed, a saved-row /validate would still read the old root and fail,
// blocking /migrate-root before it could adopt the new path.
func (s *DataSourceService) ValidateLocalFolderSettings(
	ctx context.Context, settings map[string]interface{},
) error {
	connector, err := s.connectorRegistry.Get(types.ConnectorTypeLocalFolder)
	if err != nil {
		return err
	}
	config := &types.DataSourceConfig{
		Type:     types.ConnectorTypeLocalFolder,
		Settings: settings,
	}
	return connector.Validate(ctx, config)
}

// ListLocalFolderResourcesPreview lists the folders selectable under a candidate
// local-folder root, built from the settings currently in the editor form.
//
// Step 2 of the editor lists the tree the user will pick from. Listing through
// the saved row makes an edited root unusable: the row still carries the old
// path, so after the directory is renamed the listing answers "Could not list
// resources" and the editor never reaches /migrate-root. Reading the form's
// settings instead keeps Step 2 consistent with the path the user just tested.
func (s *DataSourceService) ListLocalFolderResourcesPreview(
	ctx context.Context, settings map[string]interface{}, parentID string,
) ([]types.Resource, error) {
	connector, err := s.connectorRegistry.Get(types.ConnectorTypeLocalFolder)
	if err != nil {
		return nil, err
	}
	config := &types.DataSourceConfig{
		Type:     types.ConnectorTypeLocalFolder,
		Settings: settings,
	}
	// Validate first so a missing or unmounted root answers with the same
	// message the "Test connection" button shows, instead of an empty tree.
	if err := connector.Validate(ctx, config); err != nil {
		return nil, err
	}
	return connector.ListResources(ctx, config, parentID)
}

// Helper functions

func (s *DataSourceService) validateDataSourceConfig(ctx context.Context, ds *types.DataSource, draft bool) error {
	connector, err := s.connectorRegistry.Get(ds.Type)
	if err != nil {
		return err
	}

	config, err := ds.ParseConfig()
	if err != nil {
		return datasource.ErrInvalidConfig
	}

	if draft && config != nil && len(config.ResourceIDs) == 0 {
		return datasource.ValidateCredentials(ctx, connector, config)
	}
	return connector.Validate(ctx, config)
}

// ingestItem writes a single FetchedItem into the knowledge base.
// Existing datasource items are replaced atomically at the knowledge-row boundary.
//
// Routing logic:
//   - Has Content bytes → CreateKnowledgeFromFile (走完整的文档解析 pipeline)
//   - Has URL only      → CreateKnowledgeFromURL  (让 WeKnora 下载并解析)
//
// Returns (isUpdate, error) — isUpdate is true when an existing item was replaced.
func (s *DataSourceService) ingestItem(ctx context.Context, ds *types.DataSource, item *types.FetchedItem, tagIDs []string) (bool, error) {
	// Reject unsupported source files before replacing an existing document.
	// Do not classify generic BadRequest errors: missing storage configuration
	// also uses that type and must remain retryable.
	if len(item.Content) > 0 && (IsVideoType(getFileType(item.FileName)) || !isValidFileType(item.FileName)) {
		return false, ErrInvalidFileType
	}
	if len(item.Content) == 0 && item.URL != "" && isFileURL(item.URL, item.FileName, "") {
		fileName := item.FileName
		if fileName == "" {
			fileName = extractFileNameFromURL(item.URL)
		}
		if IsVideoType(getFileType(fileName)) || !isValidFileType(fileName) {
			return false, ErrInvalidFileType
		}
	}
	// Channel decides the knowledge "source" label shown in the UI. Prefer the
	// connector-supplied metadata["channel"] (e.g. Feishu Drive sets it to
	// "feishu" so Drive docs share the wiki's "飞书" label instead of showing
	// "unknown" for the raw ds.Type "feishu_drive"). Fall back to ds.Type so
	// connectors that don't set metadata.channel still get a meaningful label.
	channel := ds.Type // e.g. "feishu", "notion"
	if item.Metadata != nil {
		if mc, ok := item.Metadata["channel"]; ok && mc != "" {
			channel = mc
		}
	}

	metadata := map[string]string{
		"external_id":        item.ExternalID,
		"source_resource_id": item.SourceResourceID,
		"datasource_id":      ds.ID,
	}
	// [local-folder] 二开：记下登记时的根目录，供"解绑后重新绑定同一目录"认领遗留文档。
	// 同时登记内容指纹：它让"移动 + 改名"在旧文件名对不上时仍能证明是同一份文件。
	if item.LocalPath != "" {
		if root := localFolderRootPath(ds); root != "" {
			metadata[types.MetaKeyLocalFolderRoot] = root
			if fp, fpErr := localFolderContentFingerprint(root, item.LocalPath); fpErr == nil && fp != "" {
				metadata[types.MetaKeyLocalFolderContentFP] = fp
			}
		}
	}
	// The source system's own last-modified time, when the connector supplied
	// one. The knowledge row's UpdatedAt moves on every re-parse, so this is
	// the only record of how old the document itself is.
	if !item.UpdatedAt.IsZero() {
		metadata["source_updated_at"] = item.UpdatedAt.UTC().Format(time.RFC3339)
	}
	if !item.CreatedAt.IsZero() {
		metadata["source_created_at"] = item.CreatedAt.UTC().Format(time.RFC3339)
	}
	for k, v := range item.Metadata {
		metadata[k] = v
	}
	// Keep durable source links when downloaded content is ingested as a file.
	// Credentials and temporary download grants must not become citation links.
	for _, key := range []string{"source_url", "sourceUrl"} {
		if sourceURL := types.ValidSourceURL(metadata[key]); sourceURL != "" {
			metadata[key] = sourceURL
		} else {
			delete(metadata, key)
		}
	}
	if sourceURL := types.ValidSourceURL(item.URL); sourceURL != "" {
		metadata["source_url"] = sourceURL
	}

	// Existing items are replaced through a short DB transaction. Validation and
	// file storage must succeed before the previous row or resources are retired.
	isUpdate := false
	if item.ExternalID != "" {
		repo := s.knowledgeService.GetRepository()
		existing, err := repo.FindByDataSourceExternalID(ctx, ds.TenantID, ds.KnowledgeBaseID, ds.ID, item.ExternalID)
		if err != nil {
			return false, fmt.Errorf("check existing datasource knowledge: %w", err)
		}
		if existing != nil {
			// Conflict strategy "skip" (跳过已存在): the item already exists in
			// the KB, so leave it untouched and report the conflict as a skip
			// via the shared DuplicateKnowledgeError path (Tencent/WeKnora#4640 —
			// this strategy was silently ignored and the item was overwritten).
			if ds.ConflictStrategy == types.ConflictStrategySkip {
				logger.Infof(
					ctx,
					"item %q (external_id=%s) already exists as knowledge %s, conflict strategy skip → skipping",
					item.Title, item.ExternalID, existing.ID,
				)
				return false, &types.DuplicateKnowledgeError{
					Message: fmt.Sprintf(
						"knowledge already exists for external_id %s (conflict strategy: skip)",
						item.ExternalID,
					),
					Knowledge: existing,
				}
			}
			// [local-folder] 二开：引用式文档的"更新/恢复"没有可复制的字节，
			// 不能走 ReplaceKnowledgeFromDataSource（它要求 item 带 Content/URL），
			// 改为刷新元数据后让原文件重新解析一遍。
			if item.LocalPath != "" {
				return s.applyLocalFolderUpdate(ctx, ds, existing, item, metadata)
			}
			_, err := s.knowledgeService.ReplaceKnowledgeFromDataSource(
				ctx, existing.ID, item, metadata, tagIDs, channel)
			var dupErr *types.DuplicateKnowledgeError
			if err == nil || (errors.As(err, &dupErr) && dupIsSameNode(dupErr, item)) {
				s.sweepStaleSubtree(ctx, ds, item)
			}
			return err == nil, err
		}
	}

	// [local-folder] 二开新增分支：本地目录文件不读进内存、不复制入库，只登记只读引用。
	// 该分支仅当连接器设置了 LocalPath 时进入，官方 19 个连接器都不会设置，故对原行为零影响。
	//
	// Case 0: the bytes stay on the user's disk (local_folder). Register a
	// read-only reference instead of copying the file into storage, so the
	// document tracks the original file in place (same name, same location).
	if item.LocalPath != "" {
		// C22：全新知识库首次绑定目录时没有墓碑/旧代文档/解绑遗留，
		// 整轮跳过这三类逐文件查库；存量同步仍保留完整承接能力。
		if s.localFolderNeedsClaim(ctx, ds) {
			// [local-folder] 二开：用户此前从界面移除过这份文件（软删行留了墓碑），
			// 内容没变就不再登记回来；内容变了则丢墓碑按新文件重建。
			if skipped, skipErr := s.skipUserRemovedLocalFolderDoc(ctx, ds, item); skipErr != nil {
				return false, skipErr
			} else if skipped {
				return false, nil
			}
			// [local-folder] 二开：先尝试"认领"被解绑数据源留下的同路径文档行。
			// 解绑默认保留索引，重新绑定同一目录时若直接登记会再插一份，列表与统计翻倍，
			// 旧行还会因为指向已删数据源而打不开。认领把旧行改指向新数据源，按更新处理。
			if adopted, adoptErr := s.adoptLocalFolderFile(ctx, ds, item, metadata); adoptErr != nil {
				return false, adoptErr
			} else if adopted {
				s.sweepStaleSubtree(ctx, ds, item)
				return true, nil
			}
			// [local-folder] 二开：同一目录内改名的文件按"更新"处理，而不是旧行失效 + 新行。
			if renamed, renameErr := s.adoptLocalFolderRename(ctx, ds, item, metadata); renameErr != nil {
				return false, renameErr
			} else if renamed {
				return true, nil
			}
		}
		ref := types.ExternalFileRef{
			DataSourceID: ds.ID,
			RelPath:      item.LocalPath,
			FileName:     item.FileName,
			Size:         item.LocalSize,
			ModTime:      item.LocalModTime,
		}
		if idx := strings.LastIndex(item.LocalPath, "/"); idx > 0 {
			ref.FolderPath = item.LocalPath[:idx]
		}
		_, err := s.knowledgeService.RegisterExternalFile(
			ctx, ds.KnowledgeBaseID, ref, metadata, tagIDs, channel)
		if err != nil {
			// A file that is already registered under this data source is not an
			// error: the sync reports it as unchanged instead of failing the round.
			var dupErr *types.DuplicateKnowledgeError
			if errors.As(err, &dupErr) {
				// [local-folder] 二开：文件回到原路径时，把当初因"源文件消失"停用的文档
				// 自动恢复；用户手动停用的文档没有该标记，不会被动打开。
				if dupErr.Knowledge != nil {
					if reviveErr := s.setLocalFolderSourceMissing(ctx, dupErr.Knowledge, false); reviveErr != nil {
						logger.Warnf(ctx, "failed to revive local file %s: %v", item.LocalPath, reviveErr)
					}
				}
				return false, nil
			}
			return false, err
		}
		return false, nil
	}

	// Case 1: content already fetched → build a FileHeader from bytes and call CreateKnowledgeFromFile
	if len(item.Content) > 0 {
		// Images ride inline as base64 data URIs; ProcessDocument's image
		// resolver stores them on the file service and swaps in persistent
		// provider:// URLs before chunking.
		fh, err := bytesToFileHeader(item.Content, item.FileName)
		if err != nil {
			return isUpdate, fmt.Errorf("build file header: %w", err)
		}
		if _, err := s.knowledgeService.CreateKnowledgeFromFile(
			ctx,
			ds.KnowledgeBaseID,
			fh,
			metadata,
			nil,           // use KB default for multimodal
			item.FileName, // customFileName — must include extension for file-type validation
			tagIDs,        // auto-tag from data source
			channel,
			nil,
		); err != nil {
			var dupErr *types.DuplicateKnowledgeError
			if errors.As(err, &dupErr) && dupIsSameNode(dupErr, item) {
				// Identical content is already present in the KB under THIS node's
				// own external_id, so the parent effectively exists — reconcile the
				// subtree so children removed from the doc do not linger.
				s.sweepStaleSubtree(ctx, ds, item)
			}
			return isUpdate, err
		}
		s.sweepStaleSubtree(ctx, ds, item)
		return isUpdate, nil
	}

	// Case 2: only a remote URL — let WeKnora handle downloading and parsing
	if item.URL != "" {
		created, err := s.knowledgeService.CreateKnowledgeFromURL(
			ctx,
			ds.KnowledgeBaseID,
			item.URL,
			item.FileName,
			"",  // auto-detect file type
			nil, // use KB default for multimodal
			item.Title,
			tagIDs, // auto-tag from data source
			channel,
			nil,
		)
		if err != nil {
			var dupErr *types.DuplicateKnowledgeError
			if errors.As(err, &dupErr) && dupIsSameNode(dupErr, item) {
				// Identical content is already present in the KB under THIS node's
				// own external_id, so the parent effectively exists — reconcile the
				// subtree so children removed from the doc do not linger.
				s.sweepStaleSubtree(ctx, ds, item)
			}
			return isUpdate, err
		}
		// URL-created knowledge has no metadata, so a later deletion could
		// never find it. Attach the datasource keys on fresh creation only;
		// the duplicate path reuses an existing row that must not be re-tagged.
		if created != nil {
			metadataBytes, mErr := json.Marshal(metadata)
			if mErr != nil {
				return isUpdate, fmt.Errorf("marshal datasource metadata: %w", mErr)
			}
			created.Metadata = types.JSON(metadataBytes)
			// Only the metadata column: the processing task is already
			// queued, and a full-row save of this snapshot could put
			// parse_status back to "pending" under a worker that has moved
			// it on, which then skips post-process and strands the row.
			if uErr := s.knowledgeService.GetRepository().UpdateKnowledgeColumn(
				ctx, created.ID, "metadata", created.Metadata,
			); uErr != nil {
				return isUpdate, fmt.Errorf("attach datasource metadata: %w", uErr)
			}
		}
		s.sweepStaleSubtree(ctx, ds, item)
		return isUpdate, nil
	}

	return isUpdate, fmt.Errorf("item has neither content nor URL")
}

// dupIsSameNode reports whether a duplicate-content error means the parent still
// exists in the KB *under this item's own external_id* — i.e. a content-dedup hit
// against this same node, so reconciling its subtree is safe. File deduplication
// keys on file_hash plus file_type (CheckKnowledgeExists), so an updated node whose rebuilt body
// happens to hash-collide with a DIFFERENT knowledge item (another node, or a
// manually-uploaded file with no external_id) would otherwise sweep this node's
// children even though its own parent row was just deleted for the update and
// never recreated — deleting those children with no parent to replace them. In
// that case the matched row's external_id differs (or is absent), so we skip the
// sweep and leave the children intact.
func dupIsSameNode(dupErr *types.DuplicateKnowledgeError, item *types.FetchedItem) bool {
	return dupErr != nil && dupErr.Knowledge != nil &&
		dupErr.Knowledge.GetMetadata()["external_id"] == item.ExternalID
}

// sweepStaleSubtree deletes STALE sub-items of item — knowledge whose external_id
// is prefixed with "<item.ExternalID>#" (e.g. attachment children of a docx node)
// that is NOT listed in item.SubtreeKeep, i.e. no longer present in the source.
//
// It runs only AFTER the parent item exists in the KB (freshly (re)created, or
// confirmed present via a duplicate-hash error), so a genuinely failed parent
// write never destroys existing children. Children still present in the source
// are preserved via SubtreeKeep even when they could not be re-ingested this
// cycle (e.g. a transient attachment download failure), so a still-present
// attachment never loses its previously-synced good copy. The "<id>#" prefix
// never matches the parent's own "<id>" external_id, so the parent is never
// self-swept.
func (s *DataSourceService) sweepStaleSubtree(ctx context.Context, ds *types.DataSource, item *types.FetchedItem) {
	if !item.ReplacesSubtree || item.ExternalID == "" {
		return
	}
	repo := s.knowledgeService.GetRepository()
	children, err := repo.FindByMetadataKeyPrefix(ctx, ds.TenantID, ds.KnowledgeBaseID, "external_id", types.SubtreeChildPrefix(item.ExternalID))
	if err != nil {
		logger.Warnf(ctx, "failed to list subtree of external_id=%s: %v", item.ExternalID, err)
		return
	}
	if len(children) == 0 {
		return
	}
	ids := make([]string, 0, len(children))
	for _, child := range children {
		// Scope to this data source so identical external_id prefixes from
		// another connector in the same KB cannot be swept.
		if child.GetMetadata()["datasource_id"] != ds.ID {
			continue
		}
		// A child still present in the source is preserved even if it could not be
		// re-ingested this sync; only children that vanished from the source are
		// stale and swept. Every child here was selected by the external_id-prefix
		// query, so its external_id is guaranteed present and readable (a malformed
		// row could not have matched the SQL predicate), and GetMetadata resolves
		// it identically to the keep-set entries the connector built. SubtreeKeep
		// holds one entry per still-present sub-item of this node (a small set), so
		// a linear scan is cheaper than materializing a lookup map.
		if slices.Contains(item.SubtreeKeep, child.GetMetadata()["external_id"]) {
			continue
		}
		ids = append(ids, child.ID)
	}
	if len(ids) == 0 {
		return
	}
	// Batch the deletion so a node whose attachment set shrank from N pays one
	// round of the delete fan-out rather than N sequential ones.
	if derr := s.knowledgeService.DeleteKnowledgeList(ctx, ids); derr != nil {
		logger.Warnf(ctx, "failed to delete %d stale sub-item(s) of external_id=%s: %v",
			len(ids), item.ExternalID, derr)
	} else if herr := repo.HardDeleteKnowledgeList(ctx, ds.TenantID, ids); herr != nil {
		logger.Warnf(ctx, "failed to hard-delete %d stale sub-item(s) of external_id=%s: %v",
			len(ids), item.ExternalID, herr)
	}
}

// bytesToFileHeader wraps a []byte into a *multipart.FileHeader so it can be
// consumed by KnowledgeService.CreateKnowledgeFromFile.
func bytesToFileHeader(data []byte, filename string) (*multipart.FileHeader, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return nil, fmt.Errorf("create multipart part: %w", err)
	}

	if _, err := part.Write(data); err != nil {
		return nil, fmt.Errorf("write data to part: %w", err)
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close multipart writer: %w", err)
	}

	// Parse the multipart data to get a FileHeader
	reader := multipart.NewReader(&buf, writer.Boundary())
	form, err := reader.ReadForm(int64(len(data)) + 1024)
	if err != nil {
		return nil, fmt.Errorf("read multipart form: %w", err)
	}

	files := form.File["file"]
	if len(files) == 0 {
		return nil, fmt.Errorf("no file in multipart form")
	}

	return files[0], nil
}

func timePtr(t time.Time) *time.Time {
	utc := t.UTC()
	return &utc
}

// markDataSourceSyncError centralises the failure state used by every sync
// exit path. Keeping the status as error preserves the UI signal, while the
// persisted retry deadline lets the scheduler retry automatically instead of
// requiring a human to press "sync now".
func markDataSourceSyncError(ds *types.DataSource, wasPaused bool, message string) {
	if ds == nil {
		return
	}
	ds.ErrorMessage = message
	if wasPaused {
		return
	}
	ds.Status = types.DataSourceStatusError
	ds.ErrorRetryCount++
	ds.ErrorRetryAt = timePtr(time.Now().UTC().Add(datasource.ErrorRetryDelay(ds.ErrorRetryCount)))
}
