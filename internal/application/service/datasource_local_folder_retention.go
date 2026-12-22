package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource/connector/localfolder"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

// [local-folder] 二开：失效保留期与到期清理。
//
// 语义：
//   - 扫描确认源文件不在了 → 打 source_missing 标记，同时记下"从哪一刻开始失效"；
//   - 源文件回到原路径 → 两个标记一起清掉，文档重新启用；
//   - 失效超过保留期 → 到期清理，走知识删除的标准链路（切片/向量/图谱/统计一起清）。
//
// 保留期只统计"确认缺失"的时间。目录离线、扫描整体不可读时同步会整轮跳过删除判定，
// 不会刷新 missing_since，所以离线那几天不会把保留期偷偷跑掉。
const (
	// MetaKeyLocalFolderMissingSince 记录该文档从何时开始失效（RFC3339，UTC）。
	MetaKeyLocalFolderMissingSince = "local_folder_missing_since"

	// SettingLocalFolderMissingRetentionDays 数据源设置项：源文件删除后的处理。
	// 这是本地目录删除语义的唯一事实源：缺省 30；0 表示永久保留（只停用，不自动清理）；
	// -1 表示立即清理（不再保留，不可恢复）。
	SettingLocalFolderMissingRetentionDays = "missing_retention_days"

	// LocalFolderDefaultMissingRetentionDays 未配置时的默认保留天数。
	LocalFolderDefaultMissingRetentionDays = 30

	// LocalFolderImmediatePurge 特殊档位：源文件消失时在下一次同步直接清理。
	// 与上游通用的 sync_deletions 开关区分开，本地目录只用这一个值表达"立即删除"。
	LocalFolderImmediatePurge = -1
)

// localFolderClaimState 在一次同步内惰性判断“是否需要做认领/墓碑/改名查询”。
// 全新知识库首次绑定目录时这三类查询没有历史可命中，逐文件查库纯属浪费（C22）。
type localFolderClaimState struct {
	once   sync.Once
	needed bool
}

type localFolderClaimStateKey struct{}

// withLocalFolderClaimState 给本轮同步挂一个只判断一次的认领状态。
func withLocalFolderClaimState(ctx context.Context, ds *types.DataSource) context.Context {
	if ds == nil || ds.Type != types.ConnectorTypeLocalFolder {
		return ctx
	}
	return context.WithValue(ctx, localFolderClaimStateKey{}, &localFolderClaimState{})
}

// localFolderNeedsClaim 只在首轮真正查询一次：
//   - 游标里已有文件基线 → 说明是存量同步，需要认领/墓碑判断；
//   - 知识库中已有本数据源或任一本目录文档（含解绑遗留）→ 需要；
//   - 全新知识库且无游标 → 三类查询都可以整轮跳过。
func (s *DataSourceService) localFolderNeedsClaim(ctx context.Context, ds *types.DataSource) bool {
	state, _ := ctx.Value(localFolderClaimStateKey{}).(*localFolderClaimState)
	if state == nil {
		return true
	}
	state.once.Do(func() {
		if ds == nil {
			return
		}
		if cursor, err := ds.ParseSyncCursor(); err == nil && cursor != nil {
			state.needed = true
			return
		}
		if s.knowledgeService == nil {
			state.needed = true
			return
		}
		docs, err := s.knowledgeService.ListKnowledgeByKnowledgeBaseID(ctx, ds.KnowledgeBaseID)
		if err != nil {
			// 判断失败按“需要”处理，宁可多查也不能漏认领导致重复登记。
			state.needed = true
			return
		}
		for _, doc := range docs {
			if doc == nil || len(doc.Metadata) == 0 {
				continue
			}
			meta := map[string]interface{}{}
			if json.Unmarshal(doc.Metadata, &meta) != nil {
				continue
			}
			channel, _ := meta["channel"].(string)
			if channel == types.ChannelLocalFolder {
				state.needed = true
				return
			}
		}
	})
	return state.needed
}

// localFolderRetentionDays 归一化源文件删除后的处理：
// 允许的档位是 -1(立即清理)、0(永久)、7、30、90；其它值按最接近的档位夹紧，
// 避免前端传任意数字后出现意外的大范围清理。
func localFolderRetentionDays(ds *types.DataSource) int {
	if ds == nil {
		return LocalFolderDefaultMissingRetentionDays
	}
	cfg, err := ds.ParseConfig()
	if err != nil || cfg == nil || cfg.Settings == nil {
		return LocalFolderDefaultMissingRetentionDays
	}
	raw, ok := cfg.Settings[SettingLocalFolderMissingRetentionDays]
	if !ok || raw == nil {
		return LocalFolderDefaultMissingRetentionDays
	}
	v := LocalFolderDefaultMissingRetentionDays
	switch n := raw.(type) {
	case float64:
		v = int(n)
	case int:
		v = n
	case int64:
		v = int(n)
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			v = parsed
		}
	}
	switch {
	case v < 0:
		return LocalFolderImmediatePurge
	case v == 0:
		return 0
	case v <= 7:
		return 7
	case v <= 30:
		return 30
	default:
		return 90
	}
}

// normalizeLocalFolderDeletionPolicy 统一本地目录的删除语义：
// 保留期字段是唯一事实源，sync_deletions 对本地目录强制关闭，防止旧配置或直接
// 调 API 绕过保留期与墓碑、在同步里成批硬删。
// 兼容旧行为：原来勾了 sync_deletions 且没写保留期的源，按"立即清理"迁移，
// 避免升级后静默变成 30 天保留；已写保留期的按保留期执行（更保守，不会误删）。
func normalizeLocalFolderDeletionPolicy(ds *types.DataSource, connectorType string) {
	if ds == nil || connectorType != types.ConnectorTypeLocalFolder {
		return
	}
	cfg, err := ds.ParseConfig()
	if err != nil || cfg == nil {
		ds.SyncDeletions = false
		return
	}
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
	if blob, err := cfg.ToJSON(); err == nil {
		ds.Config = blob
	}
}

// missingSinceOf 从 metadata 里取失效起点；兼容早期没有该字段的历史行。
func missingSinceOf(meta map[string]interface{}) (time.Time, bool) {
	raw, ok := meta[MetaKeyLocalFolderMissingSince]
	if !ok {
		return time.Time{}, false
	}
	s, ok := raw.(string)
	if !ok || s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	// 兼容毫秒时间戳形式。
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.UnixMilli(ms).UTC(), true
	}
	return time.Time{}, false
}

// GetLocalFolderStatus 统计并可选返回该数据源下失效/已排除文档。
// limit<=0 时只返回计数；limit>0 时按“失效在前、已排除在后”返回前 limit 条。
func (s *DataSourceService) GetLocalFolderStatus(
	ctx context.Context, dsID string, limit int,
) (*types.LocalFolderStatus, error) {
	ds, err := s.GetDataSource(ctx, dsID)
	if err != nil {
		return nil, err
	}
	if ds.Type != types.ConnectorTypeLocalFolder {
		return nil, fmt.Errorf("data source %s is not a local folder source", dsID)
	}
	ctx = context.WithValue(ctx, types.TenantIDContextKey, ds.TenantID)
	docs, err := s.knowledgeService.ListKnowledgeByKnowledgeBaseID(ctx, ds.KnowledgeBaseID)
	if err != nil {
		return nil, fmt.Errorf("list knowledge for local folder status: %w", err)
	}
	days := localFolderRetentionDays(ds)
	cutoff := time.Now().UTC()
	if days > 0 {
		cutoff = cutoff.Add(-time.Duration(days) * 24 * time.Hour)
	}
	status := &types.LocalFolderStatus{RetentionDays: days}
	var nextExpiry time.Time
	missingDocs := make([]types.LocalFolderDocument, 0)
	excludedDocs := make([]types.LocalFolderDocument, 0)
	for _, doc := range docs {
		if doc == nil || len(doc.Metadata) == 0 {
			continue
		}
		meta := map[string]interface{}{}
		if err := json.Unmarshal(doc.Metadata, &meta); err != nil {
			continue
		}
		if fmt.Sprintf("%v", meta["datasource_id"]) != ds.ID {
			continue
		}
		row := types.LocalFolderDocument{
			ID: doc.ID, Title: doc.Title,
		}
		if v, ok := meta["external_id"].(string); ok {
			row.ExternalID = v
		}
		if p, ok := meta["local_path"].(string); ok {
			row.LocalPath = p
		}
		if meta[types.MetaKeyLocalFolderSourceMissing] != nil {
			status.Missing++
			row.State = "missing"
			if since, ok := missingSinceOf(meta); ok {
				row.MissingSince = since.Format(time.RFC3339)
				row.Expired = days != 0 && since.Before(cutoff)
				if !row.Expired && days > 0 {
					expiresAt := since.Add(time.Duration(days) * 24 * time.Hour)
					if nextExpiry.IsZero() || expiresAt.Before(nextExpiry) {
						nextExpiry = expiresAt
					}
				}
			}
			if row.Expired {
				status.Expired++
			}
			missingDocs = append(missingDocs, row)
			continue
		}
		if meta[types.MetaKeyLocalFolderExcluded] != nil {
			status.Excluded++
			row.State = "excluded"
			if r, ok := meta["local_folder_excluded_reason"].(string); ok {
				row.ExcludedReason = r
			}
			excludedDocs = append(excludedDocs, row)
		}
	}
	status.Total = status.Missing + status.Excluded
	if !nextExpiry.IsZero() {
		status.NextExpiryAt = nextExpiry.UTC().Format(time.RFC3339)
	}
	if limit > 0 {
		for _, row := range missingDocs {
			if len(status.Items) >= limit {
				break
			}
			status.Items = append(status.Items, row)
		}
		for _, row := range excludedDocs {
			if len(status.Items) >= limit {
				break
			}
			status.Items = append(status.Items, row)
		}
	}
	return status, nil
}

// PreviewLocalFolderFilterImpact 用“候选 settings”对已登记文档做只读分类：
// 只返回文件仍在磁盘、但会被新规则挡住的条目，不写游标、不动索引。
func (s *DataSourceService) PreviewLocalFolderFilterImpact(
	ctx context.Context, dsID string, settings map[string]interface{},
) (*types.LocalFolderImpact, error) {
	ds, err := s.GetDataSource(ctx, dsID)
	if err != nil {
		return nil, err
	}
	if ds.Type != types.ConnectorTypeLocalFolder {
		return nil, fmt.Errorf("data source %s is not a local folder source", dsID)
	}
	ctx = context.WithValue(ctx, types.TenantIDContextKey, ds.TenantID)
	base := map[string]interface{}{}
	if cfg, err := ds.ParseConfig(); err == nil && cfg != nil {
		for k, v := range cfg.Settings {
			base[k] = v
		}
	}
	for k, v := range settings {
		base[k] = v
	}
	docs, err := s.knowledgeService.ListKnowledgeByKnowledgeBaseID(ctx, ds.KnowledgeBaseID)
	if err != nil {
		return nil, fmt.Errorf("list knowledge for filter impact: %w", err)
	}
	paths := make([]string, 0, len(docs))
	for _, doc := range docs {
		if doc == nil || len(doc.Metadata) == 0 {
			continue
		}
		meta := map[string]interface{}{}
		if err := json.Unmarshal(doc.Metadata, &meta); err != nil {
			continue
		}
		if fmt.Sprintf("%v", meta["datasource_id"]) != ds.ID {
			continue
		}
		if p, ok := meta["external_id"].(string); ok && p != "" {
			paths = append(paths, p)
		}
	}
	impacted, err := localfolder.ExcludedPaths(base, paths)
	if err != nil {
		return nil, err
	}
	out := &types.LocalFolderImpact{Excluded: len(impacted)}
	for i, item := range impacted {
		if i >= 20 {
			break
		}
		out.Items = append(out.Items, types.LocalFolderImpactItem{Path: item.Path, Reason: item.Reason})
	}
	return out, nil
}

// PurgeMissingLocalFolderDocuments 供接口层调用：按数据源 ID 立即清理到期失效文档。
func (s *DataSourceService) PurgeMissingLocalFolderDocuments(
	ctx context.Context, dsID string, dryRun bool,
) (int, error) {
	ds, err := s.GetDataSource(ctx, dsID)
	if err != nil {
		return 0, err
	}
	if ds.Type != types.ConnectorTypeLocalFolder {
		return 0, fmt.Errorf("data source %s is not a local folder source", dsID)
	}
	ctx = context.WithValue(ctx, types.TenantIDContextKey, ds.TenantID)
	return s.purgeExpiredMissingLocalFolderKnowledge(ctx, ds, dryRun)
}

// CountMissingLocalFolderDocuments 统计该数据源当前所有失效文档（不分是否到期），
// 用于切换"立即清理"档位前的风险提示。
func (s *DataSourceService) CountMissingLocalFolderDocuments(
	ctx context.Context, dsID string,
) (int, error) {
	ds, err := s.GetDataSource(ctx, dsID)
	if err != nil {
		return 0, err
	}
	if ds.Type != types.ConnectorTypeLocalFolder {
		return 0, fmt.Errorf("data source %s is not a local folder source", dsID)
	}
	ctx = context.WithValue(ctx, types.TenantIDContextKey, ds.TenantID)
	docs, err := s.knowledgeService.ListKnowledgeByKnowledgeBaseID(ctx, ds.KnowledgeBaseID)
	if err != nil {
		return 0, fmt.Errorf("list knowledge for missing count: %w", err)
	}
	count := 0
	for _, doc := range docs {
		if doc == nil || len(doc.Metadata) == 0 {
			continue
		}
		meta := map[string]interface{}{}
		if err := json.Unmarshal(doc.Metadata, &meta); err != nil {
			continue
		}
		if fmt.Sprintf("%v", meta["datasource_id"]) != ds.ID {
			continue
		}
		if meta[types.MetaKeyLocalFolderSourceMissing] != nil {
			count++
		}
	}
	return count, nil
}

// purgeExpiredMissingLocalFolderKnowledge 清理该数据源下已超过保留期的失效文档。
// 返回真正被清理的文档数。干跑（dryRun）只统计不删除，用于界面预览。
func (s *DataSourceService) purgeExpiredMissingLocalFolderKnowledge(
	ctx context.Context, ds *types.DataSource, dryRun bool,
) (int, error) {
	if ds == nil || ds.ID == "" {
		return 0, nil
	}
	days := localFolderRetentionDays(ds)
	if days == 0 {
		return 0, nil
	}
	docs, err := s.knowledgeService.ListKnowledgeByKnowledgeBaseID(ctx, ds.KnowledgeBaseID)
	if err != nil {
		return 0, fmt.Errorf("list knowledge for retention sweep: %w", err)
	}
	// days == -1 表示"立即清理"档位：没有保留期，凡确认缺失的文档都算到期。
	cutoff := time.Now().UTC()
	if days > 0 {
		cutoff = cutoff.Add(-time.Duration(days) * 24 * time.Hour)
	}
	ids := make([]string, 0, len(docs))
	// 清理是系统内部动作（定时同步或管理员手动触发），没有终端用户的 KB 写权限，
	// 因此按"已准入的持久引用"构造 cleanup 作用域，避免 DeleteKnowledgeList 里
	// 的 requireKBWrite 把系统清理判成无权操作。
	bindings := make(map[string]string, len(docs))
	for _, doc := range docs {
		if doc == nil || len(doc.Metadata) == 0 {
			continue
		}
		meta := map[string]interface{}{}
		if err := json.Unmarshal(doc.Metadata, &meta); err != nil {
			continue
		}
		if fmt.Sprintf("%v", meta["datasource_id"]) != ds.ID {
			continue
		}
		if meta[types.MetaKeyLocalFolderSourceMissing] == nil {
			continue
		}
		since, ok := missingSinceOf(meta)
		if !ok {
			// 历史行没有失效起点：以本次清理时间视为起点，给它一个完整保留期，
			// 避免升级后第一天就把老文档批量删掉。干跑必须纯只读，不能借预览写库。
			if !dryRun {
				_ = s.markMissingSince(ctx, doc, time.Now().UTC())
			}
			continue
		}
		if since.Before(cutoff) {
			ids = append(ids, doc.ID)
			bindings[doc.ID] = ds.KnowledgeBaseID
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if dryRun {
		return len(ids), nil
	}
	logger.Infof(ctx, "[local-folder] retention=%dd purging %d expired missing document(s) of ds=%s",
		days, len(ids), ds.ID)
	if err := s.knowledgeService.DeleteKnowledgeList(
		withKnowledgeCleanup(ctx, ds.TenantID, bindings), ids,
	); err != nil {
		return 0, fmt.Errorf("delete expired missing knowledge: %w", err)
	}
	repo := s.knowledgeService.GetRepository()
	if err := repo.HardDeleteKnowledgeList(ctx, ds.TenantID, ids); err != nil {
		return 0, fmt.Errorf("hard delete expired missing knowledge: %w", err)
	}
	return len(ids), nil
}

// markMissingSince 给没有失效起点的历史行补一个起点（只写 metadata）。
func (s *DataSourceService) markMissingSince(
	ctx context.Context, knowledge *types.Knowledge, at time.Time,
) error {
	meta := map[string]interface{}{}
	if len(knowledge.Metadata) > 0 {
		_ = json.Unmarshal(knowledge.Metadata, &meta)
	}
	meta[MetaKeyLocalFolderMissingSince] = at.Format(time.RFC3339)
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return s.knowledgeService.GetRepository().UpdateKnowledgeColumns(ctx, knowledge.ID, map[string]interface{}{
		"metadata":   types.JSON(raw),
		"updated_at": time.Now(),
	})
}
