package main

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/stretchr/testify/require"
)

func TestDesktopSigningKeyKeepsExistingAESHMAC(t *testing.T) {
	dir := t.TempDir()
	aes := "abcdefghijklmnopqrstuvwxyz123456"
	t.Setenv("SYSTEM_SIGNING_KEY", "")
	t.Setenv("JWT_SECRET", "weknora-jwt-secret")
	t.Setenv("SYSTEM_AES_KEY", aes)
	require.Equal(t, aes, string(utils.SystemHMACKey()))
	require.NoError(t, ensureDesktopSigningKeyInDir(dir))
	require.Equal(t, aes, string(utils.SystemHMACKey()))
	_, err := os.Stat(filepath.Join(dir, "signing.key"))
	require.True(t, os.IsNotExist(err), "the AES key must not be copied into signing.key")
	require.NotEqual(t, aes, os.Getenv("JWT_SECRET"))
	require.GreaterOrEqual(t, len(os.Getenv("JWT_SECRET")), 32)
}

// LoadUploadTransport 决定前端把 multipart 发到哪个 host：默认 direct（直连
// 内嵌端口，正文完整），只有显式写成 proxy 才回到会被 WebView2 丢掉 body 的
// 旧路径（B8/UP-1）。未知取值一律按 direct 处理——配置写错不该静默退回坏路径。
func TestLoadUploadTransportDefaultsToDirect(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	require.Equal(t, "direct", LoadUploadTransport())

	require.NoError(t, saveDesktopPrefs(desktopPrefs{UploadTransport: "  PROXY  "}))
	require.Equal(t, "proxy", LoadUploadTransport())

	require.NoError(t, saveDesktopPrefs(desktopPrefs{UploadTransport: "whatever"}))
	require.Equal(t, "direct", LoadUploadTransport())
}

func TestDesktopLocalFilesDir(t *testing.T) {
	require.Equal(t, filepath.Join("/Users/dev", ".weknora", "data", "files"), desktopLocalFilesDir("/Users/dev"))
}

func TestUseDesktopFilesDirReplacesDockerDefault(t *testing.T) {
	require.True(t, useDesktopFilesDir(""))
	require.True(t, useDesktopFilesDir("/data/files"))
	require.True(t, useDesktopFilesDir("./data/files"))
	// [windows] 二开：相对路径一律接管（由桌面版改写为 ~/.weknora/data/files）。
	require.True(t, useDesktopFilesDir(filepath.Join("custom", "files")))
	// 绝对路径视为用户显式选择，保持不动；用 TempDir 构造平台无关的绝对路径，
	// 避免写死 "/Users/dev/..." 这类在 Windows 上不被 IsAbs 认可的 Unix 路径。
	require.False(t, useDesktopFilesDir(t.TempDir()))
}

func TestConfigureDesktopFileStorageUsesHomeWeKnora(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// [windows] 二开：Windows 下 os.UserHomeDir() 读的是 USERPROFILE，不读 HOME，
	// 只设 HOME 会让测试落到真实用户目录（C:\Users\<name>\.weknora），既断言失败
	// 又会污染本机数据目录。两个变量一起设，跨平台一致。
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCAL_STORAGE_BASE_DIR", "/data/files")
	configureDesktopFileStorage("")
	require.Equal(t, filepath.Join(home, ".weknora", "data", "files"), os.Getenv("LOCAL_STORAGE_BASE_DIR"))
	info, err := os.Stat(os.Getenv("LOCAL_STORAGE_BASE_DIR"))
	require.NoError(t, err)
	require.True(t, info.IsDir())
}

func TestLegacyDesktopFilesDirFollowsTheOldResolution(t *testing.T) {
	appSupport := "/Users/dev/Library/Application Support/WeKnora"
	require.Equal(t, filepath.Join(appSupport, "data", "files"), legacyDesktopFilesDir("", appSupport))
	require.Equal(t, filepath.Join(appSupport, "data", "files"), legacyDesktopFilesDir("/data/files", appSupport))
	require.Equal(t, filepath.Join(appSupport, "custom", "files"), legacyDesktopFilesDir("custom/files", appSupport))
}

func TestConfigureDesktopFileStorageMigratesFromTheBundleDir(t *testing.T) {
	// [windows] 二开：本用例验证 macOS .app bundle 里旧目录的迁移，依赖
	// defaultMacAppSupportDir 解析 .app 结构；Windows 无此形态，跳过。
	if runtime.GOOS == "windows" {
		t.Skip("legacy bundle-dir migration is macOS-specific")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LOCAL_STORAGE_BASE_DIR", "custom/files")
	old := filepath.Join(home, "Library", "Application Support", "WeKnora", "custom", "files")
	require.NoError(t, os.MkdirAll(filepath.Join(old, "1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(old, "1", "a.txt"), []byte("a"), 0o600))

	configureDesktopFileStorage("/Applications/WeKnora.app/Contents/MacOS/WeKnora")

	require.FileExists(t, filepath.Join(home, ".weknora", "data", "files", "1", "a.txt"))
}

func TestEnsureDesktopLiteEditionOverridesDefaultStandard(t *testing.T) {
	old := handler.Edition
	t.Cleanup(func() { handler.Edition = old })
	handler.Edition = "standard"
	ensureDesktopLiteEdition()
	require.Equal(t, "lite", handler.Edition)
}

func TestApprovalModeDefaultsToAsk(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	require.Equal(t, "ask", LoadApprovalMode())
}

func TestSaveApprovalModeRejectsUnknownValue(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	require.Error(t, SaveApprovalMode("yolo"))
}

// "full" makes Build return ErrFullAccessHasNoPolicy, i.e. nothing runs at
// all, and it must never become a saved default.
func TestSaveApprovalModeRejectsFull(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	require.Error(t, SaveApprovalMode("full"))
}

func TestSaveApprovalModeRoundTrips(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, mode := range []string{"auto", "ask"} {
		require.NoError(t, SaveApprovalMode(mode))
		require.Equal(t, mode, LoadApprovalMode())
	}
}

func TestProjectDirsRoundTrip(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// [windows] 二开：SaveProjectDirs 用 filepath.IsAbs 校验，写死 "/Users/dev/..."
	// 在 Windows 上视为相对路径而被拒。用 TempDir 子目录构造平台无关的绝对路径。
	base := t.TempDir()
	dirs := []string{filepath.Join(base, "My Project"), filepath.Join(base, "other")}
	require.NoError(t, SaveProjectDirs(dirs))
	require.Equal(t, dirs, LoadProjectDirs())
}

func TestSaveProjectDirsRejectsRelativePath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	require.Error(t, SaveProjectDirs([]string{"relative/dir"}))
}

func TestAppendApprovedProjectDirDedupes(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	got, err := appendApprovedProjectDir(dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Clean(dir), got)
	again, err := appendApprovedProjectDir(dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Clean(dir), again)
	require.Equal(t, []string{filepath.Clean(dir)}, LoadProjectDirs())
}

func TestAppendApprovedProjectDirFromFileParent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	file := filepath.Join(dir, "notes.md")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	got, err := appendApprovedProjectDir(filepath.Dir(file))
	require.NoError(t, err)
	require.Equal(t, filepath.Clean(dir), got)
	require.Equal(t, []string{filepath.Clean(dir)}, LoadProjectDirs())
}

func TestRemoveApprovedProjectDirRemovesOnlyThatPath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	keep := t.TempDir()
	drop := t.TempDir()
	_, err := appendApprovedProjectDir(keep)
	require.NoError(t, err)
	_, err = appendApprovedProjectDir(drop)
	require.NoError(t, err)

	require.NoError(t, removeApprovedProjectDir(drop+"/"))
	require.Equal(t, []string{filepath.Clean(keep)}, LoadProjectDirs())
}

func TestRemoveApprovedProjectDirIsIdempotent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	require.NoError(t, removeApprovedProjectDir(dir))
	require.Empty(t, LoadProjectDirs())
}

func TestSetProjectDirsIsNotAWailsMethod(t *testing.T) {
	typ := reflect.TypeOf(&App{})
	_, ok := typ.MethodByName("SetProjectDirs")
	require.False(t, ok, "replacing the allowlist from the webview is not an authorization path")
	_, ok = typ.MethodByName("RemoveProjectDir")
	require.True(t, ok)
	_, ok = typ.MethodByName("PickProjectDir")
	require.True(t, ok)
}
