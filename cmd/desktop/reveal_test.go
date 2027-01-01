package main

// [desktop-reveal] 二开 FG-1 单测：路径解析、越界拦截、根目录白名单与扩展名白名单。

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveLocalFolderSourceJoinsRootAndRel(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sub"), 0o755))
	file := filepath.Join(root, "sub", "a.docx")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))

	got, err := resolveLocalFolderSource(root, "sub/a.docx")
	require.NoError(t, err)
	require.Equal(t, file, got)

	// 目录本身也允许（"打开所在目录"用）。
	dir, err := resolveLocalFolderSource(root, "sub")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "sub"), dir)
}

func TestResolveLocalFolderSourceRejectsEscapes(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(filepath.Dir(root), "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("x"), 0o600))

	_, err := resolveLocalFolderSource(root, "../"+filepath.Base(outside))
	require.Error(t, err, ".. 越界必须被拒")

	_, err = resolveLocalFolderSource(root, outside)
	require.Error(t, err, "绝对路径必须被拒")

	_, err = resolveLocalFolderSource("relative/root", "a.txt")
	require.Error(t, err, "相对根目录必须被拒")

	_, err = resolveLocalFolderSource(root, "")
	require.Error(t, err, "空相对路径必须被拒")

	_, err = resolveLocalFolderSource(root, "missing.txt")
	require.Error(t, err, "不存在的文件必须被拒")
}

func TestWithinDirTreatsWindowsCaseInsensitively(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Docs")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sub"), 0o755))
	target := filepath.Join(root, "sub", "a.txt")

	require.True(t, withinDir(root, target))
	require.False(t, withinDir(root, filepath.Join(filepath.Dir(root), "other.txt")))
	require.False(t, withinDir("", target))
	if runtime.GOOS == "windows" {
		require.True(t, withinDir("C:\\Work\\Docs", "c:\\work\\docs\\a.txt"),
			"Windows 路径比较必须大小写不敏感")
	}
}

func TestRevealOpenableExtExcludesExecutables(t *testing.T) {
	for _, ext := range []string{".pdf", ".docx", ".xlsx", ".md", ".png", ".mp4"} {
		require.True(t, revealOpenableExt[ext], "%s 应在白名单", ext)
	}
	for _, ext := range []string{".exe", ".bat", ".cmd", ".ps1", ".vbs", ".js", ".lnk", ".msi", ".scr", ".hta"} {
		require.False(t, revealOpenableExt[ext], "%s 不得在白名单", ext)
	}
	require.False(t, revealOpenableExt[""], "无扩展名不得在白名单")
}

func TestKnownLocalFolderRootsReadsSettingsRootPath(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "weknora.db")
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE data_sources (id TEXT, type TEXT, config BLOB)`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO data_sources (id, type, config) VALUES (?, ?, ?)`,
		"a", "local_folder", `{"settings":{"root_path":"E:\\work\\docs"}}`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO data_sources (id, type, config) VALUES (?, ?, ?)`,
		"b", "feishu", `{"settings":{"root_path":"E:\\should-not-count"}}`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO data_sources (id, type, config) VALUES (?, ?, ?)`,
		"c", "local_folder", `{not-json`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	t.Setenv("DB_PATH", dbPath)
	roots, err := knownLocalFolderRoots()
	require.NoError(t, err)
	require.Equal(t, []string{`E:\work\docs`}, roots,
		"只取 local_folder 且能解析出 root_path 的行，坏 JSON 跳过")
}

func TestKnownLocalFolderRootsReportsMissingDatabase(t *testing.T) {
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "absent.db"))
	_, err := knownLocalFolderRoots()
	require.Error(t, err, "库不存在时必须报错，由调用方降级")
}

func TestPrepareLocalFolderTargetFallsBackWhenDatabaseUnreadable(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "a.txt")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "absent.db"))

	got, err := prepareLocalFolderTarget(root, "a.txt")
	require.NoError(t, err, "库不可读时降级为纯路径校验")
	require.Equal(t, file, got)
}

func TestPrepareLocalFolderTargetEnforcesRegisteredRoot(t *testing.T) {
	registered := t.TempDir()
	other := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(other, "a.txt"), []byte("x"), 0o600))

	dbPath := filepath.Join(t.TempDir(), "weknora.db")
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE data_sources (id TEXT, type TEXT, config BLOB)`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO data_sources (id, type, config) VALUES (?, ?, ?)`,
		"a", "local_folder", `{"settings":{"root_path":"`+escapeJSON(registered)+`"}}`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	t.Setenv("DB_PATH", dbPath)

	_, err = prepareLocalFolderTarget(other, "a.txt")
	require.Error(t, err, "未登记的根目录必须被拒")
}

// escapeJSON 把 Windows 反斜杠转义成 JSON 字面量。
func escapeJSON(p string) string {
	out := make([]rune, 0, len(p))
	for _, r := range p {
		if r == '\\' {
			out = append(out, '\\', '\\')
			continue
		}
		out = append(out, r)
	}
	return string(out)
}
