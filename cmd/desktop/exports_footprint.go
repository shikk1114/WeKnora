package main

// HY-3（二开）：孤儿切图的「可观测」而不是「自动删」。
//
// 背景：~/.weknora/data/files/<tenant>/exports 是租户级的切图命名空间，
// 解析文档时抽出的内嵌图（docx 里的图片、PDF 页图等）都落在这里，
// 由 chunk_images.file_path 引用。文档被删除、重建索引、知识库重解析后，
// 旧的切图没有任何东西引用，但也没有回收路径 —— 只增不减。
// 2026-12-29 实测：files 下 225 个文件，其中 191 张 exports 切图在库里 0 引用。
//
// 为什么本批不做自动删除：exports 是租户级目录，文件名带 uuid、与知识库无归属关系，
// 仅凭「库里没有引用」也不能证明可以删（重解析中断、导出进行中、备份待还原都可能仍在用）。
// 误删的代价是不可恢复的业务数据，而收益只是磁盘空间 —— 不值得在没定清理判据前动刀。
//
// 所以这里只做一件事：启动时量一下这块占了多少文件、多少字节，写一行日志。
// 有了这条曲线，才能判断它是「一次性的历史残留」还是「每次解析都在涨」，
// 再决定是加 TTL 清理、还是随文档删除回收，或者干脆不动。
// 清理动作本身仍是一次性人工操作（见总账 HY-3）。

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/Tencent/WeKnora/internal/logger"
)

// exportsFootprint 是 exports 切图的占地快照。
type exportsFootprint struct {
	Tenants int   // 含 exports 子目录的租户目录数
	Files   int   // 切图文件数
	Bytes   int64 // 切图总字节数
}

// scanDesktopExports 只读扫描 <filesRoot>/<tenant>/exports，不做任何写操作。
// 目录不存在、权限不足一律当作「没有」，不阻断启动。
func scanDesktopExports(filesRoot string) exportsFootprint {
	var fp exportsFootprint
	tenants, err := os.ReadDir(filesRoot)
	if err != nil {
		return fp
	}
	for _, tenant := range tenants {
		if !tenant.IsDir() {
			continue
		}
		exportsDir := filepath.Join(filesRoot, tenant.Name(), "exports")
		info, statErr := os.Stat(exportsDir)
		if statErr != nil || !info.IsDir() {
			continue
		}
		fp.Tenants++
		_ = filepath.WalkDir(exportsDir, func(_ string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil // 单个文件读不到就跳过，不影响整体统计
			}
			fileInfo, infoErr := d.Info()
			if infoErr != nil {
				return nil
			}
			fp.Files++
			fp.Bytes += fileInfo.Size()
			return nil
		})
	}
	return fp
}

// logDesktopExportsFootprint 在启动时记一行 exports 占地，供判断是否需要清理。
// 统计为 0 时不打日志，避免干净安装多出一行噪音。
func logDesktopExportsFootprint(filesRoot string) {
	fp := scanDesktopExports(filesRoot)
	if fp.Files == 0 {
		return
	}
	logger.Infof(context.Background(),
		"Desktop exports footprint: %d file(s), %.1f MB under %s (%d tenant dir(s)); orphan cleanup stays manual",
		fp.Files, float64(fp.Bytes)/(1024*1024), filesRoot, fp.Tenants)
}
