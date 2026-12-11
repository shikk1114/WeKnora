package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

// [local-folder] 二开：用户界面上"仅从知识库移除"留下的墓碑。
//
// 为什么需要：本地目录以磁盘为准，文件还在就会在下一轮同步被重新登记；
// 用户明确移除后如果下一轮又"自己回来"，等于没删。墓碑把这次移除记在软删行上，
// 同步遇到同路径、同大小、同修改时间的文件直接跳过；文件真的变了才按新文件重建。

// skipUserRemovedLocalFolderDoc 判断当前扫描到的文件是否已被用户移除过。
// 返回 (skip, error)：skip=true 表示本轮不同步这份文件。
func (s *DataSourceService) skipUserRemovedLocalFolderDoc(
	ctx context.Context, ds *types.DataSource, item *types.FetchedItem,
) (bool, error) {
	if ds == nil || item == nil || item.LocalPath == "" {
		return false, nil
	}
	archived, err := s.knowledgeService.GetRepository().FindArchivedLocalFolderDoc(
		ctx, ds.TenantID, ds.KnowledgeBaseID, ds.ID, item.LocalPath)
	if err != nil {
		return false, fmt.Errorf("lookup archived local folder document: %w", err)
	}
	if archived == nil {
		return false, nil
	}
	meta := map[string]interface{}{}
	if len(archived.Metadata) > 0 {
		_ = json.Unmarshal(archived.Metadata, &meta)
	}
	// 内容没变：尊重用户的移除操作，跳过。
	if sameArchivedContent(meta, item) {
		logger.Infof(ctx, "[local-folder] %s was removed by user, keeping tombstone (knowledge %s)",
			item.LocalPath, archived.ID)
		return true, nil
	}
	// 内容变了：旧墓碑失效，物理删除后按新文件重建，避免同一路径残留两代记录。
	if err := s.knowledgeService.GetRepository().HardDeleteKnowledge(ctx, ds.TenantID, archived.ID); err != nil {
		return false, fmt.Errorf("drop stale tombstone %s: %w", archived.ID, err)
	}
	logger.Infof(ctx, "[local-folder] %s changed after removal, tombstone %s dropped",
		item.LocalPath, archived.ID)
	return false, nil
}

func sameArchivedContent(meta map[string]interface{}, item *types.FetchedItem) bool {
	sizeRaw, ok := meta["local_size"]
	if !ok {
		return false
	}
	size, err := strconv.ParseInt(fmt.Sprintf("%v", sizeRaw), 10, 64)
	if err != nil || size != item.LocalSize {
		return false
	}
	modRaw, ok := meta["local_modified"]
	if !ok {
		return false
	}
	return fmt.Sprintf("%v", modRaw) == strconv.FormatInt(item.LocalModTime.UnixNano(), 10)
}
