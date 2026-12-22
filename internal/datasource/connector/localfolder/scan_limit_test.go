package localfolder

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 扫描上限可由数据源设置控制，且超限提示必须带“已扫描多少项”。
func TestScanEntryLimitReportsScannedCount(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.md"), 20)
	writeFile(t, filepath.Join(root, "b.md"), 20)
	writeFile(t, filepath.Join(root, "c.md"), 20)

	cfg := config{root: root, maxEntries: 2}
	_, err := cfg.walk(context.Background(), func(fileEntry) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "已扫描")
	assert.Contains(t, err.Error(), "超过本轮上限 2")
}

func TestScanEntryLimitParsesSetting(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want int
	}{
		{nil, defaultMaxScanEntries},
		{"50000", 50000},
		{float64(300000), 300000},
	} {
		got, err := scanEntryLimit(tc.in)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got)
	}
	_, err := scanEntryLimit("9999")
	require.Error(t, err)
}
