//go:build darwin

package trash

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Move 把文件移入 ~/.Trash。目标重名时加时间戳后缀，避免覆盖已存在的同名文件。
func Move(path string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home dir: %w", err)
	}
	dstDir := filepath.Join(home, ".Trash")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return fmt.Errorf("ensure trash dir: %w", err)
	}
	base := filepath.Base(path)
	dst := filepath.Join(dstDir, base)
	if _, err := os.Stat(dst); err == nil {
		dst = filepath.Join(dstDir, fmt.Sprintf("%s-%d%s", trimExt(base), time.Now().Unix(), filepath.Ext(base)))
	}
	if err := os.Rename(path, dst); err != nil {
		return fmt.Errorf("move to trash: %w", err)
	}
	return nil
}

func trimExt(name string) string {
	ext := filepath.Ext(name)
	return name[:len(name)-len(ext)]
}
