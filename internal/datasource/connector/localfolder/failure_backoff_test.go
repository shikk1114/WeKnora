package localfolder

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failOnceHandler struct {
	failNext  bool
	emitted   int
	unchanged int
}

func (h *failOnceHandler) Emit(context.Context, types.FetchedItem) error {
	if h.failNext {
		h.failNext = false
		return datasource.ErrItemIngestFailed
	}
	h.emitted++
	return nil
}

func (h *failOnceHandler) Checkpoint(context.Context, *types.SyncCursor) error { return nil }
func (h *failOnceHandler) RecordUnchanged()                                    { h.unchanged++ }

// 首次失败后同一内容应进入退避窗口；到点后才重试；内容变化则立即重试。
func TestFailedFileBacksOffAndRetries(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "locked.docx")
	writeFile(t, file, 20)

	cfg := newConfig(t, map[string]interface{}{SettingRootPath: root})
	c := NewConnector()

	h := &failOnceHandler{failNext: true}
	next, err := c.FetchStream(context.Background(), cfg, nil, h)
	require.NoError(t, err)

	cur, err := decodeCursor(next)
	require.NoError(t, err)
	fail, ok := cur.Failed["locked.docx"]
	require.True(t, ok)
	assert.Equal(t, 1, fail.Attempts)
	assert.True(t, fail.NextAt.After(time.Now().Add(20*time.Minute)))

	// 同内容、未到重试时间：不再 emit，但记为 unchanged，避免被删除对账误判。
	h2 := &failOnceHandler{}
	_, err = c.FetchStream(context.Background(), cfg, next, h2)
	require.NoError(t, err)
	assert.Zero(t, h2.emitted)
	assert.Equal(t, 1, h2.unchanged)

	// 到点后重试成功，失败记录清除。
	cur.Failed["locked.docx"] = failedFile{
		Attempts: fail.Attempts, Fingerprint: fail.Fingerprint,
		NextAt: time.Now().Add(-time.Second),
	}
	dueCursor := cur.toSyncCursor()
	h3 := &failOnceHandler{}
	_, err = c.FetchStream(context.Background(), cfg, dueCursor, h3)
	require.NoError(t, err)
	assert.Equal(t, 1, h3.emitted)

	// 内容变化时即使仍在退避窗口，也应立即重试。
	h4 := &failOnceHandler{failNext: true}
	base, err := c.FetchStream(context.Background(), cfg, nil, h4)
	require.NoError(t, err)
	later := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(file, later, later))
	h5 := &failOnceHandler{}
	_, err = c.FetchStream(context.Background(), cfg, base, h5)
	require.NoError(t, err)
	assert.Equal(t, 1, h5.emitted)
}
