package service

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalFolderPathKeyCaseAndUnicode(t *testing.T) {
	// NFC 归一化：分解形式与合成形式必须折叠成同一个键。
	decomposed := "cafe\u0301/报告.docx"
	composed := "café/报告.docx"
	require.Equal(t, localFolderPathKey(composed), localFolderPathKey(decomposed))

	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		require.Equal(t, localFolderPathKey("Dir/File.DOCX"), localFolderPathKey("dir/file.docx"))
	} else {
		require.NotEqual(t, localFolderPathKey("Dir/File.DOCX"), localFolderPathKey("dir/file.docx"))
	}
}

func TestLocalFolderCaseOnlyRename(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		require.True(t, localFolderCaseOnlyRename("a/foo.docx", "a/Foo.docx"))
	} else {
		require.False(t, localFolderCaseOnlyRename("a/foo.docx", "a/Foo.docx"))
	}
	require.False(t, localFolderCaseOnlyRename("a/foo.docx", "a/bar.docx"))
	require.False(t, localFolderCaseOnlyRename("a/foo.docx", "a/foo.docx"))
}

func TestSameLocalFolderName(t *testing.T) {
	require.True(t, sameLocalFolderName("x/报告.docx", "y/报告.docx"))
	require.False(t, sameLocalFolderName("x/报告.docx", "y/报告.pdf"))
	require.False(t, sameLocalFolderName("x/报告.docx", "y/报告v2.docx"))
}

func TestLocalFolderContentFingerprint(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.docx")
	b := filepath.Join(dir, "b.docx")
	c := filepath.Join(dir, "c.docx")
	require.NoError(t, os.WriteFile(a, []byte("same-content-1234567890"), 0o644))
	require.NoError(t, os.WriteFile(b, []byte("same-content-1234567890"), 0o644))
	require.NoError(t, os.WriteFile(c, []byte("other-content-0987654321"), 0o644))

	fa, err := localFolderContentFingerprint(dir, "a.docx")
	require.NoError(t, err)
	fb, err := localFolderContentFingerprint(dir, "b.docx")
	require.NoError(t, err)
	fc, err := localFolderContentFingerprint(dir, "c.docx")
	require.NoError(t, err)
	require.Equal(t, fa, fb)
	require.NotEqual(t, fa, fc)

	// 目录不存在时必须报错，不能返回空指纹冒充成功。
	_, err = localFolderContentFingerprint(dir, "missing.docx")
	require.Error(t, err)
}
