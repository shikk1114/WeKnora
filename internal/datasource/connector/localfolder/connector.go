package localfolder

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
)

var (
	_ datasource.Connector                     = (*Connector)(nil)
	_ datasource.FullStreamingConnector        = (*Connector)(nil)
	_ datasource.ItemFailureIsolatingConnector = (*Connector)(nil)
)

// Connector 不持有任何跨请求状态：目录信息全部来自 data_sources.config.settings。
type Connector struct{}

func NewConnector() *Connector { return &Connector{} }

func (*Connector) Type() string { return types.ConnectorTypeLocalFolder }

// IsolatesItemIngestFailures 表示每个文件都有独立指纹：
// 某个文件解析失败不应阻断其余文件，下一轮同步会重试它。
func (*Connector) IsolatesItemIngestFailures() bool { return true }

// Validate 只做轻量确认：目录存在、是文件夹、可读一层，不遍历整棵树。
// 绑定动作应该秒回；真正的全量扫描交给首次同步。
func (*Connector) Validate(ctx context.Context, ds *types.DataSourceConfig) error {
	cfg, err := parseConfig(ds)
	if err != nil {
		return err
	}
	// 读一层目录即可确认权限；不递归，避免校验动作本身耗时。
	if _, err := os.ReadDir(cfg.root); err != nil {
		if os.IsPermission(err) {
			return fmt.Errorf("%w: 没有读取该目录的权限：%s", datasource.ErrInvalidConfig, cfg.root)
		}
		return fmt.Errorf("%w: 无法读取目录 %s: %v", datasource.ErrInvalidConfig, cfg.root, err)
	}
	for _, root := range cfg.roots {
		abs := filepath.Join(cfg.root, filepath.FromSlash(root))
		if _, err := os.Stat(abs); err != nil {
			return fmt.Errorf("%w: 选中的子文件夹不存在：%s", datasource.ErrResourceNotFound, root)
		}
	}
	return nil
}

// ListResources 列出某一层的子目录与可解析文件，供前端"选择范围"逐步展开。
// 与同步过滤保持同一套硬忽略（隐藏目录、依赖目录、符号链接），
// 但不受用户的扩展名黑白名单影响——否则改一次过滤规则就得先保存才能浏览。
func (*Connector) ListResources(
	ctx context.Context, ds *types.DataSourceConfig, parentID string,
) ([]types.Resource, error) {
	cfg, err := parseConfig(ds)
	if err != nil {
		return nil, err
	}
	rel, err := normalizeRel(parentID)
	if err != nil {
		return nil, err
	}
	abs := cfg.root
	if rel != "" {
		abs = filepath.Join(cfg.root, filepath.FromSlash(rel))
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: 文件夹已不存在：%s", datasource.ErrResourceNotFound, rel)
		}
		return nil, fmt.Errorf("%w: 读取目录失败：%v", datasource.ErrFetchFailed, err)
	}
	out := make([]types.Resource, 0, len(entries))
	for _, entry := range entries {
		if ctx.Err() != nil {
			return nil, datasource.ErrSyncCanceled
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		childRel := name
		if rel != "" {
			childRel = rel + "/" + name
		}
		info, err := entry.Info()
		if err != nil || isLink(filepath.Join(abs, name), info) || isHiddenAttr(filepath.Join(abs, name)) {
			continue
		}
		if entry.IsDir() {
			if cfg.ignoreDir(childRel) {
				continue
			}
			out = append(out, types.Resource{
				ExternalID: childRel, Name: name, Type: "directory",
				ParentID: rel, HasChildren: true, ModifiedAt: info.ModTime(),
			})
			continue
		}
		// 文件只列出"系统能解析"的扩展名，避免用户选了注定失败的文件。
		if !utils.IsSupportedImportExtension(strings.ToLower(filepath.Ext(name))) {
			continue
		}
		out = append(out, types.Resource{
			ExternalID: childRel, Name: name, Type: "file",
			ParentID: rel, ModifiedAt: info.ModTime(),
			Metadata: map[string]interface{}{"size": info.Size()},
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type == "directory"
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// ResolveResourceAncestors 由路径本身推出需要展开的祖先，无需再访问磁盘。
func (*Connector) ResolveResourceAncestors(
	_ context.Context, _ *types.DataSourceConfig, ids []string,
) ([]string, error) {
	seen := map[string]bool{}
	for _, id := range ids {
		p, err := normalizeRel(id)
		if err != nil {
			continue
		}
		for p != "" {
			p = relDir(p)
			if p != "" {
				seen[p] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

// collector 把流式结果收成切片，供 FetchAll / FetchIncremental 使用。
type collector struct{ items []types.FetchedItem }

func (h *collector) Emit(_ context.Context, item types.FetchedItem) error {
	h.items = append(h.items, item)
	return nil
}

func (*collector) Checkpoint(context.Context, *types.SyncCursor) error { return nil }

// FetchAll 全量同步选中范围（不带删除基线）。
func (c *Connector) FetchAll(
	ctx context.Context, ds *types.DataSourceConfig, ids []string,
) ([]types.FetchedItem, error) {
	if ds == nil {
		return nil, datasource.ErrInvalidConfig
	}
	configCopy := *ds
	configCopy.ResourceIDs = ids
	items, _, err := c.FetchIncremental(ctx, &configCopy, nil)
	return items, err
}

// FetchIncremental 基于旧游标只产出新增与变更的文件，以及已消失的文件。
func (c *Connector) FetchIncremental(
	ctx context.Context, ds *types.DataSourceConfig, old *types.SyncCursor,
) ([]types.FetchedItem, *types.SyncCursor, error) {
	h := &collector{}
	next, err := c.FetchStream(ctx, ds, old, h)
	return h.items, next, err
}

// FetchStream 边扫边登记，每 50 个变更落一次检查点：
// 大目录中途超时也能从断点续，不必从头再来。
func (c *Connector) FetchStream(
	ctx context.Context, ds *types.DataSourceConfig, old *types.SyncCursor, h datasource.StreamHandler,
) (*types.SyncCursor, error) {
	return c.runSync(ctx, ds, old, h, false)
}

// FetchFullStream 强制全量重扫，但保留旧清单作为删除比对基线。
func (c *Connector) FetchFullStream(
	ctx context.Context, ds *types.DataSourceConfig, old *types.SyncCursor, h datasource.StreamHandler,
) (*types.SyncCursor, error) {
	return c.runSync(ctx, ds, old, h, true)
}
