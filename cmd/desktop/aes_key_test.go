package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/utils"
)

func TestDesktopAESKeyCreatesOnceAndReuses(t *testing.T) {
	dir := t.TempDir()
	first, err := desktopAESKey(dir)
	require.NoError(t, err)
	// 32 字节原始密钥的 base64.RawURLEncoding 长度；utils.GetAESKey 按这个形式解得回来。
	require.Len(t, first, 43)

	second, err := desktopAESKey(dir)
	require.NoError(t, err)
	require.Equal(t, first, second, "第二次启动必须复用已落盘的密钥，不能重新生成")

	info, err := os.Stat(filepath.Join(dir, "aes.key"))
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		// Windows 的 os.Stat 不映射 ACL，0600 只对 POSIX 有意义。
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestEnsureDesktopAESKeyRespectsExplicitValue(t *testing.T) {
	explicit := "0123456789abcdef0123456789abcdef"
	t.Setenv("SYSTEM_AES_KEY", explicit)

	require.NoError(t, ensureDesktopAESKey())
	require.Equal(t, explicit, os.Getenv("SYSTEM_AES_KEY"), "已配置的密钥绝不能被替换")
}

func TestEnsureDesktopAESKeyLeavesInvalidValueForStartupValidation(t *testing.T) {
	t.Setenv("SYSTEM_AES_KEY", "too-short")

	// 设置了但解不出 32 字节：这里不能悄悄换新钥匙，否则旧密文永久作废。
	require.NoError(t, ensureDesktopAESKey())
	require.Equal(t, "too-short", os.Getenv("SYSTEM_AES_KEY"))
}

func TestEnsureDesktopAESKeyInDirExportsGeneratedKey(t *testing.T) {
	t.Setenv("SYSTEM_AES_KEY", "")
	dir := t.TempDir()

	require.NoError(t, ensureDesktopAESKeyInDir(dir))
	value := os.Getenv("SYSTEM_AES_KEY")
	require.Len(t, value, 43)

	// 注入的密钥必须能被 utils.GetAESKey 认成 32 字节，否则加密静默失效。
	require.Len(t, utils.GetAESKey(), 32)
}

func TestEnsureDesktopAESKeyInDirReusesExistingFile(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "aes.key"),
		[]byte("persisted-key-value-0123456789abcdef"), 0o600))
	t.Setenv("SYSTEM_AES_KEY", "")

	require.NoError(t, ensureDesktopAESKeyInDir(dir))
	require.Equal(t, "persisted-key-value-0123456789abcdef", os.Getenv("SYSTEM_AES_KEY"))
}
