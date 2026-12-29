package service

import (
	"context"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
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
// 指纹重新产出一次。窗口的递增策略在 datasource 包里（DT-7），见
// internal/datasource/localfolder_replay.go。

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
	now := time.Now().UTC()
	paths := make([]string, 0, 4)
	for _, k := range rows {
		if k == nil {
			continue
		}
		metadata := k.GetMetadata()
		if k.ParseStatus != types.ParseStatusFailed {
			// 惰性清零：只有带标记的行才写库，正常文档零开销。
			s.clearLocalFolderReplayMarks(ctx, k, metadata)
			continue
		}
		// FG-5：同一知识库可能挂多个本地目录数据源，只重投属于本数据源的失败件，
		// 否则 A 源同步会拿 B 源的坏文件反复重解析，退避计数也会记到错的源上。
		if !datasource.LocalKnowledgeOwnedBy(ds.ID, k.Channel, metadata) {
			continue
		}
		rel := strings.TrimSpace(metadata["local_path"])
		if rel == "" {
			continue
		}
		if !datasource.LocalReplayDue(k, metadata, now) {
			continue
		}
		paths = append(paths, rel)
		s.recordLocalFolderReplay(ctx, k, metadata, now)
	}
	return paths
}

// recordLocalFolderReplay 在"决定重投"时把计数加一并记下时间，供下一轮算窗口。
// 写失败只影响退避精度（退化成老的固定窗口），不影响本轮重投，所以只告警。
func (s *DataSourceService) recordLocalFolderReplay(
	ctx context.Context, k *types.Knowledge, metadata map[string]string, now time.Time,
) {
	repo := s.knowledgeService.GetRepository()
	if repo == nil {
		return
	}
	next := datasource.LocalReplayCount(metadata) + 1
	updated, err := datasource.LocalMetadataWithReplayMarks(k, next, now, false)
	if err != nil {
		logger.Warnf(ctx, "[local-folder] build replay marks for %s: %v", k.ID, err)
		return
	}
	if err := repo.UpdateKnowledgeColumn(ctx, k.ID, "metadata", updated); err != nil {
		logger.Warnf(ctx, "[local-folder] record replay attempt for %s: %v", k.ID, err)
		return
	}
	logger.Infof(ctx, "[local-folder] replay #%d scheduled for %s, next window %s",
		next, k.FileName, datasource.LocalReplayWindow(next))
}

// clearLocalFolderReplayMarks 在解析成功（或状态不再是 failed）后清掉退避标记。
// 只对确实带标记的行写库：正常文档每轮都会被走到这里，不能给它加一次 UPDATE。
func (s *DataSourceService) clearLocalFolderReplayMarks(
	ctx context.Context, k *types.Knowledge, metadata map[string]string,
) {
	if k == nil || s.knowledgeService == nil {
		return
	}
	_, hasCount := metadata[datasource.LocalReplayCountKey]
	_, hasTime := metadata[datasource.LocalLastReplayKey]
	if !hasCount && !hasTime {
		return
	}
	repo := s.knowledgeService.GetRepository()
	if repo == nil {
		return
	}
	updated, err := datasource.LocalMetadataWithReplayMarks(k, 0, time.Time{}, true)
	if err != nil {
		logger.Warnf(ctx, "[local-folder] strip replay marks for %s: %v", k.ID, err)
		return
	}
	if err := repo.UpdateKnowledgeColumn(ctx, k.ID, "metadata", updated); err != nil {
		logger.Warnf(ctx, "[local-folder] strip replay marks for %s: %v", k.ID, err)
		return
	}
	logger.Infof(ctx, "[local-folder] cleared replay backoff for %s after successful parse", k.FileName)
}

// [local-folder] 二开：前置模型补齐后的定向重放（DT-5）。
//
// 症状：图片缺 VLM、音频缺 ASR 时，导入会被判定为"前置条件缺失"；官方把它当作
// 重放也不会成功的永久拒绝，于是推进游标指纹、永不回头。用户后来配好模型，
// 普通同步全部走 unchanged，界面上"立即同步"毫无反应，只能对整个知识库执行
// 强制重建——补几张图却要重解析、重切分、重嵌全库，成本与文档总量成正比。
//
// 做法：不在 service 侧扫库、也不改全库重建口径，只把"哪些扩展名的前置模型
// 已就绪"告诉连接器；由连接器依据自己游标里的待重放标记决定是否重投。
// 好处是三方面都收敛：只重投被拒过且模型已就绪的条目、幂等（成功即清标记）、
// 用户显式删除的文档不会被重新导入（待重放标记只在被拒那一刻写入）。

// localFolderPrerequisiteReadyExts 返回当前知识库已就绪的前置模型所覆盖的扩展名。
//
// 只返回"官方可导入扩展名"与类型判定函数的交集：例如 IsImageType 含 svg，
// 但 svg 不在可导入集合内，交回去也没用，反而让日志里出现永远重放不了的条目。
// 返回空表示两个模型都没配，连接器会保持待重放状态、不发注定被拒的请求。
func (s *DataSourceService) localFolderPrerequisiteReadyExts(
	ctx context.Context, ds *types.DataSource,
) []string {
	if ds == nil || ds.Type != types.ConnectorTypeLocalFolder || s.kbService == nil {
		return nil
	}
	kb, err := s.kbService.GetKnowledgeBaseByID(ctx, ds.KnowledgeBaseID)
	if err != nil || kb == nil {
		return nil
	}
	imageReady := kb.VLMConfig.IsEnabled()
	audioReady := kb.ASRConfig.IsASREnabled()
	if !imageReady && !audioReady {
		return nil
	}
	exts := make([]string, 0, 12)
	for _, ext := range utils.SupportedImportExtensions() {
		switch {
		case imageReady && IsImageType(ext):
			exts = append(exts, ext)
		case audioReady && IsAudioType(ext):
			exts = append(exts, ext)
		}
	}
	return exts
}
