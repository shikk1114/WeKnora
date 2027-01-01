package localfolder

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/datasource"
)

// DT-1：后台解析失败的文件，指纹没变也必须重新产出，否则知识记录永远停在
// failed——游标里留着它的 mtime:size，下一轮直接被当成“未变化”。
func TestRetryPathsReemitListedFilesOnly(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.md"), 20)
	writeFile(t, filepath.Join(root, "b.md"), 20)

	c := NewConnector()
	cfg := newConfig(t, map[string]interface{}{SettingRootPath: root})

	_, cursor, err := c.FetchIncremental(context.Background(), cfg, nil)
	require.NoError(t, err)

	// 普通轮：两个文件指纹都命中，不重复产出。
	quiet := &collector{}
	cursor, err = c.FetchFullStream(context.Background(), cfg, cursor, quiet)
	require.NoError(t, err)
	assert.Empty(t, quiet.items)

	// 只把 a.md 交回重扫：b.md 仍应按指纹跳过，不能整目录重灌。
	retry := &collector{}
	ctx := datasource.WithRetryPaths(context.Background(), []string{"a.md"})
	_, err = c.FetchFullStream(ctx, cfg, cursor, retry)
	require.NoError(t, err)
	require.Len(t, retry.items, 1)
	assert.Equal(t, "a.md", retry.items[0].LocalPath)
	assert.False(t, retry.items[0].IsDeleted)
}

// 空列表 / 全空白不产生 context 值，避免给每轮同步都塞一个无意义的 map。
func TestWithRetryPathsEmptyIsNoop(t *testing.T) {
	base := context.Background()
	require.Nil(t, datasource.RetryPaths(base))
	assert.Equal(t, base, datasource.WithRetryPaths(base, nil))
	assert.Nil(t, datasource.RetryPaths(datasource.WithRetryPaths(base, []string{" ", ""})))
}
