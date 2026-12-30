package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScanDesktopExports(t *testing.T) {
	root := t.TempDir()

	// tenant 2：两张切图，一张在子目录里，体积要累加
	writeFile := func(rel string, size int) {
		full := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, make([]byte, size), 0o600))
	}
	writeFile(filepath.Join("2", "exports", "a.png"), 100)
	writeFile(filepath.Join("2", "exports", "nested", "b.png"), 40)
	// tenant 1：空 exports 目录，也算一个租户目录
	require.NoError(t, os.MkdirAll(filepath.Join(root, "1", "exports"), 0o755))
	// tenant 3：没有 exports，不应计入
	writeFile(filepath.Join("3", "abc.txt"), 999)

	fp := scanDesktopExports(root)
	require.Equal(t, 2, fp.Tenants)
	require.Equal(t, 2, fp.Files)
	require.Equal(t, int64(140), fp.Bytes)
}

func TestScanDesktopExportsMissingRootIsSilent(t *testing.T) {
	fp := scanDesktopExports(filepath.Join(t.TempDir(), "not-there"))
	require.Equal(t, exportsFootprint{}, fp)
}

func TestScanDesktopExportsIgnoresFilesAtTenantLevel(t *testing.T) {
	root := t.TempDir()
	// 租户根上的散文件（不是目录）不算租户，也不计入切图
	require.NoError(t, os.WriteFile(filepath.Join(root, "tenant-file.bin"), []byte("x"), 0o600))
	require.Equal(t, exportsFootprint{}, scanDesktopExports(root))
}
