package datasource

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

// DT-7：回灌退避窗口必须逐次翻倍并封顶，不允许恒定间隔。
func TestLocalReplayWindow(t *testing.T) {
	cases := []struct {
		replayed int
		want     time.Duration
	}{
		{-1, 30 * time.Minute},
		{0, 30 * time.Minute},
		{1, 60 * time.Minute},
		{2, 120 * time.Minute},
		{3, 240 * time.Minute},
		{4, 480 * time.Minute},
		{5, 960 * time.Minute},
		{6, 24 * time.Hour},
		{7, 24 * time.Hour},
		{64, 24 * time.Hour},
	}
	for _, c := range cases {
		if got := LocalReplayWindow(c.replayed); got != c.want {
			t.Fatalf("LocalReplayWindow(%d) = %s, want %s", c.replayed, got, c.want)
		}
	}
}

// DT-7：没有回灌历史时沿用 DT-1 的"先等一个基数窗口"。
func TestLocalReplayDueWithoutHistory(t *testing.T) {
	now := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)

	fresh := &types.Knowledge{UpdatedAt: now.Add(-5 * time.Minute)}
	if LocalReplayDue(fresh, map[string]string{}, now) {
		t.Fatal("刚失败的记录不该立刻回灌")
	}

	mature := &types.Knowledge{UpdatedAt: now.Add(-45 * time.Minute)}
	if !LocalReplayDue(mature, map[string]string{}, now) {
		t.Fatal("失败超过基数窗口的记录应该回灌")
	}

	if LocalReplayDue(nil, map[string]string{}, now) {
		t.Fatal("空记录不应判定为到期")
	}
}

// DT-7：有回灌历史时按递增窗口判断，不到点不重投。
func TestLocalReplayDueRespectsBackoff(t *testing.T) {
	now := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)
	k := &types.Knowledge{UpdatedAt: now.Add(-3 * time.Hour)}

	metadata := map[string]string{
		LocalReplayCountKey: "1",
		LocalLastReplayKey:  now.Add(-40 * time.Minute).Format(time.RFC3339Nano),
	}
	if LocalReplayDue(k, metadata, now) {
		t.Fatal("窗口 1h、距上次 40min，不应回灌")
	}

	metadata[LocalReplayCountKey] = "3"
	metadata[LocalLastReplayKey] = now.Add(-2 * time.Hour).Format(time.RFC3339Nano)
	if LocalReplayDue(k, metadata, now) {
		t.Fatal("窗口 4h、距上次 2h，不应回灌")
	}

	metadata[LocalLastReplayKey] = now.Add(-5 * time.Hour).Format(time.RFC3339Nano)
	if !LocalReplayDue(k, metadata, now) {
		t.Fatal("窗口 4h、距上次 5h，应该回灌")
	}

	// 封顶后不会因为计数很大而永久不回灌。
	metadata[LocalReplayCountKey] = "40"
	metadata[LocalLastReplayKey] = now.Add(-25 * time.Hour).Format(time.RFC3339Nano)
	if !LocalReplayDue(k, metadata, now) {
		t.Fatal("超过封顶 24h 后应继续尝试")
	}
}

// DT-7：脏计数与脏时间戳都退回"当作没有历史"，不能算出负窗口。
func TestLocalReplayMetadataTolerance(t *testing.T) {
	if got := LocalReplayCount(map[string]string{LocalReplayCountKey: "abc"}); got != 0 {
		t.Fatalf("脏计数应归零，实际 %d", got)
	}
	if got := LocalReplayCount(map[string]string{LocalReplayCountKey: "-3"}); got != 0 {
		t.Fatalf("负数应归零，实际 %d", got)
	}
	if _, ok := ParseLocalReplayTime("not-a-time"); ok {
		t.Fatal("非法时间字符串应判定为无历史")
	}
	if _, ok := ParseLocalReplayTime(""); ok {
		t.Fatal("空字符串应判定为无历史")
	}
}

// FG-5：多数据源共用一个知识库时只认自己的失败件。
func TestLocalKnowledgeOwnedBy(t *testing.T) {
	owned := &types.Knowledge{Channel: types.ChannelLocalFolder}
	if !LocalKnowledgeOwnedBy("ds-a", owned.Channel, map[string]string{"datasource_id": "ds-a"}) {
		t.Fatal("datasource_id 匹配应认领")
	}
	if LocalKnowledgeOwnedBy("ds-a", owned.Channel, map[string]string{"datasource_id": "ds-b"}) {
		t.Fatal("datasource_id 不匹配不应认领")
	}
	if !LocalKnowledgeOwnedBy("ds-a", owned.Channel, map[string]string{}) {
		t.Fatal("无归属键的本地目录记录应认领")
	}
	if !LocalKnowledgeOwnedBy("ds-a", "", map[string]string{}) {
		t.Fatal("无归属键且 channel 为空的旧记录应认领")
	}
	if LocalKnowledgeOwnedBy("ds-a", "web", map[string]string{}) {
		t.Fatal("web 来源的失败件不应被本地目录补跑认领")
	}
}

// DT-7：写回 metadata 必须保留原有字段，且不能把长整数变成浮点。
func TestLocalMetadataWithReplayMarksKeepsOtherFields(t *testing.T) {
	original := types.JSON(`{"local_modified":"1798362549148231900","local_size":"78","local_path":"a/b.docx","datasource_id":"ds-a"}`)
	k := &types.Knowledge{Metadata: original}
	at := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	withMarks, err := LocalMetadataWithReplayMarks(k, 3, at, false)
	if err != nil {
		t.Fatalf("写入标记失败: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(withMarks, &decoded); err != nil {
		t.Fatalf("结果不是合法 JSON: %v", err)
	}
	if string(decoded["local_modified"]) != `"1798362549148231900"` {
		t.Fatalf("长整数被改写: %s", decoded["local_modified"])
	}
	if string(decoded[LocalReplayCountKey]) != `"3"` {
		t.Fatalf("计数写错: %s", decoded[LocalReplayCountKey])
	}
	if string(decoded[LocalLastReplayKey]) != `"2026-12-27T12:00:00Z"` {
		t.Fatalf("时间写错: %s", decoded[LocalLastReplayKey])
	}

	stripped, err := LocalMetadataWithReplayMarks(&types.Knowledge{Metadata: withMarks}, 0, at, true)
	if err != nil {
		t.Fatalf("清除标记失败: %v", err)
	}
	decoded = nil
	if err := json.Unmarshal(stripped, &decoded); err != nil {
		t.Fatalf("清除后不是合法 JSON: %v", err)
	}
	if _, ok := decoded[LocalReplayCountKey]; ok {
		t.Fatal("计数应被清除")
	}
	if _, ok := decoded[LocalLastReplayKey]; ok {
		t.Fatal("时间应被清除")
	}
	if string(decoded["local_path"]) != `"a/b.docx"` {
		t.Fatalf("其它字段被破坏: %s", decoded["local_path"])
	}
}

// DT-7：空 metadata 也能安全写入标记，且只产生两个键。
func TestLocalMetadataWithReplayMarksFromEmpty(t *testing.T) {
	got, err := LocalMetadataWithReplayMarks(&types.Knowledge{}, 1, time.Now(), false)
	if err != nil {
		t.Fatalf("空 metadata 写入失败: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatalf("结果不是合法 JSON: %v", err)
	}
	if len(decoded) != 2 {
		t.Fatalf("应只有两个标记键，实际 %d 个", len(decoded))
	}
}
