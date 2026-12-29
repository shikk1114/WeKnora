package datasource

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

// [local-folder] 二开：后台解析失败回灌的退避策略（DT-7）。
//
// 背景：DT-1 让"后台解析失败"的文件能被重新登记，但它的窗口是恒定 30 分钟。
// 实测一个 78 字节的坏 docx 在 17:50 / 18:30 / 19:10 / 19:50 / 20:25 各回灌一次，
// 间隔稳定 ~40 分钟（30 分钟窗口 + 10 分钟同步粒度），没有任何衰减。
//
// 为什么不能沿用连接器自己的退避（C08 的 30m/2h/6h）：解析是后台异步的，Emit 在
// "建出 pending 记录并排队"那一刻就返回成功，连接器据此推进指纹、清掉 cur.Failed，
// 真正的失败发生在之后的 worker 里，连接器完全看不到，那条退避链对这条路径不生效。
//
// 做法：把"已经回灌过几次、上次什么时候"记进 knowledge.metadata，窗口按
// 30min × 2^n 递增、封顶 24h；解析成功后在下一轮查询时惰性清零。
// 放在 datasource 包而不是 service 包，是为了让这段纯策略可被单测覆盖：
// service 层在 Windows 上因 duckdb 静态库 ABI 问题跑不了 go test。
const (
	// LocalFolderFailedRetryAfter 是首次回灌前的等待窗口，也是退避的基数。
	LocalFolderFailedRetryAfter = 30 * time.Minute
	// LocalFolderFailedRetryMaxDelay 是退避封顶值：再坏的文件也不会推到更久以后。
	LocalFolderFailedRetryMaxDelay = 24 * time.Hour
)

const (
	// LocalReplayCountKey 记录已回灌次数，只出现在本地目录来源的失败记录上。
	LocalReplayCountKey = "local_folder_replay_count"
	// LocalLastReplayKey 记录上次回灌时间（RFC3339Nano），解析成功后一并清除。
	LocalLastReplayKey = "local_folder_last_replay_at"
)

// LocalReplayWindow 返回"已回灌 replayed 次之后"再次回灌需要等待的时长。
// 30min 起，每次翻倍，超过 24h 按 24h 算。
func LocalReplayWindow(replayed int) time.Duration {
	if replayed <= 0 {
		return LocalFolderFailedRetryAfter
	}
	window := LocalFolderFailedRetryAfter
	for i := 0; i < replayed; i++ {
		if window >= LocalFolderFailedRetryMaxDelay {
			return LocalFolderFailedRetryMaxDelay
		}
		window *= 2
	}
	if window > LocalFolderFailedRetryMaxDelay {
		window = LocalFolderFailedRetryMaxDelay
	}
	return window
}

// LocalReplayDue 判断这条失败记录现在是否到了回灌时间。
//
// 有回灌历史：按"上次回灌至今"与递增窗口比较，窗口只增不减直到封顶。
// 没有回灌历史：沿用 DT-1 的口径——失败后先等一个基数窗口，避免刚失败就重试。
func LocalReplayDue(k *types.Knowledge, metadata map[string]string, now time.Time) bool {
	if k == nil {
		return false
	}
	if last, ok := ParseLocalReplayTime(metadata[LocalLastReplayKey]); ok {
		return now.Sub(last) >= LocalReplayWindow(LocalReplayCount(metadata))
	}
	return !k.UpdatedAt.After(now.Add(-LocalFolderFailedRetryAfter))
}

// LocalReplayCount 读取已回灌次数；脏值按 0 处理，宁可多等一个基数窗口。
func LocalReplayCount(metadata map[string]string) int {
	n, err := strconv.Atoi(strings.TrimSpace(metadata[LocalReplayCountKey]))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// ParseLocalReplayTime 解析上次回灌时间；格式不符按"没有历史"处理。
func ParseLocalReplayTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	return parsed.UTC(), true
}

// LocalKnowledgeOwnedBy 判定一条失败记录是否属于指定数据源（FG-5）。
// 新版记录把归属写在 metadata.datasource_id；老记录没有这个键时退回 channel 判断，
// 避免升级后把历史失败件全部丢掉自愈能力。
func LocalKnowledgeOwnedBy(dsID, channel string, metadata map[string]string) bool {
	if owner := strings.TrimSpace(metadata["datasource_id"]); owner != "" {
		return owner == dsID
	}
	return channel == "" || channel == types.ChannelLocalFolder
}

// LocalMetadataWithReplayMarks 在原始 metadata 上增删回灌标记。
//
// 必须基于 k.Metadata 原始字节重建，不能用 GetMetadata：后者经过
// WithDocumentOverrides 与字符串化，回写会丢字段、改类型。这里按 json.RawMessage
// 逐字段搬运，未改动的值保持原样（metadata 里有纳秒级时间戳，
// 走 float64 会丢精度）。
func LocalMetadataWithReplayMarks(
	k *types.Knowledge, count int, at time.Time, remove bool,
) (types.JSON, error) {
	raw := map[string]json.RawMessage{}
	if k != nil && len(k.Metadata) > 0 {
		if err := json.Unmarshal(k.Metadata, &raw); err != nil {
			return nil, err
		}
	}
	if remove {
		delete(raw, LocalReplayCountKey)
		delete(raw, LocalLastReplayKey)
	} else {
		countRaw, err := json.Marshal(strconv.Itoa(count))
		if err != nil {
			return nil, err
		}
		timeRaw, err := json.Marshal(at.UTC().Format(time.RFC3339Nano))
		if err != nil {
			return nil, err
		}
		raw[LocalReplayCountKey] = countRaw
		raw[LocalLastReplayKey] = timeRaw
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	return types.JSON(encoded), nil
}
