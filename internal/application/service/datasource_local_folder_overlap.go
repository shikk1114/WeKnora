package service

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	werrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// [local-folder] 二开：同一个租户下不允许两个本地目录数据源绑定的根目录互相包含。
// 重叠会让同一文件被两个知识库各自入库、各自判定删除，语义无法收敛。
func (s *DataSourceService) checkLocalFolderRootOverlap(ctx context.Context, ds *types.DataSource) error {
	if ds == nil || ds.Type != types.ConnectorTypeLocalFolder || ds.TenantID == 0 {
		return nil
	}
	root := localFolderRootPath(ds)
	if root == "" {
		return nil
	}
	lister, ok := s.dsRepo.(interfaces.LocalFolderRootLister)
	if !ok {
		return nil
	}
	others, err := lister.FindLocalFolderByTenant(ctx, ds.TenantID)
	if err != nil {
		return err
	}
	for _, other := range others {
		if other == nil || other.ID == ds.ID {
			continue
		}
		otherRoot := localFolderRootPath(other)
		if otherRoot == "" {
			continue
		}
		if localFolderRootsOverlap(root, otherRoot) {
			return werrors.NewBadRequestError(fmt.Sprintf(
				"该目录与数据源「%s」的绑定范围重叠（%s）。同一租户下本地目录数据源不能互相包含，请换一个独立目录或使用排除规则缩小范围",
				other.Name, otherRoot))
		}
	}
	return nil
}

// localFolderRootsOverlap 判断两个绝对路径是否存在包含关系（含完全相同）。
// Windows 大小写不敏感，macOS/Linux 保持原样；分隔符统一成 '/' 便于比较。
func localFolderRootsOverlap(a, b string) bool {
	na := normalizeLocalFolderRoot(a)
	nb := normalizeLocalFolderRoot(b)
	if na == "" || nb == "" {
		return false
	}
	if na == nb {
		return true
	}
	return strings.HasPrefix(na, nb) || strings.HasPrefix(nb, na)
}

func normalizeLocalFolderRoot(p string) string {
	if p == "" {
		return ""
	}
	p = strings.TrimSpace(p)
	p = filepath.Clean(p)
	p = filepath.ToSlash(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p
}
