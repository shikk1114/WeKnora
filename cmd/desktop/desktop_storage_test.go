package main

import (
	"os"
	"path/filepath"
	"testing"
)

// withHome 把 home 指到临时目录：configureDesktopStorage 用 os.UserHomeDir 定位
// 统一数据根，测试必须隔离，否则会动到真机上的 ~/.weknora。
func withHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("USERPROFILE", dir)
	t.Setenv("HOME", dir)
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// 默认路径必须落在 ~/.weknora/data，与 files 同根（DK-3 的核心断言）。
func TestConfigureDesktopStoragePinsDatabaseUnderHome(t *testing.T) {
	home := t.TempDir()
	withHome(t, home)
	t.Setenv("DB_PATH", "")

	configureDesktopStorage("")

	got := os.Getenv("DB_PATH")
	want := filepath.Join(home, ".weknora", "data", "weknora.db")
	if filepath.Clean(got) != filepath.Clean(want) {
		t.Fatalf("DB_PATH = %q, want %q", got, want)
	}
	// 目录必须已建好，否则 sqlite 首次打开会因父目录缺失失败。
	if info, err := os.Stat(filepath.Dir(got)); err != nil || !info.IsDir() {
		t.Fatalf("data dir not created: %v", err)
	}
}

// 显式绝对 DB_PATH 是"自选库位置"的逃生口，必须原样保留且不做迁移。
func TestConfigureDesktopStorageKeepsAbsoluteDBPath(t *testing.T) {
	home := t.TempDir()
	withHome(t, home)
	custom := filepath.Join(t.TempDir(), "custom", "my.db")
	t.Setenv("DB_PATH", custom)

	configureDesktopStorage("")

	if got := os.Getenv("DB_PATH"); got != custom {
		t.Fatalf("DB_PATH = %q, want %q (absolute override must win)", got, custom)
	}
	if _, err := os.Stat(filepath.Join(home, ".weknora", "data")); err == nil {
		t.Fatalf("override must not touch %s", filepath.Join(home, ".weknora", "data"))
	}
}

// 旧库要连 WAL 一起复制，且源文件保留（安装目录里的旧库由用户决定何时删）。
func TestMigrateDesktopDataCopyCopiesDatabaseAndKeepsSource(t *testing.T) {
	legacy := t.TempDir()
	target := filepath.Join(t.TempDir(), "data")
	mustWrite(t, filepath.Join(legacy, "weknora.db"), "db-main")
	mustWrite(t, filepath.Join(legacy, "weknora.db-wal"), "db-wal")

	migrateDesktopDataCopy([]string{legacy}, target)

	for name, want := range map[string]string{"weknora.db": "db-main", "weknora.db-wal": "db-wal"} {
		got, err := os.ReadFile(filepath.Join(target, name))
		if err != nil {
			t.Fatalf("%s not copied: %v", name, err)
		}
		if string(got) != want {
			t.Fatalf("%s content = %q, want %q", name, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(legacy, "weknora.db")); err != nil {
		t.Fatalf("legacy db must be kept, got %v", err)
	}
}

// 目标位置已有库时绝不覆盖：用户可能已经在统一位置写过更新数据。
func TestMigrateDesktopDataCopyDoesNotOverwriteExistingTarget(t *testing.T) {
	legacy := t.TempDir()
	target := filepath.Join(t.TempDir(), "data")
	mustWrite(t, filepath.Join(legacy, "weknora.db"), "legacy")
	mustWrite(t, filepath.Join(target, "weknora.db"), "current")

	migrateDesktopDataCopy([]string{legacy}, target)

	got, err := os.ReadFile(filepath.Join(target, "weknora.db"))
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(got) != "current" {
		t.Fatalf("target db overwritten: %q", got)
	}
}

// Windows/Linux 的旧位置是"可执行文件所在目录/data"，必须进候选，否则升级后旧库找不回来。
func TestDesktopLegacyDataDirsIncludesExecutableDir(t *testing.T) {
	home := t.TempDir()
	exeDir := filepath.Join(t.TempDir(), "WeKnora Lite")
	exe := filepath.Join(exeDir, "WeKnora Lite.exe")

	dirs := desktopLegacyDataDirs(exe, home)

	want := filepath.Clean(filepath.Join(exeDir, "data"))
	for _, dir := range dirs {
		if filepath.Clean(dir) == want {
			return
		}
	}
	t.Fatalf("legacy dirs %v missing %q", dirs, want)
}
