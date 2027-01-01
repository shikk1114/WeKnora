package localfolder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	// lastCheckpoint 配合 checkpointMinInterval，避免小文件高速扫描时
	// 每个变更批次都整包重写游标。
	lastCheckpoint time.Time
	// 退避窗口内跳过的文件计数与示例，最终并入跳过原因给日志展示。
	retryBackoff int
	retryPaths   []string
	// 因缺前置模型（VLM/ASR）被拒、正在等模型补齐的文件计数与示例（DT-5）。
	// 它们既不算失败也不算已入库，需要在同步结果里单独可见。
	awaitingModel      int
	awaitingModelPaths []string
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
	r := &syncRun{ctx: ctx, cfg: cfg, h: h, cur: cur, seen: map[string]bool{}, unsaved: 1, lastCheckpoint: time.Now()}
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
	r.lastCheckpoint = time.Now()
	return nil
}

func (r *syncRun) mutated() error {
	r.unsaved++
	if r.unsaved >= checkpointEvery || time.Since(r.lastCheckpoint) >= checkpointMinInterval {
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

func (r *syncRun) recordBackoff(rel string) {
	r.retryBackoff++
	recordPath(&r.retryPaths, rel)
}

// recordAwaitingModel 记一次"在等前置模型"，用于同步日志里解释
// "这些图片为什么还没入库"，而不是让用户以为文件被漏掉了。
func (r *syncRun) recordAwaitingModel(rel string) {
	r.awaitingModel++
	recordPath(&r.awaitingModelPaths, rel)
}

// fileExt 返回小写、不带点的扩展名。游标与 service 两侧都用同一口径，
// 避免 ".PNG" 与 "png" 比不出来导致待重放永远等不到模型就绪。
func fileExt(rel string) string {
	return strings.ToLower(strings.TrimPrefix(filepath.Ext(rel), "."))
}

// scan 遍历目录，指纹未变则跳过（并告知 service"这一项是健康的"），
// 变了或新增才登记。
func (r *syncRun) scan() error {
	// 用户显式“强制重建”时忽略指纹与失败退避快路径，让范围内每个文件重新
	// emit 给 service 重解析；Files/FullSyncBaseline 原样保留，删除对账不受影响。
	forceReparse := datasource.ForceReparseEnabled(r.ctx)
	// 上一轮已产出、但后台解析失败的路径：本轮要忽略指纹重新登记（DT-1）。
	retryPaths := datasource.RetryPaths(r.ctx)
	stats, err := r.cfg.walk(r.ctx, func(f fileEntry) error {
		if r.seen[f.Rel] {
			return nil
		}
		r.seen[f.Rel] = true
		stamp := strconv.FormatInt(f.Mod, 10) + ":" + strconv.FormatInt(f.Size, 10)
		// 之前被规则排除、现在重新进入扫描范围：强制 emit 一次，让 service
		// 清掉 excluded 标记并恢复召回；不能因为指纹没变就当成 unchanged。
		if _, wasExcluded := r.cur.Excluded[f.Rel]; wasExcluded {
			delete(r.cur.Excluded, f.Rel)
			r.cur.Files[f.Rel] = ""
		}
		if !forceReparse {
			if fail, ok := r.cur.Failed[f.Rel]; ok && fail.Fingerprint == stamp && time.Now().Before(fail.NextAt) {
				// 同一份内容仍在退避窗口内：不再重复解析，但必须视为"仍在源端"，
				// 否则会被删除对账误判为源文件缺失。
				datasource.RecordUnchangedItem(r.h)
				r.recordBackoff(f.Rel)
				return nil
			}
			if retryPaths[f.Rel] {
				// 后台解析失败过的文件：清掉指纹，本轮重新产出一遍，让知识记录从
				// failed 重新排进解析队列。上面的失败退避判断已经拦在最前面，
				// 坏文件不会因为这里被每轮硬重试。
				delete(r.cur.Files, f.Rel)
			}
			// [local-folder] 二开（DT-5）：因缺前置模型（图片缺 VLM、音频缺 ASR）
			// 被拒的文件。模型就绪才重投，否则保持"待重放"、不重复发注定被拒的请求。
			if _, pending := r.cur.PendingReplay[f.Rel]; pending {
				if datasource.PrerequisiteReady(r.ctx, fileExt(f.Rel)) {
					// 模型已补齐：忽略指纹重投一次，成功入库后由下方统一清理标记。
					delete(r.cur.Files, f.Rel)
				} else {
					datasource.RecordUnchangedItem(r.h)
					r.recordAwaitingModel(f.Rel)
					return nil
				}
			}
			if r.cur.Files[f.Rel] == stamp {
				datasource.RecordUnchangedItem(r.h)
				return nil
			}
		}
		if err := r.emit(buildItem(f)); err != nil {
			if errors.Is(err, datasource.ErrPrerequisiteSkipped) {
				// 前置模型缺失：不推进指纹、不计失败，只留待重放标记。
				return r.markPrerequisitePending(f, stamp)
			}
			if errors.Is(err, datasource.ErrItemIngestFailed) {
				// 单个文件解析失败：不推进它的指纹，下一轮按退避时间重试。
				return r.markFailed(f, stamp)
			}
			return err
		}
		r.cur.Files[f.Rel] = stamp
		delete(r.cur.Failed, f.Rel)
		delete(r.cur.Excluded, f.Rel)
		delete(r.cur.PendingReplay, f.Rel)
		return r.mutated()
	})
	r.stats = stats
	r.stats.RetryBackoff = r.retryBackoff
	r.stats.RetryBackoffPaths = r.retryPaths
	r.stats.AwaitingModel = r.awaitingModel
	r.stats.AwaitingModelPaths = r.awaitingModelPaths
	r.cur.Warnings = scanWarnings(stats)
	r.cur.SkipReasons = scanSkipReasons(stats)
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
		if stats.RootUnreadable {
			msg += "；根目录不可读，本轮跳过全部删除对账"
		} else if len(stats.UnreadableDirs) > 0 {
			msg += fmt.Sprintf("；其中 %d 个子目录不可枚举，本轮只跳过这些子树的删除对账，其他目录照常对账",
				len(stats.UnreadableDirs))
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

// scanSkipReasons 把扫描统计转成结构化跳过原因。它只描述"为什么没入库"，
// 不改变同步状态：不支持格式、隐藏文件、排除规则都是用户预期内的过滤，
// 不应该让每一轮都显示"部分成功"。
func scanSkipReasons(stats scanStats) []types.SyncSkipReason {
	var out []types.SyncSkipReason
	add := func(key string, count int, samples []string) {
		if count > 0 {
			out = append(out, types.SyncSkipReason{Key: key, Count: count, Samples: samples})
		}
	}
	add("unsupported", stats.Unsupported, stats.UnsupportedPaths)
	add("too_large", stats.TooLarge, stats.TooLargePaths)
	add("empty", stats.Empty, stats.EmptyPaths)
	add("hidden", stats.Hidden, stats.HiddenPaths)
	add("excluded", stats.IgnoredDirs+stats.ExcludedFiles, stats.IgnoredPaths)
	add("link", stats.Links, stats.LinkPaths)
	add("too_deep", stats.TooDeep, stats.DeepPaths)
	add("unreadable", stats.Unreadable, stats.UnreadablePaths)
	add("path_too_long", stats.PathTooLong, stats.TooLongPaths)
	add("retry_backoff", stats.RetryBackoff, stats.RetryBackoffPaths)
	add("awaiting_model", stats.AwaitingModel, stats.AwaitingModelPaths)
	return out
}

// unreadablePath 判断旧游标里的文件是否位于本轮无法枚举的范围。
// 目录前缀用 "/" 边界，避免 "a" 误伤 "ab/file.md"。
func (r *syncRun) unreadablePath(p string) bool {
	for _, f := range r.stats.UnreadableFiles {
		if p == f {
			return true
		}
	}
	for _, d := range r.stats.UnreadableDirs {
		if d == "" || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

// markFailed 记录失败次数与下次重试时间；内容发生变化时下一轮立即重试，
// 同内容则等退避窗口到期。新文件也保留失败记录，避免每轮重新解析。
func (r *syncRun) markFailed(f fileEntry, stamp string) error {
	state := r.cur.Failed[f.Rel]
	state.Attempts++
	state.Fingerprint = stamp
	state.NextAt = time.Now().Add(failureRetryDelay(state.Attempts))
	r.cur.Failed[f.Rel] = state
	if _, known := r.cur.Files[f.Rel]; known {
		// 已登记过的文件失败后清空指纹，避免下一轮被当成"内容未变"而跳过。
		r.cur.Files[f.Rel] = ""
	}
	return r.mutated()
}

// markPrerequisitePending 记录"因缺前置模型被拒"（DT-5）。
//
// 与 markFailed 的区别：解析失败要退避、要计入失败；前置模型缺失是纯配置问题，
// 用户补上 VLM/ASR 后同一份内容立刻就能入库，所以这里既不推进指纹（否则永远
// 走不到重投），也不写退避（否则模型配好还要白等半小时），只留一条待重放标记。
// 重投时机由 scan 依据 datasource.PrerequisiteReady 判定。
func (r *syncRun) markPrerequisitePending(f fileEntry, stamp string) error {
	if r.cur.PendingReplay[f.Rel] == stamp && r.cur.Files[f.Rel] == "" {
		// 已经是"待重放 + 未登记指纹"的稳定状态，无需重复落盘。
		return nil
	}
	r.cur.PendingReplay[f.Rel] = stamp
	delete(r.cur.Files, f.Rel)
	return r.mutated()
}

func buildItem(f fileEntry) types.FetchedItem {	mod := time.Unix(0, f.Mod).UTC()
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
// [local-folder] 二开：只有根目录本身读不动时才整轮跳过删除判定；
// 单个子目录无权限时，仅隔离该子树，其他目录照常对账。
// 否则一个 ACL 异常目录会让整棵树里已删除的文件永远不被标记。
func (r *syncRun) reconcile() error {
	if r.stats.RootUnreadable {
		return nil
	}
	if r.cur.Excluded == nil {
		r.cur.Excluded = make(map[string]string)
	}
	missing := map[string]bool{}
	for _, files := range []map[string]string{r.cur.Files, r.cur.FullSyncBaseline} {
		for p := range files {
			if !r.seen[p] && !r.unreadablePath(p) {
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
		abs := filepath.Join(r.cfg.root, filepath.FromSlash(p))
		info, statErr := os.Stat(abs)
		if statErr == nil {
			if reason := r.cfg.exclusionReason(p, info); reason != "" {
				stamp := fileStamp(info)
				if r.cur.Excluded[p] == stamp {
					// 同一份文件、同一个规则结果，已经通知过 service，不重复写。
					continue
				}
				item := types.FetchedItem{
					ExternalID:      p,
					Title:           pathBase(p),
					FileName:        pathBase(p),
					LocalPath:       p,
					Excluded:        true,
					ExclusionReason: reason,
					Metadata: map[string]string{
						"channel":          types.ChannelLocalFolder,
						"source_type":      types.ConnectorTypeLocalFolder,
						"local_path":       p,
						"exclusion_reason": reason,
					},
				}
				if err := r.emit(item); err != nil {
					return err
				}
				r.cur.Excluded[p] = stamp
				if err := r.mutated(); err != nil {
					return err
				}
				continue
			}
			// 文件还在、当前规则也没挡：本轮没看到很可能是扫描瞬时异常，
			// 不能判成“源文件缺失”。保留旧行，等下一轮再确认。
			continue
		}
		if !os.IsNotExist(statErr) {
			// 权限/占用等非“不存在”错误同样不可信，保留。
			continue
		}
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
		delete(r.cur.Failed, p)
		delete(r.cur.Excluded, p)
		if err := r.mutated(); err != nil {
			return err
		}
	}
	// 源文件已经消失的失败记录没有保留意义；不可读范围内则保留，
	// 等权限恢复后继续按原退避节奏重试。
	for p := range r.cur.Failed {
		if !r.seen[p] && !r.unreadablePath(p) {
			delete(r.cur.Failed, p)
		}
	}
	// 源文件已经消失的"待重放"记录同理：文件都不在了，模型补齐也没东西可重投。
	for p := range r.cur.PendingReplay {
		if !r.seen[p] && !r.unreadablePath(p) {
			delete(r.cur.PendingReplay, p)
		}
	}

	// [local-folder] 二开：本轮"存在但被隐藏"的文件也要落到「已排除」。
	// 场景：文件先被删（判 missing、并从游标 Files 移除），之后从回收站还原
	// 又带上隐藏属性 —— 它既不在 Files 里（无从判 missing），扫描也看不到
	// （隐藏被跳过），只有扫描期记下的 HiddenStamps 能证明"它回来了"。
	// 不补这一步，文档会永久停在「源文件已删除」。
	for p, stamp := range r.stats.HiddenStamps {
		if r.cur.Excluded[p] == stamp {
			continue
		}
		item := types.FetchedItem{
			ExternalID:      p,
			Title:           pathBase(p),
			FileName:        pathBase(p),
			LocalPath:       p,
			Excluded:        true,
			ExclusionReason: "excluded_hidden",
			Metadata: map[string]string{
				"channel":          types.ChannelLocalFolder,
				"source_type":      types.ConnectorTypeLocalFolder,
				"local_path":       p,
				"exclusion_reason": "excluded_hidden",
			},
		}
		if err := r.emit(item); err != nil {
			return err
		}
		r.cur.Excluded[p] = stamp
		// 隐藏文件不属于可检索集合，游标里也不该留成"已登记"，
		// 否则下一轮会被当成缺失。
		delete(r.cur.Files, p)
		delete(r.cur.FullSyncBaseline, p)
		if err := r.mutated(); err != nil {
			return err
		}
	}
	// 本轮对账结束：基线只是本轮的临时快照，可以丢掉；
	// Files 已由扫描重建，保留它下一轮才能继续按指纹跳过未变化文件。
	r.cur.FullSync, r.cur.FullSyncBaseline = false, nil
	return r.checkpoint()
}
