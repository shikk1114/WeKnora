package localfolder

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// C20：文件仍在磁盘、但当前规则把它挡在扫描外时，必须产出“已排除”，
// 不能产出“源文件缺失”。
func TestReconcileClassifiesExistingExcludedFile(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "keep.md"), []byte("hello"), 0o644))
	cfg, err := parseConfig(&types.DataSourceConfig{Settings: map[string]interface{}{
		SettingRootPath:          root,
		SettingExcludeExtensions: []interface{}{".md"},
	}})
	require.NoError(t, err)

	h := &recordingHandler{}
	r := &syncRun{
		ctx: context.Background(), h: h, cfg: cfg,
		seen: map[string]bool{},
		cur:  cursor{Files: map[string]string{"keep.md": "1:1"}},
	}
	require.NoError(t, r.reconcile())
	require.Len(t, h.items, 1)
	assert.True(t, h.items[0].Excluded)
	assert.Equal(t, "extension", h.items[0].ExclusionReason)
	assert.Contains(t, r.cur.Files, "keep.md", "已排除文件必须保留在基线里，便于规则恢复后重新登记")
	assert.NotEmpty(t, r.cur.Excluded["keep.md"])

	// 同一指纹第二轮不重复写库。
	h.items = nil
	require.NoError(t, r.reconcile())
	assert.Empty(t, h.items)

	// 文件真的被删除时，仍然按“源文件缺失”处理，并清掉 excluded 标记。
	require.NoError(t, os.Remove(filepath.Join(root, "keep.md")))
	r.seen = map[string]bool{}
	require.NoError(t, r.reconcile())
	require.Len(t, h.items, 1)
	assert.True(t, h.items[0].IsDeleted)
	assert.False(t, h.items[0].Excluded)
	assert.NotContains(t, r.cur.Files, "keep.md")
	assert.NotContains(t, r.cur.Excluded, "keep.md")
}

// 文件仍在、规则也没挡，只是本轮漏扫：不能误判成缺失。
func TestReconcileKeepsFileWhenStatSucceeds(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "present.txt")
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o644))
	cfg, err := parseConfig(&types.DataSourceConfig{Settings: map[string]interface{}{
		SettingRootPath: root,
	}})
	require.NoError(t, err)
	h := &recordingHandler{}
	r := &syncRun{
		ctx: context.Background(), h: h, cfg: cfg,
		seen: map[string]bool{},
		cur:  cursor{Files: map[string]string{"present.txt": "1:1"}},
	}
	require.NoError(t, r.reconcile())
	assert.Empty(t, h.items)
	assert.Contains(t, r.cur.Files, "present.txt")
}
