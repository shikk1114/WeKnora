package service

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/types"
)

// 空正文标记只能"加键"，不能碰别的字段：metadata 里混着 process_overrides
// 对象和纳秒级时间戳字符串，任何一次字符串化回写都会改类型、丢精度。
// 这组用例锁住这三件事：原有字段逐字节保留、新键是布尔 true 与 RFC3339 时间、
// 空 metadata 也能从零建立起这两个键。
func TestKnowledgeMetadataWithEmptyContentPreservesOtherKeys(t *testing.T) {
	k := &types.Knowledge{
		ID:       "doc-1",
		Metadata: types.JSON(`{"process_overrides":{"enable_multimodel":true},"local_replay_count":"3","ts":"1798428618255982200"}`),
	}
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	updated, err := knowledgeMetadataWithEmptyContent(k, at)
	require.NoError(t, err)

	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(updated, &got))
	require.Equal(t, `"true"`, string(got[knowledgeEmptyContentMetadataKey]))
	require.Equal(t, `"2026-12-28T10:00:00Z"`, string(got[knowledgeEmptyContentAtKey]))
	// 原有字段必须原样：对象仍是对象，纳秒字符串仍然没变成数字。
	require.JSONEq(t, `{"enable_multimodel":true}`, string(got["process_overrides"]))
	require.Equal(t, `"1798428618255982200"`, string(got["ts"]))
	require.Equal(t, `"3"`, string(got["local_replay_count"]))
}

func TestKnowledgeMetadataWithEmptyContentStartsFromEmpty(t *testing.T) {
	updated, err := knowledgeMetadataWithEmptyContent(
		&types.Knowledge{ID: "doc-2"},
		time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC),
	)
	require.NoError(t, err)

	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(updated, &got))
	require.Len(t, got, 2)
	require.Contains(t, got, knowledgeEmptyContentMetadataKey)
	require.Contains(t, got, knowledgeEmptyContentAtKey)
}

// 损坏的 metadata 不能把解析流程带崩：返回错误，调用方只记一条告警。
func TestKnowledgeMetadataWithEmptyContentRejectsBrokenJSON(t *testing.T) {
	_, err := knowledgeMetadataWithEmptyContent(
		&types.Knowledge{ID: "doc-3", Metadata: types.JSON(`{not-json`)},
		time.Now(),
	)
	require.Error(t, err)
}
