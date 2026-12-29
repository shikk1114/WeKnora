package localfolder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Tencent/WeKnora/internal/datasource"
)

// 内置硬忽略文件：Office 临时锁文件、系统缩略图缓存。
// 它们要么解析必然失败，要么是二进制噪声，任何配置下都不入库。
var builtinIgnoredFiles = map[string]bool{
	"thumbs.db": true, "desktop.ini": true, ".ds_store": true,
}

var builtinFilePatterns = []string{"~$*", ".~lock.*"}

// scanStats 记录本次扫描的过滤明细，用于同步日志与"预览"统计。
type scanStats struct {
	Scanned       int // 实际读到的目录项
	Files         int // 进入同步范围的文件
	Hidden        int // 点开头或系统隐藏属性
	IgnoredDirs   int // 内置/用户排除的文件夹
	ExcludedFiles int // 内置忽略文件或用户排除模式命中的文件
	Links         int // 符号链接、目录联接、快捷方式
	TooDeep       int // 超过扫描深度上限的目录
	Unsupported   int // 扩展名不在可解析范围内
	TooLarge      int // 超过单文件上限
	Empty         int // 空文件
	RetryBackoff  int // 上次失败、尚未到重试时间的文件
	// AwaitingModel 是"因缺前置模型被拒、正在等模型补齐"的文件数（DT-5）。
	// 它不是失败，也不重试，所以单独计数：让用户看到"这几张图在等 VLM 配置"。
	AwaitingModel int
	Unreadable    int // 无权限读取的目录或文件
	PathTooLong   int // 路径超过系统上限，系统直接拒绝访问
	// RootUnreadable 表示根目录本身读不动。此时整棵树的"未出现"都不可信，
	// 删除对账必须整轮跳过；子目录读不动只隔离该子树。
	RootUnreadable bool
	// UnreadableDirs / UnreadableFiles 不是展示样本，而是删除对账的排除范围：
	// 子目录无法枚举时，不能把它下面未见的旧文件判成"源文件缺失"。
	UnreadableDirs  []string
	UnreadableFiles []string
	// 失败样本：日志里给出具体路径，用户才知道该去修哪一个目录，而不是只看到计数。
	UnreadablePaths   []string
	TooLongPaths      []string
	HiddenPaths       []string
	IgnoredPaths      []string
	LinkPaths         []string
	DeepPaths         []string
	UnsupportedPaths  []string
	TooLargePaths     []string
	EmptyPaths        []string
	RetryBackoffPaths []string
	// AwaitingModelPaths 同上，给出具体是哪些文件在等模型配置。
	AwaitingModelPaths []string
	// HiddenStamps 记录本轮"磁盘上有、但带隐藏属性被跳过"的文件及其指纹。
	// 只用于对账：文件从"被删除"恢复成"存在但隐藏"时，它早已不在游标的
	// Files 里，若只靠"上一轮登记过却没扫到"这类推断，永远发现不了它回来了。
	HiddenStamps map[string]string
}

const maxReportedPaths = 3

func recordPath(list *[]string, rel string) {
	if len(*list) >= maxReportedPaths || rel == "" {
		return
	}
	*list = append(*list, rel)
}

type fileEntry struct {
	Rel  string // 相对根目录、'/' 分隔
	Abs  string
	Name string
	Size int64
	Mod  int64 // UnixNano，供指纹使用
}

// walk 深度优先遍历选中的范围，对每个进入范围的文件调用 fn。
// 采用显式栈而非递归：目录层级不可控，递归有爆栈风险。
func (c config) walk(ctx context.Context, fn func(fileEntry) error) (scanStats, error) {
	var stats scanStats
	roots := c.roots
	if len(roots) == 0 {
		roots = []string{""}
	}
	type pending struct {
		rel   string
		depth int
		// underHidden 表示该目录本身或它的某一级父目录带隐藏属性。
		// 隐藏目录仍要枚举（否则里面"已删除后还原"的文件永远发现不了，
		// 文档会永久停在「源文件已删除」），但其中内容一律按隐藏处理：
		// 只登记指纹、不进入检索。
		underHidden bool
	}
	for _, rootRel := range roots {
		if err := ctx.Err(); err != nil {
			return stats, errors.Join(datasource.ErrSyncCanceled, err)
		}
		startAbs := c.root
		if rootRel != "" {
			startAbs = filepath.Join(c.root, filepath.FromSlash(rootRel))
		}
		info, err := os.Stat(startAbs)
		if err != nil {
			if os.IsNotExist(err) {
				return stats, fmt.Errorf("%w: 选中的文件夹已不存在：%s", datasource.ErrResourceNotFound, rootRel)
			}
			return stats, fmt.Errorf("%w: 无法访问 %s: %v", datasource.ErrFetchFailed, rootRel, err)
		}
		if !info.IsDir() {
			// 用户直接选中了单个文件。
			stats.Scanned++
			switch {
			case isHiddenAttr(startAbs):
				stats.Hidden++
				recordPath(&stats.HiddenPaths, rootRel)
				if stats.HiddenStamps == nil {
					stats.HiddenStamps = make(map[string]string)
				}
				stats.HiddenStamps[rootRel] = fileStamp(info)
			case !c.includes(info.Name()):
				stats.Unsupported++
				recordPath(&stats.UnsupportedPaths, rootRel)
			case info.Size() == 0:
				stats.Empty++
				recordPath(&stats.EmptyPaths, rootRel)
			case c.limit > 0 && info.Size() > c.limit:
				stats.TooLarge++
				recordPath(&stats.TooLargePaths, rootRel)
			default:
				stats.Files++
				if err := fn(fileEntry{
					Rel: rootRel, Abs: startAbs, Name: info.Name(),
					Size: info.Size(), Mod: info.ModTime().UnixNano(),
				}); err != nil {
					return stats, err
				}
			}
			continue
		}

		rootHidden := isHiddenAttr(startAbs)
		if rootHidden {
			stats.Hidden++
			recordPath(&stats.HiddenPaths, rootRel)
		}
		stack := []pending{{rel: rootRel, depth: 0, underHidden: rootHidden}}
		for len(stack) > 0 {
			if err := ctx.Err(); err != nil {
				return stats, errors.Join(datasource.ErrSyncCanceled, err)
			}
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if cur.depth > maxScanDepth {
				stats.TooDeep++
				recordPath(&stats.DeepPaths, cur.rel)
				continue
			}
			dirAbs := c.root
			if cur.rel != "" {
				dirAbs = filepath.Join(c.root, filepath.FromSlash(cur.rel))
			}
			entries, err := os.ReadDir(dirAbs)
			if err != nil {
				if os.IsPermission(err) {
					stats.Unreadable++
					stats.UnreadableDirs = append(stats.UnreadableDirs, cur.rel)
					if cur.rel == "" {
						stats.RootUnreadable = true
					}
					recordPath(&stats.UnreadablePaths, cur.rel)
					continue
				}
				if isPathTooLongErr(err) {
					// 路径超过系统上限（Windows 默认 260 字符且未开启长路径）。
					// 明确计数并带上路径，避免用户以为"文件丢了"。
					stats.PathTooLong++
					recordPath(&stats.TooLongPaths, cur.rel)
					continue
				}
				if os.IsNotExist(err) {
					// 扫描途中目录被删：交给后续 reconcile 按"文件消失"处理。
					continue
				}
				return stats, fmt.Errorf("%w: 读取目录失败 %s: %v", datasource.ErrFetchFailed, cur.rel, err)
			}
			// 逆序压栈，保证按文件名正序遍历。
			for i := len(entries) - 1; i >= 0; i-- {
				entry := entries[i]
				stats.Scanned++
				if c.maxEntries > 0 && stats.Scanned > c.maxEntries {
					return stats, fmt.Errorf("%w: 已扫描 %d 项，超过本轮上限 %d；请提高设置中的“扫描条目上限”，或排除无关子目录后重试",
						datasource.ErrInvalidConfig, stats.Scanned, c.maxEntries)
				}
				name := entry.Name()
				rel := name
				if cur.rel != "" {
					rel = cur.rel + "/" + name
				}
				abs := filepath.Join(dirAbs, name)

				if strings.HasPrefix(name, ".") {
					stats.Hidden++
					recordPath(&stats.HiddenPaths, rel)
					continue
				}
				info, err := entry.Info()
				if err != nil {
					if isPathTooLongErr(err) {
						stats.PathTooLong++
						recordPath(&stats.TooLongPaths, rel)
					} else {
						stats.Unreadable++
						stats.UnreadableFiles = append(stats.UnreadableFiles, rel)
						recordPath(&stats.UnreadablePaths, rel)
					}
					continue
				}
				// 符号链接 / 目录联接 / 快捷方式一律不跟随：
				// 跟随会跨越绑定范围，还可能形成环（套娃）。
				if isLink(abs, info) {
					stats.Links++
					recordPath(&stats.LinkPaths, rel)
					continue
				}
				if entry.IsDir() {
					// 用户显式排除的文件夹整棵跳过：无论是否隐藏都不检索。
					if c.ignoreDir(rel) {
						stats.IgnoredDirs++
						recordPath(&stats.IgnoredPaths, rel)
						continue
					}
					dirHidden := cur.underHidden || isHiddenAttr(abs)
					if dirHidden {
						stats.Hidden++
						recordPath(&stats.HiddenPaths, rel)
					}
					// 隐藏目录仍然枚举（内容全部按隐藏处理），
					// 这样"文件先被删、随后随隐藏目录一起还原"能被重新发现。
					stack = append(stack, pending{rel: rel, depth: cur.depth + 1, underHidden: dirHidden})
					continue
				}
				// 文件：自身隐藏或整条父链隐藏，都只记指纹、不进检索范围。
				if cur.underHidden || isHiddenAttr(abs) {
					stats.Hidden++
					recordPath(&stats.HiddenPaths, rel)
					if stats.HiddenStamps == nil {
						stats.HiddenStamps = make(map[string]string)
					}
					stats.HiddenStamps[rel] = fileStamp(info)
					continue
				}
				base := strings.ToLower(name)
				if builtinIgnoredFiles[base] || c.matchBuiltin(base) {
					stats.ExcludedFiles++
					recordPath(&stats.IgnoredPaths, rel)
					continue
				}
				if c.matchPattern(rel, base) {
					stats.ExcludedFiles++
					recordPath(&stats.IgnoredPaths, rel)
					continue
				}
				if !c.includes(name) {
					stats.Unsupported++
					recordPath(&stats.UnsupportedPaths, rel)
					continue
				}
				if info.Size() == 0 {
					stats.Empty++
					recordPath(&stats.EmptyPaths, rel)
					continue
				}
				if c.limit > 0 && info.Size() > c.limit {
					stats.TooLarge++
					recordPath(&stats.TooLargePaths, rel)
					continue
				}
				stats.Files++
				if err := fn(fileEntry{
					Rel: rel, Abs: abs, Name: name,
					Size: info.Size(), Mod: info.ModTime().UnixNano(),
				}); err != nil {
					return stats, err
				}
			}
		}
	}
	return stats, nil
}

func (c config) matchBuiltin(base string) bool {
	for _, p := range builtinFilePatterns {
		if ok, _ := filepath.Match(p, base); ok {
			return true
		}
	}
	return false
}

// isLink 判定符号链接与 Windows 目录联接。
// [local-folder] 二开：Windows 上目录联接（junction）不会带 ModeSymlink，
// 用 EvalSymlinks 也会报"找不到路径"，只有 Readlink 能识别，故二者并用。
func isLink(abs string, info os.FileInfo) bool {
	if info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	if _, err := os.Readlink(abs); err == nil {
		return true
	}
	return false
}
