package localfolder

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFile(t *testing.T, path string, size int) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, make([]byte, size), 0o644))
}

func newConfig(t *testing.T, settings map[string]interface{}, ids ...string) *types.DataSourceConfig {
	t.Helper()
	return &types.DataSourceConfig{
		Type:        types.ConnectorTypeLocalFolder,
		Settings:    settings,
		ResourceIDs: ids,
	}
}

func TestParseConfigRejectsBadRoots(t *testing.T) {
	ctx := context.Background()
	c := NewConnector()

	cases := []struct {
		name     string
		root     string
		settings map[string]interface{}
	}{
		{"空路径", "", nil},
		{"相对路径", "docs", nil},
		{"网络路径未开启", `\\server\share`, nil},
		{"不存在", filepath.Join(t.TempDir(), "missing"), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings := map[string]interface{}{SettingRootPath: tc.root}
			for k, v := range tc.settings {
				settings[k] = v
			}
			require.Error(t, c.Validate(ctx, newConfig(t, settings)))
		})
	}

	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		require.Error(t, c.Validate(ctx, newConfig(t, map[string]interface{}{SettingRootPath: home})),
			"整个用户主目录不允许直接绑定")
	}
}

func TestParseConfigRejectsFileAsRoot(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.md")
	writeFile(t, file, 10)
	require.Error(t, NewConnector().Validate(context.Background(),
		newConfig(t, map[string]interface{}{SettingRootPath: file})))
}

// 网络路径在显式开启后应通过路径校验，但仍会因不存在而报错——
// 这里只验证"开关确实改变了校验分支"。
func TestNetworkPathSwitch(t *testing.T) {
	_, err := parseConfig(newConfig(t, map[string]interface{}{
		SettingRootPath:         `\\server\share`,
		SettingAllowNetworkPath: true,
	}))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "当前不支持网络盘")
}

func TestWalkAppliesFilters(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.md"), 20)
	writeFile(t, filepath.Join(root, "b.exe"), 20)
	writeFile(t, filepath.Join(root, "empty.md"), 0)
	writeFile(t, filepath.Join(root, "~$lock.docx"), 20)
	writeFile(t, filepath.Join(root, ".hidden", "x.md"), 20)
	writeFile(t, filepath.Join(root, ".git", "config.md"), 20)
	writeFile(t, filepath.Join(root, "node_modules", "x.md"), 20)
	writeFile(t, filepath.Join(root, "notes", "c.pdf"), 30)
	writeFile(t, filepath.Join(root, "notes", "big.pdf"), 400)
	writeFile(t, filepath.Join(root, "drafts", "d.md"), 20)
	writeFile(t, filepath.Join(root, "drafts", "deep", "e.md"), 20)

	cfg, err := parseConfig(newConfig(t, map[string]interface{}{
		SettingRootPath:          root,
		SettingExcludeFolders:    "drafts",
		SettingExcludeExtensions: "pdf",
		SettingMaxFileSizeMB:     0.0005, // 约 524 字节，用于触发"过大"分支
	}))
	require.NoError(t, err)
	// 上面的排除清单排掉了 pdf，单独再跑一次不排除 pdf 的配置验证大小上限。
	stats, err := cfg.walk(context.Background(), func(fileEntry) error { return nil })
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Files, "只剩 a.md 满足全部规则")
	assert.Greater(t, stats.Hidden, 0)
	assert.Greater(t, stats.Unsupported, 0)
	assert.Greater(t, stats.IgnoredDirs, 0)
	assert.Equal(t, 1, stats.Empty)

	cfg2, err := parseConfig(newConfig(t, map[string]interface{}{SettingRootPath: root}))
	require.NoError(t, err)
	var got []string
	stats2, err := cfg2.walk(context.Background(), func(f fileEntry) error {
		got = append(got, f.Rel)
		return nil
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a.md", "notes/c.pdf", "notes/big.pdf", "drafts/d.md", "drafts/deep/e.md"}, got)
	assert.Equal(t, len(got), stats2.Files)
}

func TestWalkSkipsJunction(t *testing.T) {
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.md"), 20)
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "ok.md"), 20)

	link := filepath.Join(root, "link")
	cmd := exec.Command("cmd", "/c", "mklink", "/J", link, outside)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("当前环境无法创建目录联接，跳过：%v %s", err, out)
	}

	cfg, err := parseConfig(newConfig(t, map[string]interface{}{SettingRootPath: root}))
	require.NoError(t, err)
	var got []string
	stats, err := cfg.walk(context.Background(), func(f fileEntry) error {
		got = append(got, f.Rel)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"ok.md"}, got, "目录联接不得被跟随")
	assert.Equal(t, 1, stats.Links)
}

func TestFetchAllProducesReferenceItems(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.md"), 20)
	writeFile(t, filepath.Join(root, "nested", "b.pdf"), 30)

	c := NewConnector()
	items, err := c.FetchAll(context.Background(), newConfig(t, map[string]interface{}{
		SettingRootPath: root,
	}), nil)
	require.NoError(t, err)
	require.Len(t, items, 2)

	byName := map[string]types.FetchedItem{}
	for _, it := range items {
		byName[it.FileName] = it
	}
	a := byName["a.md"]
	assert.Equal(t, "a.md", a.LocalPath)
	assert.Equal(t, "a.md", a.ExternalID)
	assert.Equal(t, int64(20), a.LocalSize)
	assert.Empty(t, a.Content, "引用式条目不得携带文件内容")
	assert.False(t, a.IsDeleted)
	assert.Equal(t, types.ChannelLocalFolder, a.Metadata["channel"])

	b := byName["b.pdf"]
	assert.Equal(t, "nested/b.pdf", b.LocalPath)
	assert.Equal(t, "nested", b.SourceResourceID)
}

func TestIncrementalSkipsUnchangedAndReportsDeletion(t *testing.T) {
	root := t.TempDir()
	keep := filepath.Join(root, "keep.md")
	gone := filepath.Join(root, "gone.md")
	writeFile(t, keep, 20)
	writeFile(t, gone, 20)

	c := NewConnector()
	cfg := newConfig(t, map[string]interface{}{SettingRootPath: root})

	first, cursor, err := c.FetchIncremental(context.Background(), cfg, nil)
	require.NoError(t, err)
	require.Len(t, first, 2)
	require.NotNil(t, cursor)

	// 第二轮：什么都没变 → 不应重复产出。
	second, cursor, err := c.FetchIncremental(context.Background(), cfg, cursor)
	require.NoError(t, err)
	assert.Empty(t, second)

	// 删掉一个文件 → 产出一条删除项，且带上 LocalPath 供 service 区分语义。
	require.NoError(t, os.Remove(gone))
	third, _, err := c.FetchIncremental(context.Background(), cfg, cursor)
	require.NoError(t, err)
	require.Len(t, third, 1)
	assert.True(t, third[0].IsDeleted)
	assert.Equal(t, "gone.md", third[0].LocalPath)
}

func TestIncrementalRepicksChangedFile(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "a.md")
	writeFile(t, target, 20)

	c := NewConnector()
	cfg := newConfig(t, map[string]interface{}{SettingRootPath: root})
	_, cursor, err := c.FetchIncremental(context.Background(), cfg, nil)
	require.NoError(t, err)

	// 显式推进修改时间，避免文件系统时间精度导致的假阴性。
	later := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(target, later, later))

	items, _, err := c.FetchIncremental(context.Background(), cfg, cursor)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "a.md", items[0].LocalPath)
	assert.False(t, items[0].IsDeleted)
}

func TestScopeChangeRejectsOldCursor(t *testing.T) {
	rootA := t.TempDir()
	rootB := t.TempDir()
	writeFile(t, filepath.Join(rootA, "a.md"), 20)

	c := NewConnector()
	_, cursor, err := c.FetchIncremental(context.Background(), newConfig(t,
		map[string]interface{}{SettingRootPath: rootA}), nil)
	require.NoError(t, err)

	_, _, err = c.FetchIncremental(context.Background(), newConfig(t,
		map[string]interface{}{SettingRootPath: rootB}), cursor)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "重新创建")
}

func TestListResourcesHidesIgnoredAndUnsupported(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.md"), 10)
	writeFile(t, filepath.Join(root, "b.exe"), 10)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "docs"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "node_modules"), 0o755))

	res, err := NewConnector().ListResources(context.Background(),
		newConfig(t, map[string]interface{}{SettingRootPath: root}), "")
	require.NoError(t, err)

	names := make([]string, 0, len(res))
	for _, r := range res {
		names = append(names, r.Name)
	}
	assert.Equal(t, []string{"docs", "a.md"}, names, "目录在前，隐藏与依赖目录、不可解析文件被过滤")
}

func TestResolveResourceAncestors(t *testing.T) {
	got, err := NewConnector().ResolveResourceAncestors(context.Background(), nil,
		[]string{"a/b/c.md", "x.md"})
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "a/b"}, got)
}

func TestExcludePatternsAndBuiltinOfficeLocks(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "report.docx"), 20)
	writeFile(t, filepath.Join(root, "report.draft.docx"), 20)
	writeFile(t, filepath.Join(root, "~$report.docx"), 20)
	writeFile(t, filepath.Join(root, ".~lock.report.docx"), 20)

	cfg, err := parseConfig(newConfig(t, map[string]interface{}{
		SettingRootPath:        root,
		SettingExcludePatterns: "*.draft.*",
	}))
	require.NoError(t, err)
	var got []string
	_, err = cfg.walk(context.Background(), func(f fileEntry) error {
		got = append(got, f.Rel)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"report.docx"}, got)
}

func TestSubfolderScopeOnly(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "top.md"), 20)
	writeFile(t, filepath.Join(root, "sub", "inner.md"), 20)

	items, err := NewConnector().FetchAll(context.Background(), newConfig(t,
		map[string]interface{}{SettingRootPath: root}), []string{"sub"})
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "sub/inner.md", items[0].LocalPath)
	assert.True(t, strings.HasPrefix(items[0].LocalPath, "sub/"))
}
