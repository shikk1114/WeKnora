package service

import (
	"encoding/json"

	"github.com/Tencent/WeKnora/internal/types"
)

// [local-folder] 二开：从游标里取回本轮扫描的"跳过原因"提示。
// 连接器把无权限目录、超长路径记进 cursor.ConnectorCursor["warnings"]，
// 这里还原成可写进同步日志的文本。
func localFolderCursorWarnings(cursor *types.SyncCursor) []string {
	if cursor == nil || len(cursor.ConnectorCursor) == 0 {
		return nil
	}
	raw, ok := cursor.ConnectorCursor["warnings"]
	if !ok || raw == nil {
		return nil
	}
	blob, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []string
	if err := json.Unmarshal(blob, &out); err != nil {
		return nil
	}
	return out
}

// localFolderCursorSkipReasons 取回游标里的结构化跳过原因（类别/数量/示例）。
// 这些原因只用于展示，不影响同步状态。
func localFolderCursorSkipReasons(cursor *types.SyncCursor) []types.SyncSkipReason {
	if cursor == nil || len(cursor.ConnectorCursor) == 0 {
		return nil
	}
	raw, ok := cursor.ConnectorCursor["skip_reasons"]
	if !ok || raw == nil {
		return nil
	}
	blob, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []types.SyncSkipReason
	if err := json.Unmarshal(blob, &out); err != nil {
		return nil
	}
	return out
}
