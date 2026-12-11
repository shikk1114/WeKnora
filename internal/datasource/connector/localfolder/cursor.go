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
	if c.Files == nil {
		c.Files = make(map[string]string)
	}
	return c, nil
}

// prepareCursor 绑定作用域；full=true 时把上一轮清单留作删除基线。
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
		c.FullSyncBaseline = maps.Clone(c.Files)
		c.Files = make(map[string]string)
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
