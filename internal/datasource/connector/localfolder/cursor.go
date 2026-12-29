package localfolder

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
)

// [local-folder] 二开：游标结构与 nextcloud 保持一致的心智模型——
// 以"相对路径 → 修改时间+大小指纹"记录每个文件上次成功登记时的样子。
// 指纹变化才重新登记；文件消失则在下一轮同步里产出删除项。
const cursorSchemaVersion = 1

type cursor struct {
	SchemaVersion    int               `json:"schema_version"`
	Scope            string            `json:"scope"`
	Files            map[string]string `json:"files"`
	FullSync         bool              `json:"full_sync,omitempty"`
	FullSyncBaseline map[string]string `json:"full_sync_baseline,omitempty"`
	// Warnings 记录本轮"跳过但没有失败"的情况（无权限目录、超长路径等），
	// 由 service 写进同步日志，避免用户只看到计数却不知道原因。
	Warnings []string `json:"warnings,omitempty"`
	// SkipReasons 是同一批跳过原因的机器可读版本：类别、数量、示例路径。
	// 它与 Warnings 分开，避免把"不支持格式"这类正常情况升级成部分成功。
	SkipReasons []types.SyncSkipReason `json:"skip_reasons,omitempty"`
	// Failed 记录单文件解析/入库失败的退避状态：同内容在 NextAt 之前不再重试，
	// 避免被 Office 占用或损坏的文件每 5 分钟硬重试一次。
	Failed map[string]failedFile `json:"failed,omitempty"`
	// Excluded 记录“文件仍在磁盘、但被当前规则挡在扫描外”的路径指纹。
	// 用于只发一次 excluded 事件；规则恢复后扫描会主动清除并重新登记。
	Excluded map[string]string `json:"excluded,omitempty"`
	// PendingReplay 记录"因为缺前置模型（图片缺 VLM、音频缺 ASR）被拒、
	// 补配后应当重放"的路径指纹。值是当时被拒的 mtime:size。
	//
	// 与 Failed 分开的原因：Failed 是内容/环境有问题、重试代价大且有退避；
	// PendingReplay 是纯配置问题，只要模型就绪就该立即重投，且不应计入失败。
	// 只有模型就绪时才重投，避免未配模型的知识库每轮重复发出注定被拒的请求（DT-5）。
	PendingReplay map[string]string `json:"pending_replay,omitempty"`
}

type failedFile struct {
	// Attempts 是连续失败次数，成功后整条记录删除。
	Attempts int `json:"attempts"`
	// Fingerprint 是失败时的 mtime+size；内容变了应立即重试，不受退避限制。
	Fingerprint string    `json:"fingerprint,omitempty"`
	NextAt      time.Time `json:"next_at"`
}

// failureRetryDelay 返回第 n 次连续失败后的等待时间。
// 首次就给 30 分钟：默认 5 分钟一轮，若只等 5 分钟等于没退避。
func failureRetryDelay(attempt int) time.Duration {
	switch {
	case attempt <= 1:
		return 30 * time.Minute
	case attempt == 2:
		return 2 * time.Hour
	default:
		return 6 * time.Hour
	}
}

func hashScope(seed string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(seed+"\x00"+types.ConnectorTypeLocalFolder)))
}

func decodeCursor(old *types.SyncCursor) (cursor, error) {
	c := cursor{SchemaVersion: cursorSchemaVersion}
	if old != nil && len(old.ConnectorCursor) > 0 {
		c.SchemaVersion = 0
		raw, err := json.Marshal(old.ConnectorCursor)
		if err == nil {
			err = json.Unmarshal(raw, &c)
		}
		if err != nil || c.SchemaVersion != cursorSchemaVersion {
			return cursor{}, fmt.Errorf("%w: 本地目录游标无法识别，请删除数据源后重新绑定", datasource.ErrInvalidConfig)
		}
	}
	for _, files := range []map[string]string{c.Files, c.FullSyncBaseline} {
		for p := range files {
			if normalized, err := normalizeRel(p); err != nil || normalized != p {
				return cursor{}, fmt.Errorf("%w: 本地目录游标包含非法路径", datasource.ErrInvalidConfig)
			}
		}
	}
	for p := range c.Failed {
		if normalized, err := normalizeRel(p); err != nil || normalized != p {
			return cursor{}, fmt.Errorf("%w: 本地目录失败重试游标包含非法路径", datasource.ErrInvalidConfig)
		}
	}
	for p := range c.Excluded {
		if normalized, err := normalizeRel(p); err != nil || normalized != p {
			return cursor{}, fmt.Errorf("%w: 本地目录排除游标包含非法路径", datasource.ErrInvalidConfig)
		}
	}
	for p := range c.PendingReplay {
		if normalized, err := normalizeRel(p); err != nil || normalized != p {
			return cursor{}, fmt.Errorf("%w: 本地目录待重放游标包含非法路径", datasource.ErrInvalidConfig)
		}
	}
	if c.Files == nil {
		c.Files = make(map[string]string)
	}
	if c.Failed == nil {
		c.Failed = make(map[string]failedFile)
	}
	if c.Excluded == nil {
		c.Excluded = make(map[string]string)
	}
	if c.PendingReplay == nil {
		c.PendingReplay = make(map[string]string)
	}
	return c, nil
}

// prepareCursor 绑定作用域；full=true 时额外留一份删除基线。
//
// [local-folder] 二开：全量模式不能再清空 Files 指纹表。以前这里 `c.Files = 空`
// 导致每一轮全量都把全部文件当新文件重新登记，已入库文档被整批重新解析；
// 现在全量只负责"扫全树 + 对账删除"，逐文件是否重解析仍由 mtime:size 指纹决定。
func prepareCursor(old *types.SyncCursor, scope string, full bool) (cursor, error) {
	c, err := decodeCursor(old)
	if err != nil {
		return cursor{}, err
	}
	if c.Scope != "" && c.Scope != scope {
		// 根目录被改到别处：旧清单里的文件不属于新目录，
		// 若继续用它做删除比对，会把新目录刚登记的文件全判为"已消失"。
		return cursor{}, fmt.Errorf("%w: 绑定的目录已变更，请重新创建本地目录数据源", datasource.ErrInvalidConfig)
	}
	c.Scope = scope
	if full && !c.FullSync {
		// 只在进入全量轮次时拍一次基线，供本轮删除对账使用；
		// Files 必须原样保留，否则指纹比对失效、全部文件被重新登记。
		if c.FullSyncBaseline == nil {
			c.FullSyncBaseline = maps.Clone(c.Files)
		}
		c.FullSync = true
	}
	return c, nil
}

// toSyncCursor 走一遍 JSON 往返，保证交给 service 的是独立快照，
// 连接器后续继续改动自己那份 map 不会污染已持久化的游标。
func (c cursor) toSyncCursor() *types.SyncCursor {
	raw, _ := json.Marshal(c)
	fields := map[string]any{}
	_ = json.Unmarshal(raw, &fields)
	return &types.SyncCursor{LastSyncTime: time.Now().UTC(), ConnectorCursor: fields}
}
