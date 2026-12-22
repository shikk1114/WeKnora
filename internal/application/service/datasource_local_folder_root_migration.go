package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource/connector/localfolder"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

// MigrateLocalFolderRoot 在“整目录改名/搬家”后把同一个数据源指向新根目录。
//
// 语义：已登记文档按 external_id（相对路径）在新根下逐一 stat——
//   - 文件还在：改 metadata 里的根目录，清掉 missing/excluded，恢复启用，不重新解析、
//     不重新嵌入；
//   - 文件不在：按“源文件缺失”进入保留期，不立即硬删；
//   - 游标清空：下一轮从新根重建基线，避免旧根的文件清单被当成新根的缺失。
func (s *DataSourceService) MigrateLocalFolderRoot(
	ctx context.Context, dsID string, settings map[string]interface{},
) (adopted, missing int, err error) {
	ds, err := s.GetDataSource(ctx, dsID)
	if err != nil {
		return 0, 0, err
	}
	if ds.Type != types.ConnectorTypeLocalFolder {
		return 0, 0, fmt.Errorf("data source %s is not a local folder source", dsID)
	}
	if running, runErr := s.syncLogRepo.HasRunningSync(ctx, dsID); runErr != nil {
		return 0, 0, fmt.Errorf("check running sync: %w", runErr)
	} else if running {
		return 0, 0, fmt.Errorf("同步正在运行，请结束后再迁移根目录")
	}
	cfg, err := ds.ParseConfig()
	if err != nil || cfg == nil {
		return 0, 0, fmt.Errorf("读取数据源配置失败: %w", err)
	}
	newSettings := map[string]interface{}{}
	for k, v := range cfg.Settings {
		newSettings[k] = v
	}
	for k, v := range settings {
		newSettings[k] = v
	}
	root, _ := newSettings["root_path"].(string)
	root = strings.TrimSpace(root)
	if root == "" {
		return 0, 0, fmt.Errorf("新根目录不能为空")
	}
	if err := localfolder.NewConnector().Validate(ctx, &types.DataSourceConfig{Settings: newSettings}); err != nil {
		return 0, 0, err
	}
	ctx = context.WithValue(ctx, types.TenantIDContextKey, ds.TenantID)
	docs, err := s.knowledgeService.ListKnowledgeByKnowledgeBaseID(ctx, ds.KnowledgeBaseID)
	if err != nil {
		return 0, 0, fmt.Errorf("list knowledge for root migration: %w", err)
	}
	for _, doc := range docs {
		if doc == nil || len(doc.Metadata) == 0 {
			continue
		}
		meta := map[string]interface{}{}
		if json.Unmarshal(doc.Metadata, &meta) != nil {
			continue
		}
		if fmt.Sprintf("%v", meta["datasource_id"]) != ds.ID {
			continue
		}
		rel, _ := meta["external_id"].(string)
		if rel == "" {
			continue
		}
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if _, statErr := os.Stat(abs); statErr == nil {
			meta[types.MetaKeyLocalFolderRoot] = root
			delete(meta, types.MetaKeyLocalFolderSourceMissing)
			delete(meta, MetaKeyLocalFolderMissingSince)
			delete(meta, types.MetaKeyLocalFolderExcluded)
			delete(meta, "local_folder_excluded_reason")
			raw, marshalErr := json.Marshal(meta)
			if marshalErr != nil {
				continue
			}
			if updateErr := s.knowledgeService.GetRepository().UpdateKnowledgeColumns(ctx, doc.ID, map[string]interface{}{
				"metadata":      types.JSON(raw),
				"enable_status": "enabled",
				"updated_at":    time.Now(),
			}); updateErr != nil {
				logger.Warnf(ctx, "root migration: update doc %s failed: %v", doc.ID, updateErr)
				continue
			}
			adopted++
			continue
		}
		if setErr := s.setLocalFolderSourceMissing(ctx, doc, true); setErr != nil {
			logger.Warnf(ctx, "root migration: mark doc %s missing failed: %v", doc.ID, setErr)
			continue
		}
		missing++
	}
	newCfg := &types.DataSourceConfig{Settings: newSettings, ResourceIDs: cfg.ResourceIDs}
	blob, err := newCfg.ToJSON()
	if err != nil {
		return adopted, missing, err
	}
	ds.Config = blob
	ds.LastSyncCursor = nil
	ds.LastSyncResult = nil
	ds.ErrorMessage = ""
	ds.Status = types.DataSourceStatusActive
	if err := s.dsRepo.Update(ctx, ds); err != nil {
		return adopted, missing, fmt.Errorf("save migrated root: %w", err)
	}
	// Update 会跳过 nil 字段，断点必须用 map 更新显式写成 NULL，否则旧 scope
	// 会让下一轮同步报“绑定的目录已变更”。
	if err := s.dsRepo.UpdateSyncState(ctx, ds); err != nil {
		return adopted, missing, fmt.Errorf("clear migrated cursor: %w", err)
	}

	logger.Infof(ctx,
		"[local-folder] root migrated: ds=%s adopted=%d missing=%d new_root=%s",
		ds.ID, adopted, missing, root)
	return adopted, missing, nil
}
