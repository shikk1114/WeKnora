package localfolder

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 扫描阶段的各种"没入库"原因都应该以结构化形式返回，并带示例路径，
// 这样同步日志抽屉能告诉用户到底是哪个文件被跳过。
func TestScanSkipReasonsIncludeSamples(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.md"), 20)
	writeFile(t, filepath.Join(root, "b.exe"), 20)
	writeFile(t, filepath.Join(root, "empty.md"), 0)
	writeFile(t, filepath.Join(root, ".hidden.md"), 20)
	writeFile(t, filepath.Join(root, "~$lock.docx"), 20)
	writeFile(t, filepath.Join(root, "big.pdf"), 600)
	writeFile(t, filepath.Join(root, "drafts", "d.md"), 20)

	cfg, err := parseConfig(newConfig(t, map[string]interface{}{
		SettingRootPath:       root,
		SettingExcludeFolders: "drafts",
		SettingMaxFileSizeMB:  0.0005, // 约 524 字节
	}))
	require.NoError(t, err)

	stats, err := cfg.walk(context.Background(), func(fileEntry) error { return nil })
	require.NoError(t, err)
	require.Equal(t, 1, stats.Files, "只剩 a.md")

	reasons := scanSkipReasons(stats)
	byKey := map[string]int{}
	for _, r := range reasons {
		byKey[r.Key] = r.Count
		assert.NotEmpty(t, r.Samples, "reason %q 应带示例路径", r.Key)
	}
	assert.Positive(t, byKey["unsupported"])
	assert.Positive(t, byKey["empty"])
	assert.Positive(t, byKey["hidden"])
	assert.Positive(t, byKey["excluded"])
	assert.Positive(t, byKey["too_large"])
}
