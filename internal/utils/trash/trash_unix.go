//go:build !windows && !darwin

package trash

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// Move 按 freedesktop.org 回收站规范把文件移入 ~/.local/share/Trash。
func Move(path string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home dir: %w", err)
	}
	filesDir := filepath.Join(home, ".local", "share", "Trash", "files")
	infoDir := filepath.Join(home, ".local", "share", "Trash", "info")
	if err := os.MkdirAll(filesDir, 0o755); err != nil {
		return fmt.Errorf("ensure trash files dir: %w", err)
	}
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return fmt.Errorf("ensure trash info dir: %w", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve absolute path: %w", err)
	}
	base := filepath.Base(abs)
	name := base
	if _, err := os.Stat(filepath.Join(filesDir, name)); err == nil {
		name = fmt.Sprintf("%s-%d%s", trimExt(base), time.Now().Unix(), filepath.Ext(base))
	}
	info := fmt.Sprintf("[Trash Info]\nPath=%s\nDeletionDate=%s\n",
		url.PathEscape(abs), time.Now().Format("2006-01-02T15:04:05"))
	if err := os.WriteFile(filepath.Join(infoDir, name+".trashinfo"), []byte(info), 0o644); err != nil {
		return fmt.Errorf("write trash info: %w", err)
	}
	if err := os.Rename(abs, filepath.Join(filesDir, name)); err != nil {
		return fmt.Errorf("move to trash: %w", err)
	}
	return nil
}

func trimExt(name string) string {
	ext := filepath.Ext(name)
	return name[:len(name)-len(ext)]
}
