package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestApplyDesktopLogPathFillsDefaultWhenUnset(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS 由 logger.defaultMacAppLogPath 接管，不由这里注入")
	}
	t.Setenv("LOG_PATH", "")
	root := t.TempDir()

	applyDesktopLogPath(root, true)

	require.Equal(t, filepath.Join(root, "logs", "app.log"), os.Getenv("LOG_PATH"))
}

func TestApplyDesktopLogPathKeepsUserValue(t *testing.T) {
	custom := filepath.Join("custom", "weknora.log")
	t.Setenv("LOG_PATH", custom)

	applyDesktopLogPath(t.TempDir(), true)

	require.Equal(t, custom, os.Getenv("LOG_PATH"), "用户显式配置的日志路径不能被改写")
}

func TestApplyDesktopLogPathRewritesForeignAbsolutePath(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS 由 logger.defaultMacAppLogPath 接管，不由这里注入")
	}
	// 模拟从开发机 .env.lite 带过来的路径：既不在安装目录，也不在用户目录下。
	foreign := filepath.Join(filepath.VolumeName(t.TempDir())+string(filepath.Separator),
		"workspace-somebody-else", "logs", "weknora-lite.log")
	t.Setenv("LOG_PATH", foreign)
	root := t.TempDir()

	applyDesktopLogPath(root, true)

	require.Equal(t, filepath.Join(root, "logs", "app.log"), os.Getenv("LOG_PATH"),
		"域外绝对路径必须改写到安装目录，不能让 openLogFile 把它创建出来")
}

func TestApplyDesktopLogPathFallsBackToExecutableDir(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS 由 logger.defaultMacAppLogPath 接管，不由这里注入")
	}
	t.Setenv("LOG_PATH", "")

	applyDesktopLogPath("", false)

	value := os.Getenv("LOG_PATH")
	require.NotEmpty(t, value)
	require.Equal(t, "app.log", filepath.Base(value))
	require.Equal(t, "logs", filepath.Base(filepath.Dir(value)))
}
