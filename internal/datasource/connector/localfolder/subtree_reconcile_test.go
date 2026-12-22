package localfolder

import (
	"context"
	"sort"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingHandler struct {
	items []types.FetchedItem
}

func (h *recordingHandler) Emit(_ context.Context, item types.FetchedItem) error {
	h.items = append(h.items, item)
	return nil
}

func (h *recordingHandler) Checkpoint(context.Context, *types.SyncCursor) error { return nil }

// 一个子目录无权限时，只能跳过该子树的删除对账，其他目录里已消失的文件
// 仍必须产出删除项；根目录无权限才允许整轮跳过。
func TestReconcileSkipsOnlyUnreadableSubtree(t *testing.T) {
	h := &recordingHandler{}
	r := &syncRun{
		ctx:  context.Background(),
		h:    h,
		seen: map[string]bool{"open/keep.md": true},
		cur: cursor{Files: map[string]string{
			"locked/a.md":   "1:1",
			"open/keep.md":  "2:2",
			"open/gone.md":  "3:3",
			"open/moved.md": "4:4",
		}},
		stats: scanStats{
			Unreadable:     1,
			UnreadableDirs: []string{"locked"},
		},
	}
	require.NoError(t, r.reconcile())

	var deleted []string
	for _, item := range h.items {
		if item.IsDeleted {
			deleted = append(deleted, item.LocalPath)
		}
	}
	sort.Strings(deleted)
	assert.Equal(t, []string{"open/gone.md", "open/moved.md"}, deleted)
	assert.Contains(t, r.cur.Files, "locked/a.md", "不可读子树里的旧文件必须保留，不能判成缺失")
}

func TestReconcileSkipsAllWhenRootUnreadable(t *testing.T) {
	h := &recordingHandler{}
	r := &syncRun{
		ctx: context.Background(),
		h:   h,
		cur: cursor{Files: map[string]string{"a.md": "1:1"}},
		stats: scanStats{
			RootUnreadable: true,
			UnreadableDirs: []string{""},
		},
	}
	require.NoError(t, r.reconcile())
	assert.Empty(t, h.items)
}

func TestReconcileSkipsUnreadableFileOnly(t *testing.T) {
	h := &recordingHandler{}
	r := &syncRun{
		ctx:  context.Background(),
		h:    h,
		seen: map[string]bool{},
		cur: cursor{Files: map[string]string{
			"locked.md": "1:1",
			"gone.md":   "2:2",
		}},
		stats: scanStats{UnreadableFiles: []string{"locked.md"}},
	}
	require.NoError(t, r.reconcile())
	require.Len(t, h.items, 1)
	assert.Equal(t, "gone.md", h.items[0].LocalPath)
}
