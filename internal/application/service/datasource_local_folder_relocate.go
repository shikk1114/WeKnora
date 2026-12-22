package service

// [local-folder] 二开：本地目录的"位置变化"识别（改名、移动、移动+改名、整目录移动）。
//
// 背景：磁盘是唯一事实源。文件内容没变、只是位置变了时，索引、切片、向量都可以
// 原样沿用，只需要把文档行的路径与元数据改指向新位置——不重解析、不重嵌入。
//
// 旧实现只处理"同一父目录内改名"，且重绑后又调了一次 Reparse，等于没省下解析。
// 本文件把识别范围扩到跨目录移动与整目录移动（目录移动会按文件逐个命中），
// 并在重绑后跳过重解析：分片里不含路径/文件名，引用展示走文档行的 title/file_name，
// 因此改路径列不会让引用指错（已核对 chunker 与检索链路）。
//
// 证据分级（全部要求：同数据源、同知识库、同大小、旧路径已消失、候选唯一）：
//   - 同名 + mtime 纳秒一致              → 强证据（移动、整目录移动、目录改名）
//   - 改名 + mtime 一致 + 内容指纹一致    → 强证据（移动+改名），指纹在登记时写入
//   - 大小写改名（路径折叠后相同）        → 单独处理，允许旧路径 stat 成功
// 任何一项不满足或候选不唯一，都退化为"删 + 新建"，宁可重解析也不猜错文档。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"golang.org/x/text/unicode/norm"
)

const (
	// 内容指纹只读文件首尾各 4KB，避免为 20GB 目录做全量哈希；
	// 配合大小与 mtime，足以识别"同一份文件被改名"。
	localFolderFingerprintWindow = 4 * 1024
	// 重绑打分：同名命中 3 分，改名但指纹命中 2 分。只有唯一最高分才承接。
	localFolderScoreSameName    = 3
	localFolderScoreFingerprint = 2
)

// localFolderPathKey 把相对路径归一成可比较的键：
//   - Unicode NFC：macOS 上 Finder 可能把中文/带音标文件名写成 NFD，
//     直接按字节比较会误判成"旧文件消失、新文件出现"。
//   - 大小写折叠：Windows / macOS 文件系统大小写不敏感，`Foo.docx` 与 `foo.docx`
//     指向同一份文件，不折叠会退化成删 + 建。
func localFolderPathKey(rel string) string {
	key := norm.NFC.String(strings.ReplaceAll(rel, "\\", "/"))
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		key = strings.ToLower(key)
	}
	return key
}

// localFolderContentFingerprint 计算首尾 4KB + 大小的 SHA-256 前 16 字节。
// 只用于"同一份文件"的辅助判定，不作为去重键。
func localFolderContentFingerprint(root, rel string) (string, error) {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(rel) == "" {
		return "", errors.New("empty root or relative path")
	}
	abs := filepath.Join(root, filepath.FromSlash(rel))
	f, err := os.Open(abs)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d:", info.Size())
	head := make([]byte, localFolderFingerprintWindow)
	n, readErr := io.ReadFull(f, head)
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		return "", readErr
	}
	_, _ = h.Write(head[:n])
	if info.Size() > localFolderFingerprintWindow {
		tail := make([]byte, localFolderFingerprintWindow)
		offset := info.Size() - localFolderFingerprintWindow
		tn, tailErr := f.ReadAt(tail, offset)
		if tailErr != nil && !errors.Is(tailErr, io.EOF) {
			return "", tailErr
		}
		_, _ = h.Write(tail[:tn])
	}
	return hex.EncodeToString(h.Sum(nil))[:32], nil
}

// localFolderFileExists 判断旧路径是否仍在磁盘上。
// 返回 (exists, unknown)：权限不足等非"不存在"的错误视为 unknown，不参与判断。
func localFolderFileExists(root, rel string) (bool, bool) {
	_, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	if err == nil {
		return true, false
	}
	if os.IsNotExist(err) {
		return false, false
	}
	return false, true
}

// localFolderRelocationCandidate 是一条参与"位置变化"比对的旧文档行。
type localFolderRelocationCandidate struct {
	row    *types.Knowledge
	meta   map[string]interface{}
	oldRel string
	score  int
}

// adoptLocalFolderRelocation 识别"同一份文件换了位置"并重绑文档行。
// 命中返回 true；不命中返回 false，由调用方按新文件登记。
func (s *DataSourceService) adoptLocalFolderRelocation(
	ctx context.Context, ds *types.DataSource, item *types.FetchedItem, metadata map[string]string,
) (bool, error) {
	if s.knowledgeService == nil || s.knowledgeService.GetRepository() == nil ||
		ds == nil || item == nil || item.LocalPath == "" || item.LocalSize <= 0 ||
		item.LocalModTime.IsZero() {
		return false, nil
	}
	root := localFolderRootPath(ds)
	if root == "" {
		return false, nil
	}
	repo := s.knowledgeService.GetRepository()
	// 同大小是硬条件，先把候选压到很小的集合（同目录多份同大小文档是常态）。
	candidates, err := repo.FindLocalFolderByRootAndSize(ctx, ds.TenantID, ds.KnowledgeBaseID, root, item.LocalSize)
	if err != nil {
		return false, fmt.Errorf("look up relocation candidates: %w", err)
	}
	newKey := localFolderPathKey(item.LocalPath)
	newMod := strconv.FormatInt(item.LocalModTime.UnixNano(), 10)
	newBase := localFolderBaseKey(item.FileName)
	newExt := localFolderExtKey(item.FileName)
	if newBase == "" {
		newBase = localFolderBaseKey(path.Base(item.LocalPath))
	}
	if newExt == "" {
		newExt = localFolderExtKey(path.Base(item.LocalPath))
	}

	// 改名场景需要内容指纹；只在确有"改名候选"时才算，避免每个文件都读盘。
	var newFingerprint string
	var newFingerprintErr error
	fingerprintLoaded := false

	var best []localFolderRelocationCandidate
	bestScore := 0
	for _, cand := range candidates {
		if cand == nil || cand.ID == "" {
			continue
		}
		oldDSID, oldRel, parseErr := filesvc.ParseLocalFolderPath(cand.FilePath)
		if parseErr != nil || oldDSID != ds.ID || oldRel == "" {
			continue
		}
		oldKey := localFolderPathKey(oldRel)
		if oldKey == newKey {
			// 折叠后同一路径：只可能是大小写改名。旧路径在大小写不敏感系统上
			// stat 仍会成功，这里不能要求"旧路径消失"。
			if !localFolderCaseOnlyRename(oldRel, item.LocalPath) {
				continue
			}
		} else {
			exists, unknown := localFolderFileExists(root, oldRel)
			if unknown || exists {
				// 旧文件仍在：它是另一份文件，不是这次移动的来源。
				continue
			}
		}
		meta := map[string]interface{}{}
		if len(cand.Metadata) > 0 {
			_ = json.Unmarshal(cand.Metadata, &meta)
		}
		if ext, _ := meta["external_id"].(string); ext == "" || ext != oldRel {
			continue
		}
		// mtime 是硬证据：改名/移动都不改 mtime；缺指纹的旧行不参与猜。
		if mod, _ := meta[types.MetaKeyLocalFolderModified].(string); mod == "" || mod != newMod {
			continue
		}
		score := 0
		if oldKey == newKey || sameLocalFolderName(oldRel, item.LocalPath) {
			// 同名（含整目录移动：目录变了、文件名没变）→ 强证据。
			score = localFolderScoreSameName
		} else if sameLocalFolderExt(oldRel, newExt) {
			// 改名：要求内容指纹一致；旧行没有指纹时放弃，退化为删 + 新建。
			oldFP, _ := meta[types.MetaKeyLocalFolderContentFP].(string)
			if oldFP == "" {
				continue
			}
			if !fingerprintLoaded {
				newFingerprint, newFingerprintErr = localFolderContentFingerprint(root, item.LocalPath)
				fingerprintLoaded = true
			}
			if newFingerprintErr != nil || newFingerprint == "" || newFingerprint != oldFP {
				continue
			}
			score = localFolderScoreFingerprint
		}
		if score == 0 {
			continue
		}
		if score > bestScore {
			bestScore = score
			best = best[:0]
			best = append(best, localFolderRelocationCandidate{row: cand, meta: meta, oldRel: oldRel, score: score})
			continue
		}
		if score == bestScore {
			best = append(best, localFolderRelocationCandidate{row: cand, meta: meta, oldRel: oldRel, score: score})
		}
	}
	if len(best) == 0 {
		return false, nil
	}
	if len(best) > 1 {
		// 多个候选证据相同（例如同大小同 mtime 的两份副本）：不猜。
		logger.Infof(ctx,
			"[local-folder] skip relocation for %s: %d candidates with equal evidence",
			item.LocalPath, len(best))
		return false, nil
	}
	return s.rebindLocalFolderRow(ctx, ds, best[0], item, metadata, root, newBase, newExt)
}

// rebindLocalFolderRow 把旧行改指向新路径。只改列与元数据，不重解析。
func (s *DataSourceService) rebindLocalFolderRow(
	ctx context.Context, ds *types.DataSource, cand localFolderRelocationCandidate,
	item *types.FetchedItem, metadata map[string]string, root, newBase, newExt string,
) (bool, error) {
	if cand.row == nil {
		return false, nil
	}
	newPath, err := filesvc.BuildLocalFolderPath(ds.ID, item.LocalPath)
	if err != nil {
		return false, fmt.Errorf("build relocated local path: %w", err)
	}
	merged := cand.meta
	for k, v := range metadata {
		merged[k] = v
	}
	wasMissing := merged[types.MetaKeyLocalFolderSourceMissing] != nil
	delete(merged, types.MetaKeyLocalFolderSourceMissing)
	wasMissing = wasMissing || merged[types.MetaKeyLocalFolderExcluded] != nil
	delete(merged, types.MetaKeyLocalFolderExcluded)
	delete(merged, "local_folder_excluded_reason")
	wasMissing = wasMissing || merged[types.MetaKeyLocalFolderUnbound] != nil
	delete(merged, types.MetaKeyLocalFolderUnbound)
	merged[types.MetaKeyLocalFolderRoot] = root
	merged[types.MetaKeyLocalFolderModified] = strconv.FormatInt(item.LocalModTime.UnixNano(), 10)
	if fp, fpErr := localFolderContentFingerprint(root, item.LocalPath); fpErr == nil && fp != "" {
		merged[types.MetaKeyLocalFolderContentFP] = fp
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return false, fmt.Errorf("marshal relocated metadata: %w", err)
	}
	newDir := path.Dir(item.LocalPath)
	folderPath := ""
	if newDir != "." && newDir != "/" {
		folderPath = types.NormalizeKnowledgeFolderPath(newDir)
	}
	title := item.FileName
	if title == "" {
		title = newBase + newExt
	}
	columns := map[string]interface{}{
		"file_path":   newPath,
		"file_hash":   calculateStr(newPath),
		"file_size":   item.LocalSize,
		"title":       title,
		"file_name":   item.FileName,
		"file_type":   getFileType(item.FileName),
		"folder_path": folderPath,
		"metadata":    types.JSON(raw),
		"updated_at":  time.Now(),
	}
	if wasMissing {
		columns["enable_status"] = "enabled"
	}
	if err := s.knowledgeService.GetRepository().UpdateKnowledgeColumns(ctx, cand.row.ID, columns); err != nil {
		return false, fmt.Errorf("re-point relocated local file: %w", err)
	}
	logger.Infof(ctx,
		"[local-folder] relocated %s: %s -> %s (score=%d, reparse skipped)",
		cand.row.ID, cand.oldRel, item.LocalPath, cand.score)
	s.sweepStaleSubtree(ctx, ds, item)
	return true, nil
}

// localFolderCaseOnlyRename 判断新旧相对路径是否只是大小写 / Unicode 归一化不同。
// 大小写不敏感的文件系统上，旧路径 stat 仍会成功，因此不能要求"旧路径消失"。
func localFolderCaseOnlyRename(oldRel, newRel string) bool {
	if oldRel == newRel {
		return false
	}
	return localFolderPathKey(oldRel) == localFolderPathKey(newRel)
}

// sameLocalFolderName 比较两条相对路径的文件名是否相同（大小写按平台折叠）。
func sameLocalFolderName(oldRel, newRel string) bool {
	oldBase := localFolderBaseKey(path.Base(oldRel)) + localFolderExtKey(path.Base(oldRel))
	newBase := localFolderBaseKey(path.Base(newRel)) + localFolderExtKey(path.Base(newRel))
	return oldBase != "" && oldBase == newBase
}

func sameLocalFolderExt(oldRel, newExt string) bool {
	oldExt := localFolderExtKey(path.Base(oldRel))
	return oldExt != "" && newExt != "" && oldExt == newExt
}

func localFolderBaseKey(name string) string {
	name = norm.NFC.String(strings.TrimSpace(name))
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		name = strings.ToLower(name)
	}
	ext := path.Ext(name)
	return strings.TrimSuffix(name, ext)
}

func localFolderExtKey(name string) string {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(name)))
	return ext
}
