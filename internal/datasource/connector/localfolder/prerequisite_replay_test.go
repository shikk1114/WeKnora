package localfolder

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
)

// prerequisiteHandler 对指定路径返回"前置模型缺失"，其余正常接收。
// 用来复现"图片入库时 VLM 未配置"这条最容易踩到的路径（DT-5）。
type prerequisiteHandler struct {
	reject map[string]bool
	items  []types.FetchedItem
}

func (h *prerequisiteHandler) Emit(_ context.Context, item types.FetchedItem) error {
	if h.reject[item.LocalPath] {
		return fmt.Errorf("%w: 上传图片文件需要设置VLM模型", datasource.ErrPrerequisiteSkipped)
	}
	h.items = append(h.items, item)
	return nil
}

func (h *prerequisiteHandler) Checkpoint(context.Context, *types.SyncCursor) error { return nil }

func pendingReplayOf(t *testing.T, cursor *types.SyncCursor) map[string]any {
	t.Helper()
	raw, ok := cursor.ConnectorCursor["pending_replay"].(map[string]any)
	if !ok {
		return nil
	}
	return raw
}

// DT-5：前置模型缺失的图片必须被记成"待重放"，且不能推进指纹——
// 推进了就再也走不到重投，只能整库强制重建。
func TestPrerequisiteSkippedMarksPendingWithoutAdvancing(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "photo.png"), 20)

	c := NewConnector()
	cfg := newConfig(t, map[string]interface{}{SettingRootPath: root})

	// 首轮：VLM 未配置，图片被拒。
	h := &prerequisiteHandler{reject: map[string]bool{"photo.png": true}}
	cursor, err := c.FetchFullStream(context.Background(), cfg, nil, h)
	require.NoError(t, err)
	assert.Empty(t, h.items)
	require.Contains(t, pendingReplayOf(t, cursor), "photo.png")
	assert.NotContains(t, cursor.ConnectorCursor["files"], "photo.png",
		"被拒的文件不能留下指纹，否则模型补齐后永远走不到重投")
}

// 模型仍未就绪时不重投：否则每轮同步都会向后台发一次注定被拒的导入请求。
func TestPrerequisitePendingWaitsForModel(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "photo.png"), 20)

	c := NewConnector()
	cfg := newConfig(t, map[string]interface{}{SettingRootPath: root})

	h := &prerequisiteHandler{reject: map[string]bool{"photo.png": true}}
	cursor, err := c.FetchFullStream(context.Background(), cfg, nil, h)
	require.NoError(t, err)

	quiet := &prerequisiteHandler{reject: map[string]bool{"photo.png": true}}
	cursor, err = c.FetchFullStream(context.Background(), cfg, cursor, quiet)
	require.NoError(t, err)
	assert.Empty(t, quiet.items)
	require.Contains(t, pendingReplayOf(t, cursor), "photo.png")

	// 音频同理：只有对应扩展名就绪才动，图片就绪不影响音频。
	audioRoot := t.TempDir()
	writeFile(t, filepath.Join(audioRoot, "voice.mp3"), 20)
	audioCfg := newConfig(t, map[string]interface{}{SettingRootPath: audioRoot})
	audioH := &prerequisiteHandler{reject: map[string]bool{"voice.mp3": true}}
	audioCursor, err := c.FetchFullStream(context.Background(), audioCfg, nil, audioH)
	require.NoError(t, err)
	require.Contains(t, pendingReplayOf(t, audioCursor), "voice.mp3")

	audioOnly := &prerequisiteHandler{reject: map[string]bool{"voice.mp3": true}}
	ctxAudioOnly := datasource.WithPrerequisiteReady(context.Background(), []string{"png"})
	_, err = c.FetchFullStream(ctxAudioOnly, audioCfg, audioCursor, audioOnly)
	require.NoError(t, err)
	assert.Empty(t, audioOnly.items, "只就绪图片扩展名时不应重投音频")
}

// 模型补齐后：下一轮普通增量同步就能把待重放文件补进来，且成功后清标记，
// 不会每轮重复导入。这是与"全库强制重建"相比省下来的那部分成本。
func TestPrerequisiteReadyReplaysAndClears(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "photo.png"), 20)

	c := NewConnector()
	cfg := newConfig(t, map[string]interface{}{SettingRootPath: root})

	rejected := &prerequisiteHandler{reject: map[string]bool{"photo.png": true}}
	cursor, err := c.FetchFullStream(context.Background(), cfg, nil, rejected)
	require.NoError(t, err)
	require.Contains(t, pendingReplayOf(t, cursor), "photo.png")

	// VLM 已配置：同一份内容没有变化，也必须重投一次。
	ok := &prerequisiteHandler{}
	ctx := datasource.WithPrerequisiteReady(context.Background(), []string{"png"})
	cursor, err = c.FetchFullStream(ctx, cfg, cursor, ok)
	require.NoError(t, err)
	require.Len(t, ok.items, 1)
	assert.Equal(t, "photo.png", ok.items[0].LocalPath)
	assert.NotContains(t, pendingReplayOf(t, cursor), "photo.png", "入库成功后必须清掉待重放标记")
	assert.Contains(t, cursor.ConnectorCursor["files"], "photo.png", "成功后要恢复指纹登记")

	// 再下一轮：已经入库，安静通过，不重复导入。
	again := &prerequisiteHandler{}
	cursor, err = c.FetchFullStream(ctx, cfg, cursor, again)
	require.NoError(t, err)
	assert.Empty(t, again.items)
	_ = cursor
}

// 扩展名比对必须大小写/带点无关，否则 ".PNG" 与 "png" 比不出来，
// 待重放会一直等不到就绪状态。
func TestPrerequisiteReadyNormalizesExtension(t *testing.T) {
	ctx := datasource.WithPrerequisiteReady(context.Background(), []string{".PNG", " Mp3 "})
	assert.True(t, datasource.PrerequisiteReady(ctx, "png"))
	assert.True(t, datasource.PrerequisiteReady(ctx, ".PNG"))
	assert.True(t, datasource.PrerequisiteReady(ctx, "mp3"))
	assert.False(t, datasource.PrerequisiteReady(ctx, "pdf"))
	assert.False(t, datasource.PrerequisiteReady(context.Background(), "png"))
}

// 源文件消失后待重放记录要一并清理，否则游标会一直挂着永远等不到的文件。
func TestPrerequisitePendingClearedWhenSourceRemoved(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "photo.png"), 20)

	c := NewConnector()
	cfg := newConfig(t, map[string]interface{}{SettingRootPath: root})

	rejected := &prerequisiteHandler{reject: map[string]bool{"photo.png": true}}
	cursor, err := c.FetchFullStream(context.Background(), cfg, nil, rejected)
	require.NoError(t, err)
	require.Contains(t, pendingReplayOf(t, cursor), "photo.png")

	require.NoError(t, os.Remove(filepath.Join(root, "photo.png")))
	quiet := &prerequisiteHandler{}
	cursor, err = c.FetchFullStream(context.Background(), cfg, cursor, quiet)
	require.NoError(t, err)
	_, still := pendingReplayOf(t, cursor)["photo.png"]
	assert.False(t, still, "源文件消失后应清掉待重放记录")
}
