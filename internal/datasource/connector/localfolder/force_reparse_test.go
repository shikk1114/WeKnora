package localfolder

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 显式“强制重建”（service 经 datasource.WithForceReparse 注入）必须让指纹
// 未变化的文件也重新产出，否则按钮会退化成普通全量扫描、文档不会重新解析。
func TestForceReparseReemitsUnchangedFiles(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.md"), 20)

	c := NewConnector()
	cfg := newConfig(t, map[string]interface{}{SettingRootPath: root})

	_, cursor, err := c.FetchIncremental(context.Background(), cfg, nil)
	require.NoError(t, err)
	require.NotNil(t, cursor)

	// 普通全量轮：指纹命中，不重复产出（S2“全量不重灌”）。
	quiet := &collector{}
	cursor, err = c.FetchFullStream(context.Background(), cfg, cursor, quiet)
	require.NoError(t, err)
	assert.Empty(t, quiet.items, "普通全量轮应保留指纹，不重发未变化文件")

	// 强制重建轮：文件一个字节都没改，也必须重新 emit。
	forced := &collector{}
	forceCtx := datasource.WithForceReparse(context.Background())
	_, err = c.FetchFullStream(forceCtx, cfg, cursor, forced)
	require.NoError(t, err)
	require.Len(t, forced.items, 1)
	assert.Equal(t, "a.md", forced.items[0].LocalPath)
	assert.False(t, forced.items[0].IsDeleted)
}

// 强制重建只绕过“未变化跳过”，不能丢掉删除对账基线：本轮消失的文件仍要
// 产出删除项，保留期/源文件删除语义不受影响。
func TestForceReparseStillReconcilesDeletions(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.md"), 20)
	gone := filepath.Join(root, "gone.md")
	writeFile(t, gone, 20)

	c := NewConnector()
	cfg := newConfig(t, map[string]interface{}{SettingRootPath: root})

	_, cursor, err := c.FetchIncremental(context.Background(), cfg, nil)
	require.NoError(t, err)

	require.NoError(t, os.Remove(gone))

	h := &collector{}
	forceCtx := datasource.WithForceReparse(context.Background())
	_, err = c.FetchFullStream(forceCtx, cfg, cursor, h)
	require.NoError(t, err)

	var reemitted, deleted int
	for _, it := range h.items {
		if it.IsDeleted {
			deleted++
			assert.Equal(t, "gone.md", it.LocalPath)
		} else {
			reemitted++
			assert.Equal(t, "a.md", it.LocalPath)
		}
	}
	assert.Equal(t, 1, reemitted, "未变化文件应在强制重建轮重发")
	assert.Equal(t, 1, deleted, "消失文件仍应按删除基线对账")
}
