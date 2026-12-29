package service

// [empty-content] 二开 B8 / DT-5-② + FG-4：正文 0 字符不再当作"解析成功"。
//
// 症状：扫描件 PDF（没配 OCR）、空 HTML 壳、只有图片没有文字层的文档，解析
// 结果是 0 字符，但流程照样标 completed 并写入解析指纹。用户看到"解析成功"，
// 检索里却什么也搜不到；等以后配好 OCR 想补数据时，也没有任何依据能挑出
// "到底该重扫哪些"。审计记录（45 号总账 DT-5 扩展矩阵）把它和 FG-4 归为同
// 一件事：先有标记，才谈得上定向重扫。
//
// 本文件只做标记，不动状态：
//   - parse_status 保持原样：改状态会牵动列表筛选、"已解析"口径与检索可见性，
//     属于另一类改动，不该混进这一批；
//   - metadata 写 empty_content / empty_content_at，配合一条 Warn 日志，后续
//     "配了 OCR 或换了引擎 → 定向重扫"能精确圈定对象；
//   - 刻意不做自动重扫：目前分不清"引擎读不到"和"文档真空白"，自动重扫会把
//     真空白文档拖成无限循环，这正是当初把它压到 B8 的原因。
//
// 回退/移交：官方若在解析侧给出空正文判定，删掉本文件、去掉 processChunks 里
// 那一处调用即可；标记只写在 metadata，不新增列、不改表结构，历史数据无需迁移。

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

const (
	// knowledgeEmptyContentMetadataKey 标记该文档解析出的正文为 0 字符。
	knowledgeEmptyContentMetadataKey = "empty_content"
	// knowledgeEmptyContentAtKey 记录打标记的时间，便于判断"哪一次解析是空的"。
	knowledgeEmptyContentAtKey = "empty_content_at"
)

// knowledgeMetadataWithEmptyContent 在原始 metadata 上补空正文标记。
//
// 必须基于 k.Metadata 原始字节重建，不能用 GetMetadata：后者经过
// WithDocumentOverrides 并字符串化，回写会丢字段、改类型（metadata 里有纳秒级
// 时间戳与 process_overrides 对象）。这里按 json.RawMessage 逐字段搬运，未改动
// 的值原样保留，与 datasource.LocalMetadataWithReplayMarks 同一套做法。
func knowledgeMetadataWithEmptyContent(k *types.Knowledge, at time.Time) (types.JSON, error) {
	raw := map[string]json.RawMessage{}
	if k != nil && len(k.Metadata) > 0 {
		if err := json.Unmarshal(k.Metadata, &raw); err != nil {
			return nil, err
		}
		if raw == nil {
			raw = map[string]json.RawMessage{}
		}
	}
	atRaw, err := json.Marshal(at.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	raw[knowledgeEmptyContentMetadataKey] = json.RawMessage(`"true"`)
	raw[knowledgeEmptyContentAtKey] = atRaw
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	return types.JSON(encoded), nil
}

// markEmptyContent 给"解析出 0 字符正文"的文档打标记。
// 写库失败只丢这一次标记，不影响本次解析结果，因此只告警不上抛。
func (s *knowledgeService) markEmptyContent(ctx context.Context, knowledge *types.Knowledge) {
	if s == nil || s.repo == nil || knowledge == nil {
		return
	}
	updated, err := knowledgeMetadataWithEmptyContent(knowledge, time.Now())
	if err != nil {
		logger.Warnf(ctx, "[empty-content] build marker for %s: %v", knowledge.ID, err)
		return
	}
	if err := s.repo.UpdateKnowledgeColumn(ctx, knowledge.ID, "metadata", updated); err != nil {
		logger.Warnf(ctx, "[empty-content] persist marker for %s: %v", knowledge.ID, err)
		return
	}
	knowledge.Metadata = updated
	logger.Warnf(ctx,
		"[empty-content] knowledge %s (%s, type=%s) parsed to 0 characters; marked so a later OCR/parser change can rescan exactly this one",
		knowledge.ID, knowledge.FileName, knowledge.Type)
}
