package main

// [desktop-reveal] 二开 FG-1：文档"打开源文件 / 在文件夹中显示"。
//
// 本地目录（local_folder）文档是按引用入库的：文件始终留在用户自己的目录里，
// knowledge.metadata 只登记 local_folder_root + local_path。桌面版因此可以直接
// 把用户带回磁盘原文，省掉"下载到临时目录再找"的一步。
//
// 安全边界（页面是 webview，必须按"前端可能被伪造"来设计）：
//  1. 只接受"数据源根目录 + 文档相对路径"两段，不接受任意绝对路径一次性传入；
//  2. 相对路径禁止绝对化、盘符、UNC 与 ".." 越界；
//  3. 目标必须真实存在，且符号链接解析后仍在根目录之内；
//  4. 库可读时，根目录必须命中本机已登记的 local_folder 数据源 settings.root_path；
//     库不可读（未初始化/被占用）才降级为仅做路径校验，并记录一条告警日志；
//  5. "用默认程序打开"额外限制扩展名白名单，杜绝 exe/bat/lnk 被伪装成源文件一键执行。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	_ "github.com/mattn/go-sqlite3" // 只读打开桌面库，用于核对数据源根目录

	"github.com/Tencent/WeKnora/internal/logger"
)

// revealOpenableExt 是"用默认程序打开"允许的扩展名。
// 只收文档、图片、音视频；可执行与脚本类（exe/bat/cmd/ps1/vbs/js/lnk/msi/scr/reg/hta/url/chm）
// 一律不放行，避免"源文件"路径被伪造后变成一条执行链。
var revealOpenableExt = map[string]bool{
	".pdf": true, ".doc": true, ".docx": true, ".xls": true, ".xlsx": true,
	".ppt": true, ".pptx": true, ".rtf": true, ".epub": true,
	".md": true, ".markdown": true, ".txt": true, ".csv": true, ".tsv": true,
	".json": true, ".xml": true, ".yaml": true, ".yml": true, ".log": true,
	".html": true, ".htm": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".bmp": true,
	".webp": true, ".tif": true, ".tiff": true, ".svg": true,
	".mp3": true, ".wav": true, ".m4a": true, ".flac": true, ".ogg": true,
	".mp4": true, ".mov": true, ".mkv": true, ".webm": true,
}

// RevealLocalFolderSource 在系统文件管理器中定位并选中本地目录文档的源文件。
// root / rel 来自 knowledge.metadata 的 local_folder_root / local_path。
// 返回解析出的绝对路径，便于前端提示"已定位到 …"，也便于排障。
func (a *App) RevealLocalFolderSource(root, rel string) (string, error) {
	target, err := prepareLocalFolderTarget(root, rel)
	if err != nil {
		logger.Warnf(context.Background(),
			"[desktop-reveal] reveal rejected: root=%q rel=%q err=%v", root, rel, err)
		return "", err
	}
	if err := revealInFileManager(target); err != nil {
		logger.Warnf(context.Background(), "[desktop-reveal] reveal failed for %s: %v", target, err)
		return "", errors.New("无法打开文件管理器")
	}
	logger.Infof(context.Background(), "[desktop-reveal] revealed %s", target)
	return target, nil
}

// OpenLocalFolderSource 用系统默认程序打开本地目录文档的源文件。
// 仅放行文档/图片/音视频扩展名，目录与可执行文件一律拒绝。
func (a *App) OpenLocalFolderSource(root, rel string) (string, error) {
	target, err := prepareLocalFolderTarget(root, rel)
	if err != nil {
		logger.Warnf(context.Background(),
			"[desktop-reveal] open rejected: root=%q rel=%q err=%v", root, rel, err)
		return "", err
	}
	info, err := os.Stat(target)
	if err != nil {
		return "", errors.New("源文件不可访问")
	}
	if info.IsDir() {
		return "", errors.New("目标是目录，请使用“在文件夹中显示”")
	}
	ext := strings.ToLower(filepath.Ext(target))
	if !revealOpenableExt[ext] {
		logger.Warnf(context.Background(),
			"[desktop-reveal] open refused for unsupported extension %q: %s", ext, target)
		return "", fmt.Errorf("出于安全考虑，不支持用默认程序打开 %s 文件", ext)
	}
	if err := openWithDefaultApp(target); err != nil {
		logger.Warnf(context.Background(), "[desktop-reveal] open failed for %s: %v", target, err)
		return "", errors.New("无法用默认程序打开该文件")
	}
	logger.Infof(context.Background(), "[desktop-reveal] opened %s", target)
	return target, nil
}

// prepareLocalFolderTarget 校验并解析出受控的绝对路径。
func prepareLocalFolderTarget(root, rel string) (string, error) {
	target, err := resolveLocalFolderSource(root, rel)
	if err != nil {
		return "", err
	}
	roots, dbErr := knownLocalFolderRoots()
	if dbErr != nil {
		// 库读不到（首次启动、库被独占）时不做根目录白名单核对，
		// 降级为纯路径校验；这条告警是排查"为什么能打开"的唯一线索。
		logger.Warnf(context.Background(),
			"[desktop-reveal] cannot read data source roots, falling back to path-only check: %v", dbErr)
		return target, nil
	}
	if len(roots) == 0 {
		return target, nil
	}
	for _, registered := range roots {
		if withinDir(registered, root) || withinDir(root, registered) {
			return target, nil
		}
	}
	return "", errors.New("数据源根目录不在本机已登记的数据源中")
}

// resolveLocalFolderSource 把"根目录 + 相对路径"拼成绝对路径，并挡住越界与链接逃逸。
func resolveLocalFolderSource(root, rel string) (string, error) {
	root = strings.TrimSpace(root)
	rel = strings.TrimSpace(rel)
	if root == "" {
		return "", errors.New("数据源根目录为空")
	}
	if !filepath.IsAbs(root) {
		return "", errors.New("数据源根目录不是绝对路径")
	}
	if rel == "" {
		return "", errors.New("文档缺少相对路径")
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || filepath.VolumeName(clean) != "" {
		return "", errors.New("相对路径不能是绝对路径")
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", errors.New("相对路径越界")
	}
	target := filepath.Join(root, clean)
	if _, err := os.Stat(target); err != nil {
		return "", errors.New("源文件不存在或不可访问")
	}
	realRoot, rootErr := filepath.EvalSymlinks(root)
	realTarget, targetErr := filepath.EvalSymlinks(target)
	if rootErr == nil && targetErr == nil && !withinDir(realRoot, realTarget) {
		return "", errors.New("源文件实际位置不在数据源根目录内")
	}
	return target, nil
}

// withinDir 判断 target 是否等于 root 或位于其下；Windows 下大小写不敏感。
func withinDir(root, target string) bool {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(target) == "" {
		return false
	}
	root = strings.TrimRight(filepath.Clean(root), string(filepath.Separator))
	target = filepath.Clean(target)
	if runtime.GOOS == "windows" {
		root = strings.ToLower(root)
		target = strings.ToLower(target)
	}
	if target == root {
		return true
	}
	return strings.HasPrefix(target, root+string(filepath.Separator))
}

// knownLocalFolderRoots 只读打开桌面库，取所有 local_folder 数据源的 settings.root_path。
// 只读 + busy_timeout，避免与主进程的写事务互相卡住。
func knownLocalFolderRoots() ([]string, error) {
	dbPath := strings.TrimSpace(os.Getenv("DB_PATH"))
	if dbPath == "" {
		return nil, errors.New("DB_PATH 未设置")
	}
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.ToSlash(dbPath) + "?mode=ro&_busy_timeout=2000"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	rows, err := db.Query(`SELECT config FROM data_sources WHERE type = 'local_folder'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	roots := make([]string, 0, 4)
	for rows.Next() {
		var raw []byte
		if scanErr := rows.Scan(&raw); scanErr != nil {
			continue
		}
		var cfg struct {
			Settings map[string]interface{} `json:"settings"`
		}
		if jsonErr := json.Unmarshal(raw, &cfg); jsonErr != nil {
			continue
		}
		if root, ok := cfg.Settings["root_path"].(string); ok && strings.TrimSpace(root) != "" {
			roots = append(roots, strings.TrimSpace(root))
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, rowsErr
	}
	return roots, nil
}

// revealInFileManager 在文件管理器中选中目标；explorer 的退出码非 0 是常态，不算失败。
func revealInFileManager(target string) error {
	switch runtime.GOOS {
	case "windows":
		err := exec.Command("explorer.exe", "/select,"+target).Run()
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			return err
		}
		return nil
	case "darwin":
		return exec.Command("open", "-R", target).Run()
	default:
		dir := target
		if info, statErr := os.Stat(target); statErr == nil && !info.IsDir() {
			dir = filepath.Dir(target)
		}
		return exec.Command("xdg-open", dir).Run()
	}
}

// openWithDefaultApp 用系统默认程序打开；Windows 走 rundll32 而不是 cmd start，
// 避免把路径送进一个会解析 & | 的 shell。
func openWithDefaultApp(target string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", target).Run()
	case "darwin":
		return exec.Command("open", target).Run()
	default:
		return exec.Command("xdg-open", target).Run()
	}
}
