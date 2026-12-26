package service

import (
	"context"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

// [local-folder] 二开：后台解析失败回灌（DT-1）。
//
// 症状：文件同步时 docreader 不可用、或解析在后台失败，知识记录停在 failed；
// 而同步游标已经记下该文件的 mtime:size 指纹，只要内容不变就永远不再扫描。
// 用户看到的是一条永远失败的记录，同步日志还显示 success，且永远不会自愈。
//
// 根因不在游标写回时机：localfolder/sync.go 里 Emit 失败本来就不推进指纹。
// 缺口是后台异步解析的结果对连接器不可见——applyFetchedItem 建出 pending 记录
// 就算成功，之后解析失败只改库里的状态，没人回头把路径从 cursor.Files 摘掉。
//
// 做法：每轮同步前把"解析失败且已过等待窗口"的路径注入 ctx，连接器据此忽略
// 指纹重新产出一次。等待窗口与连接器首次失败退避对齐，避免坏文件被硬重试。
const localFolderFailedRetryAfter = 30 * time.Minute

// localFolderFailedRetryPaths 返回本轮需要强制重扫的本地目录相对路径。
// 任何一步查不到都返回 nil：这是自愈增强，不能让主同步因取不到失败清单而失败。
func (s *DataSourceService) localFolderFailedRetryPaths(
	ctx context.Context, ds *types.DataSource,
) []string {
	if ds == nil || ds.Type != types.ConnectorTypeLocalFolder || s.knowledgeService == nil {
		return nil
	}
	repo := s.knowledgeService.GetRepository()
	if repo == nil {
		return nil
	}
	rows, err := repo.ListKnowledgeByKnowledgeBaseID(ctx, ds.TenantID, ds.KnowledgeBaseID)
	if err != nil {
		logger.Warnf(ctx, "[local-folder] list knowledge for failed-parse retry: %v", err)
		return nil
	}
	cutoff := time.Now().UTC().Add(-localFolderFailedRetryAfter)
	paths := make([]string, 0, 4)
	for _, k := range rows {
		if k == nil || k.ParseStatus != types.ParseStatusFailed || k.UpdatedAt.After(cutoff) {
			continue
		}
		if p := strings.TrimSpace(k.GetMetadata()["local_path"]); p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}
