package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// DK-5：旧密钥目录（%APPDATA%\WeKnora Lite）会被卸载脚本整目录删掉，
// 密钥必须迁到业务数据根下的 keys。这里锁住三条行为：
// 复制而非移动、绝不覆盖新位置、新位置不可用时退回旧位置。

func TestMigrateDesktopKeysCopiesAndKeepsLegacy(t *testing.T) {
	legacy := t.TempDir()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "aes.key"), []byte("k1"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "jwt.key"), []byte("k2"), 0o600))
	// 旧目录里还躺着非密钥文件，迁移不能顺手搬走。
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "prefs.json"), []byte("{}"), 0o600))

	copied := migrateDesktopKeys(dir, legacy)
	require.ElementsMatch(t, []string{"aes.key", "jwt.key"}, copied)

	got, err := os.ReadFile(filepath.Join(dir, "aes.key"))
	require.NoError(t, err)
	require.Equal(t, "k1", string(got))

	// 旧文件必须留着：回退到不带本修复的旧版本时，它仍要能读到同一把钥匙。
	_, err = os.Stat(filepath.Join(legacy, "aes.key"))
	require.NoError(t, err, "legacy key must be kept for rollback")
	_, err = os.Stat(filepath.Join(dir, "prefs.json"))
	require.True(t, os.IsNotExist(err), "non-key files must not be migrated")
}

func TestMigrateDesktopKeysNeverOverwritesTarget(t *testing.T) {
	legacy := t.TempDir()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "aes.key"), []byte("legacy-key"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "aes.key"), []byte("current-key"), 0o600))

	require.Empty(t, migrateDesktopKeys(dir, legacy), "已存在的密钥不允许被旧位置覆盖")

	got, err := os.ReadFile(filepath.Join(dir, "aes.key"))
	require.NoError(t, err)
	require.Equal(t, "current-key", string(got))
}

func TestResolveDesktopKeyDirUsesBusinessRootAndMigrates(t *testing.T) {
	home := t.TempDir()
	cfg := t.TempDir()
	// [windows] 二开：os.UserHomeDir() 读 USERPROFILE，os.UserConfigDir() 读 AppData，
	// 两者都要隔离，否则会动到真机上的 ~/.weknora 与 %APPDATA%。
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", cfg)

	legacy := filepath.Join(cfg, desktopLegacyDirName)
	require.NoError(t, os.MkdirAll(legacy, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "aes.key"), []byte("legacy-aes"), 0o600))

	dir, err := resolveDesktopKeyDir()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, ".weknora", desktopKeysDirName), dir)

	got, err := os.ReadFile(filepath.Join(dir, "aes.key"))
	require.NoError(t, err)
	require.Equal(t, "legacy-aes", string(got), "首次启动必须复用旧库的钥匙，不能新生成")
}

func TestResolveDesktopKeyDirMintsNothingOnFirstInstall(t *testing.T) {
	home := t.TempDir()
	cfg := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", cfg)

	dir, err := resolveDesktopKeyDir()
	require.NoError(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries, "迁移只复制，不该在没有旧密钥时凭空造文件")
}
