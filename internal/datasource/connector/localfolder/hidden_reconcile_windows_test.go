//go:build windows

package localfolder

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setHidden 切换 Windows 隐藏属性，用于验证"隐藏即排除"的判定。
func setHidden(t *testing.T, path string, hidden bool) {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	require.NoError(t, err)
	attrs, err := syscall.GetFileAttributes(p)
	require.NoError(t, err)
	require.NotEqual(t, uint32(invalidFileAttrs), attrs)
	if hidden {
		attrs |= fileAttributeHidden
	} else {
		attrs &^= fileAttributeHidden
	}
	require.NoError(t, syscall.SetFileAttributes(p, attrs))
}

func newHiddenTestConfig(t *testing.T, root string) config {
	t.Helper()
	cfg, err := parseConfig(&types.DataSourceConfig{Settings: map[string]interface{}{
		SettingRootPath: root,
	}})
	require.NoError(t, err)
	return cfg
}

// 文件本身带隐藏属性：对账必须给出 excluded_hidden，
// 否则隐藏后的文档会保持原状态继续被召回。
func TestExclusionReasonReportsHiddenFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "hidden.md")
	require.NoError(t, os.WriteFile(path, []byte("hello"), 0o644))
	cfg := newHiddenTestConfig(t, root)

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, "", cfg.exclusionReason("hidden.md", info), "未隐藏时不应有排除原因")

	setHidden(t, path, true)
	info, err = os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, "excluded_hidden", cfg.exclusionReason("hidden.md", info))

	// 取消隐藏后原因消失，下一轮扫描到该文件即可正常恢复。
	setHidden(t, path, false)
	info, err = os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, "", cfg.exclusionReason("hidden.md", info))
}

// 父目录被隐藏：里面的文件同样扫不到，原因必须归到隐藏，而不是"保留旧行"。
func TestExclusionReasonReportsHiddenParentDir(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	file := filepath.Join(sub, "a.md")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	cfg := newHiddenTestConfig(t, root)

	setHidden(t, sub, true)
	defer setHidden(t, sub, false)

	info, err := os.Stat(file)
	require.NoError(t, err)
	assert.Equal(t, "excluded_hidden", cfg.exclusionReason("sub/a.md", info))
}

// 端到端：隐藏文件在删除对账里要产出"已排除"，而不是"源文件已删除"或静默保留。
func TestReconcileEmitsExcludedForHiddenFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "gone.md")
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o644))
	cfg := newHiddenTestConfig(t, root)

	setHidden(t, path, true)
	defer setHidden(t, path, false)

	h := &recordingHandler{}
	r := &syncRun{
		ctx: context.Background(), h: h, cfg: cfg,
		seen: map[string]bool{},
		cur:  cursor{Files: map[string]string{"gone.md": "1:1"}},
	}
	require.NoError(t, r.reconcile())
	require.Len(t, h.items, 1)
	assert.True(t, h.items[0].Excluded)
	assert.False(t, h.items[0].IsDeleted)
	assert.Equal(t, "excluded_hidden", h.items[0].ExclusionReason)
	assert.Contains(t, r.cur.Files, "gone.md", "已排除文件保留在基线，取消隐藏后才能重新登记")
	assert.NotEmpty(t, r.cur.Excluded["gone.md"])

	// 取消隐藏但本轮仍未扫到：属于瞬时漏扫，保留旧行，不重复通知。
	h.items = nil
	setHidden(t, path, false)
	require.NoError(t, r.reconcile())
	assert.Empty(t, h.items)
	assert.Contains(t, r.cur.Files, "gone.md")
}

// 复现用户实测链路：隐藏→已排除→删除文件（游标里 Files/Excluded 都被删）→
// 文件从回收站还原且仍是隐藏。此时它既不在游标里（无从判 missing），
// 扫描也看不到（隐藏被跳过），必须靠本轮扫描记下的隐藏指纹回到「已排除」，
// 否则文档永远停在「源文件已删除」。
func TestReconcileRestoresExcludedAfterDeleteThenHidden(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "AI工具整理.md")
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o644))
	cfg := newHiddenTestConfig(t, root)

	h := &recordingHandler{}
	r := &syncRun{
		ctx: context.Background(), h: h, cfg: cfg,
		seen: map[string]bool{},
		cur:  cursor{Files: map[string]string{}, Excluded: map[string]string{}},
	}
	// 删除后游标已清空，文件重新出现并保持隐藏。
	setHidden(t, path, true)
	defer setHidden(t, path, false)
	info, err := os.Stat(path)
	require.NoError(t, err)
	r.stats.HiddenStamps = map[string]string{"AI工具整理.md": fileStamp(info)}

	require.NoError(t, r.reconcile())
	require.Len(t, h.items, 1, "隐藏文件回来了必须发一次状态事件，否则状态卡在已删除")
	assert.True(t, h.items[0].Excluded)
	assert.False(t, h.items[0].IsDeleted)
	assert.Equal(t, "excluded_hidden", h.items[0].ExclusionReason)
	assert.Equal(t, "AI工具整理.md", h.items[0].ExternalID)
	assert.NotEmpty(t, r.cur.Excluded["AI工具整理.md"])

	// 第二轮内容没变：不得重复下发（幂等），也不得被判成缺失。
	h.items = nil
	require.NoError(t, r.reconcile())
	assert.Empty(t, h.items)
	assert.Contains(t, r.cur.Excluded, "AI工具整理.md")
}

// 父目录隐藏：目录本身要枚举（否则其中"删除后还原"的文件永远发现不了），
// 但里面任何文件都不得进入检索范围，只登记隐藏指纹。
func TestWalkEnumeratesHiddenDirButExcludesContents(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "a.md"), []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "ok.md"), []byte("y"), 0o644))
	cfg := newHiddenTestConfig(t, root)

	setHidden(t, sub, true)
	defer setHidden(t, sub, false)

	var visited []string
	stats, err := cfg.walk(context.Background(), func(f fileEntry) error {
		visited = append(visited, f.Rel)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"ok.md"}, visited, "隐藏目录里的文件不能进入检索范围")
	assert.Contains(t, stats.HiddenStamps, "sub/a.md", "隐藏目录内容要留下指纹，供对账判「已排除」")
	assert.Equal(t, 1, stats.Files)
}

// 端到端：文件被删后又随整个隐藏目录还原，游标里两张表都没有它，
// 本轮扫描只通过 HiddenStamps 认出它，必须回到「已排除」。
func TestReconcileRestoresExcludedUnderHiddenDir(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "a.md"), []byte("x"), 0o644))
	cfg := newHiddenTestConfig(t, root)

	setHidden(t, sub, true)
	defer setHidden(t, sub, false)

	stats, err := cfg.walk(context.Background(), func(fileEntry) error { return nil })
	require.NoError(t, err)
	require.Contains(t, stats.HiddenStamps, "sub/a.md")

	h := &recordingHandler{}
	r := &syncRun{
		ctx: context.Background(), h: h, cfg: cfg,
		seen: map[string]bool{},
		cur:  cursor{Files: map[string]string{}, Excluded: map[string]string{}},
		stats: stats,
	}
	require.NoError(t, r.reconcile())
	require.Len(t, h.items, 1)
	assert.True(t, h.items[0].Excluded)
	assert.False(t, h.items[0].IsDeleted)
	assert.Equal(t, "excluded_hidden", h.items[0].ExclusionReason)
	assert.Equal(t, "sub/a.md", h.items[0].ExternalID)
	assert.NotEmpty(t, r.cur.Excluded["sub/a.md"])
}
