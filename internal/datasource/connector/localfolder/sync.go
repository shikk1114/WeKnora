package localfolder

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
)

type syncRun struct {
	ctx     context.Context
	cfg     config
	h       datasource.StreamHandler
	cur     cursor
	seen    map[string]bool
	unsaved int
	stats   scanStats
}

func (*Connector) runSync(
	ctx context.Context, ds *types.DataSourceConfig, old *types.SyncCursor,
	h datasource.StreamHandler, full bool,
) (*types.SyncCursor, error) {
	cfg, err := parseConfig(ds)
	if err != nil {
		return nil, err
	}
	cur, err := prepareCursor(old, cfg.scope(), full)
	if err != nil {
		return nil, err
	}
	r := &syncRun{ctx: ctx, cfg: cfg, h: h, cur: cur, seen: map[string]bool{}, unsaved: 1}
	if err := r.scan(); err != nil {
		return nil, err
	}
	if err := r.reconcile(); err != nil {
		return nil, err
	}
	return r.cur.toSyncCursor(), nil
}

func (r *syncRun) canceledOr(err error) error {
	if r.ctx.Err() != nil {
		return errors.Join(datasource.ErrSyncCanceled, r.ctx.Err())
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(datasource.ErrSyncCanceled, err)
	}
	return err
}

func (r *syncRun) checkpoint() error {
	if err := r.canceledOr(nil); err != nil {
		return err
	}
	if err := r.h.Checkpoint(r.ctx, r.cur.toSyncCursor()); err != nil {
		return r.canceledOr(err)
	}
	r.unsaved = 0
	return nil
}

func (r *syncRun) mutated() error {
	r.unsaved++
	if r.unsaved >= checkpointEvery {
		return r.checkpoint()
	}
	return nil
}

func (r *syncRun) emit(item types.FetchedItem) error {
	if err := r.canceledOr(nil); err != nil {
		return err
	}
	return r.canceledOr(r.h.Emit(r.ctx, item))
}

// scan 遍历目录，指纹未变则跳过（并告知 service"这一项是健康的"），
// 变了或新增才登记。
func (r *syncRun) scan() error {
	stats, err := r.cfg.walk(r.ctx, func(f fileEntry) error {
		if r.seen[f.Rel] {
			return nil
		}
		r.seen[f.Rel] = true
		stamp := strconv.FormatInt(f.Mod, 10) + ":" + strconv.FormatInt(f.Size, 10)
		if r.cur.Files[f.Rel] == stamp {
			datasource.RecordUnchangedItem(r.h)
			return nil
		}
		if err := r.emit(buildItem(f)); err != nil {
			if errors.Is(err, datasource.ErrItemIngestFailed) {
				// 单个文件解析失败：不推进它的指纹，下一轮自动重试。
				return r.markFailed(f.Rel)
			}
			return err
		}
		r.cur.Files[f.Rel] = stamp
		return r.mutated()
	})
	r.stats = stats
	r.cur.Warnings = scanWarnings(stats)
	return err
}

// scanWarnings 把"跳过但没有导致同步失败"的扫描情况转成可读提示。
func scanWarnings(stats scanStats) []string {
	var out []string
	if stats.Unreadable > 0 {
		msg := fmt.Sprintf("有 %d 处目录或文件无读取权限，已跳过", stats.Unreadable)
		if len(stats.UnreadablePaths) > 0 {
			msg += "（例：" + strings.Join(stats.UnreadablePaths, "、") + "）"
		}
		out = append(out, msg)
	}
	if stats.PathTooLong > 0 {
		msg := fmt.Sprintf("有 %d 个路径超过系统长度上限，已跳过", stats.PathTooLong)
		if len(stats.TooLongPaths) > 0 {
			msg += "（例：" + strings.Join(stats.TooLongPaths, "、") + "）"
		}
		out = append(out, msg)
	}
	return out
}

// markFailed 把失败文件在游标里置空，使其在下一轮被当作"需要重试"。
// 从未登记成功过的新文件不必占位，避免游标里堆积无效路径。
func (r *syncRun) markFailed(rel string) error {
	_, known := r.cur.Files[rel]
	_, baseline := r.cur.FullSyncBaseline[rel]
	if known || baseline {
		r.cur.Files[rel] = ""
		return r.mutated()
	}
	return nil
}

func buildItem(f fileEntry) types.FetchedItem {
	mod := time.Unix(0, f.Mod).UTC()
	return types.FetchedItem{
		ExternalID:       f.Rel,
		Title:            f.Name,
		FileName:         f.Name,
		LocalPath:        f.Rel,
		LocalSize:        f.Size,
		LocalModTime:     mod,
		UpdatedAt:        mod,
		SourceResourceID: relDir(f.Rel),
		Metadata: map[string]string{
			// channel 决定知识库里显示的来源标签。
			"channel":     types.ChannelLocalFolder,
			"source_type": types.ConnectorTypeLocalFolder,
			"local_path":  f.Rel,
			"local_size":  strconv.FormatInt(f.Size, 10),
			// 改名后 mtime 不变，同步层据此把新路径认回旧记录，而不是新增一条。
			types.MetaKeyLocalFolderModified: strconv.FormatInt(f.Mod, 10),
		},
	}
}

// reconcile 产出"已消失文件"的删除项。
//
// [local-folder] 二开：只要本轮有目录读不动（Unreadable>0），就完全跳过删除判定。
// 网盘掉线、移动硬盘拔出、权限临时变化都会表现为"文件不见了"，
// 此时若照常判定删除，会把整库文档误标失效。
func (r *syncRun) reconcile() error {
	if r.stats.Unreadable > 0 {
		return nil
	}
	missing := map[string]bool{}
	for _, files := range []map[string]string{r.cur.Files, r.cur.FullSyncBaseline} {
		for p := range files {
			if !r.seen[p] {
				missing[p] = true
			}
		}
	}
	paths := make([]string, 0, len(missing))
	for p := range missing {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	if len(paths) > 0 && r.unsaved > 0 {
		if err := r.checkpoint(); err != nil {
			return err
		}
	}
	for _, p := range paths {
		item := types.FetchedItem{
			ExternalID: p,
			Title:      pathBase(p),
			FileName:   pathBase(p),
			// 带上 LocalPath，service 才能区分"本地源文件消失"与"用户删掉了选中范围"，
			// 前者按"失效但不删索引"处理。
			LocalPath: p,
			IsDeleted: true,
			Metadata: map[string]string{
				"channel":     types.ChannelLocalFolder,
				"source_type": types.ConnectorTypeLocalFolder,
				"local_path":  p,
			},
		}
		if err := r.emit(item); err != nil {
			return err
		}
		delete(r.cur.Files, p)
		delete(r.cur.FullSyncBaseline, p)
		if err := r.mutated(); err != nil {
			return err
		}
	}
	r.cur.FullSync, r.cur.FullSyncBaseline = false, nil
	return r.checkpoint()
}
