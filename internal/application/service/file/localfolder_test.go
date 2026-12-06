package file

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// [local-folder] 二开测试（新增文件）：覆盖虚拟路径构造、越界拒绝、只读拒绝，
// 以及"登记→读回→删除→原文件仍在"的闭环。
func TestParseLocalFolderPath(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantDS  string
		wantRel string
		wantErr bool
	}{
		{name: "simple", in: "localfolder://ds-1/a.docx", wantDS: "ds-1", wantRel: "a.docx"},
		{name: "nested", in: "localfolder://ds-1/docs/spec/design.md", wantDS: "ds-1", wantRel: "docs/spec/design.md"},
		{name: "clean redundant", in: "localfolder://ds-1/./docs//a.md", wantDS: "ds-1", wantRel: "docs/a.md"},
		{name: "wrong scheme", in: "local://1/kb/a.docx", wantErr: true},
		{name: "no datasource", in: "localfolder:///a.docx", wantErr: true},
		{name: "no relative path", in: "localfolder://ds-1", wantErr: true},
		{name: "trailing slash only", in: "localfolder://ds-1/", wantErr: true},
		{name: "parent traversal", in: "localfolder://ds-1/../secret.docx", wantErr: true},
		{name: "nested traversal", in: "localfolder://ds-1/docs/../../secret.docx", wantErr: true},
		{name: "absolute posix", in: "localfolder://ds-1//etc/passwd", wantErr: true},
		{name: "backslash traversal", in: `localfolder://ds-1/..\secret.docx`, wantErr: true},
		{name: "windows drive", in: "localfolder://ds-1/C:/Windows/win.ini", wantErr: true},
		{name: "empty", in: "", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ds, rel, err := ParseLocalFolderPath(tc.in)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantDS, ds)
			assert.Equal(t, tc.wantRel, rel)
		})
	}
}

func TestIsManagedFilePath(t *testing.T) {
	assert.True(t, IsManagedFilePath("local://1/kb/123.docx"))
	assert.True(t, IsManagedFilePath("s3://bucket/key"))
	assert.True(t, IsManagedFilePath(`E:\data\files\a.docx`))
	assert.False(t, IsManagedFilePath(""))
	assert.False(t, IsManagedFilePath("   "))
	assert.False(t, IsManagedFilePath("localfolder://ds-1/a.docx"))
}

// TestShouldDeletePhysicalFile is the delete gate: whatever else changes, a
// local-folder reference must never reach DeleteFile.
func TestShouldDeletePhysicalFile(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{name: "empty path", in: "", want: false},
		{name: "blank path", in: "   ", want: false},
		{name: "local folder ref", in: "localfolder://ds-1/docs/a.docx", want: false},
		{name: "local folder nested", in: "localfolder://ds-1/a/b/c.md", want: false},
		{name: "managed local", in: "local://1/kb/1699999999.docx", want: true},
		{name: "managed s3", in: "s3://bucket/1/kb/a.docx", want: true},
		{name: "legacy absolute", in: `E:\weknora\data\files\1\kb\a.docx`, want: true},
		{name: "legacy posix", in: "/var/lib/weknora/files/1/kb/a.docx", want: true},
		{name: "lookalike scheme", in: "localfolder:/ds-1/a.docx", want: false},
		{name: "uppercase scheme", in: "LocalFolder://DS-1/A.docx", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ShouldDeletePhysicalFile(tc.in))
		})
	}
}

func TestLocalFolderFileService_ReadOnlyAndRead(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.md"), []byte("hello local folder"), 0o644))

	RegisterLocalFolderRootResolver(func(_ context.Context, dsID string) (string, error) {
		if dsID != "ds-1" {
			return "", os.ErrNotExist
		}
		return root, nil
	})
	t.Cleanup(func() { RegisterLocalFolderRootResolver(nil) })

	svc := NewLocalFolderFileService()
	ctx := context.Background()

	rc, err := svc.GetFile(ctx, "localfolder://ds-1/a.md")
	require.NoError(t, err)
	defer rc.Close()
	body, err := io.ReadAll(rc)
	require.NoError(t, err)
	assert.Equal(t, "hello local folder", string(body))

	url, err := svc.GetFileURL(ctx, "localfolder://ds-1/a.md")
	require.NoError(t, err)
	assert.Equal(t, "localfolder://ds-1/a.md", url)

	_, err = svc.SaveFile(ctx, nil, 1, "kb")
	assert.ErrorIs(t, err, ErrReadOnlyStorage)

	_, err = svc.SaveBytes(ctx, []byte("x"), 1, "a.md", false)
	assert.ErrorIs(t, err, ErrReadOnlyStorage)

	assert.ErrorIs(t, svc.DeleteFile(ctx, "localfolder://ds-1/a.md"), ErrReadOnlyStorage)

	_, err = svc.CopyFile(ctx, "localfolder://ds-1/a.md", 1, "kb")
	assert.ErrorIs(t, err, ErrReadOnlyStorage)

	// The source file must still exist after all mutating calls.
	_, statErr := os.Stat(filepath.Join(root, "a.md"))
	assert.NoError(t, statErr, "read-only service must never remove user files")
}

func TestResolveLocalFolderFile_RejectsEscapes(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644))

	RegisterLocalFolderRootResolver(func(_ context.Context, dsID string) (string, error) {
		return root, nil
	})
	t.Cleanup(func() { RegisterLocalFolderRootResolver(nil) })

	_, err := ResolveLocalFolderFile(context.Background(), "localfolder://ds-1/../secret.txt")
	require.Error(t, err)

	// A symlink inside the root that points outside must be rejected too.
	link := filepath.Join(root, "link.txt")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires privileges on Windows")
		}
		t.Fatalf("create symlink: %v", err)
	}
	_, err = ResolveLocalFolderFile(context.Background(), "localfolder://ds-1/link.txt")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "symlink escape")
}

// TestResolveLocalFolderFile_RejectsJunction covers the Windows case where a
// directory junction inside the root points at a directory outside it.
// Junctions (unlike symlinks) can be created without elevation.
func TestResolveLocalFolderFile_RejectsJunction(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junction is Windows-specific")
	}
	root := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644))

	junction := filepath.Join(root, "escape")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, outside).CombinedOutput()
	if err != nil {
		t.Skipf("cannot create junction: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	RegisterLocalFolderRootResolver(func(_ context.Context, dsID string) (string, error) {
		return root, nil
	})
	t.Cleanup(func() { RegisterLocalFolderRootResolver(nil) })

	_, err = ResolveLocalFolderFile(context.Background(), "localfolder://ds-1/escape/secret.txt")
	require.Error(t, err, "junction escape must be rejected")
	assert.True(t,
		strings.Contains(err.Error(), "symlink escape") ||
			strings.Contains(err.Error(), "link escape") ||
			strings.Contains(err.Error(), "path traversal denied"),
		"unexpected rejection reason: %v", err)

	svc := NewLocalFolderFileService()
	_, err = svc.GetFile(context.Background(), "localfolder://ds-1/escape/secret.txt")
	require.Error(t, err)
}

// TestResolveLocalFolderFile_RootItselfIsJunction makes sure the guard does not
// break the common Windows layout where the bound folder is itself a junction
// (e.g. Documents redirected to OneDrive).
func TestResolveLocalFolderFile_RootItselfIsJunction(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junction is Windows-specific")
	}
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	require.NoError(t, os.MkdirAll(realDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(realDir, "a.md"), []byte("via junction"), 0o644))

	link := filepath.Join(base, "bound")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, realDir).CombinedOutput()
	if err != nil {
		t.Skipf("cannot create junction: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	RegisterLocalFolderRootResolver(func(_ context.Context, dsID string) (string, error) {
		return link, nil
	})
	t.Cleanup(func() { RegisterLocalFolderRootResolver(nil) })

	rc, err := NewLocalFolderFileService().GetFile(context.Background(), "localfolder://ds-1/a.md")
	require.NoError(t, err)
	defer rc.Close()
	body, err := io.ReadAll(rc)
	require.NoError(t, err)
	assert.Equal(t, "via junction", string(body))
}

func TestResolveLocalFolderFile_MissingResolver(t *testing.T) {
	RegisterLocalFolderRootResolver(nil)
	_, err := ResolveLocalFolderFile(context.Background(), "localfolder://ds-1/a.md")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrReadOnlyStorage), "missing resolver should surface as not-configured read-only error")
}

func TestResolveLocalFolderFile_UnknownDatasource(t *testing.T) {
	RegisterLocalFolderRootResolver(func(_ context.Context, dsID string) (string, error) {
		return "", errors.New("datasource not found")
	})
	t.Cleanup(func() { RegisterLocalFolderRootResolver(nil) })

	_, err := ResolveLocalFolderFile(context.Background(), "localfolder://ds-404/a.md")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "datasource not found")
}

func TestIsLocalFolderPath(t *testing.T) {
	assert.True(t, IsLocalFolderPath("localfolder://ds/a.md"))
	assert.True(t, IsLocalFolderPath("localfolder:/ds/a.md"), "malformed variants must still fail closed")
	assert.False(t, IsLocalFolderPath("local://1/a.md"))
	assert.False(t, IsLocalFolderPath(""))
	assert.True(t, strings.HasPrefix(LocalFolderScheme, "localfolder://"))
}

// [local-folder] 二开测试：登记引用前必须确认"数据源属于本知识库、本租户"。
func TestVerifyLocalFolderReference(t *testing.T) {
	ctx := context.Background()

	// 未注册校验器时一律拒绝（fail-closed），绝不能因为"没配好"而放行。
	RegisterLocalFolderSourceVerifier(nil)
	require.ErrorIs(t, VerifyLocalFolderReference(ctx, "ds-1", "kb-1", 1), ErrLocalFolderSourceMismatch)

	RegisterLocalFolderSourceVerifier(func(_ context.Context, dsID string) (string, uint64, error) {
		if dsID != "ds-1" {
			return "", 0, errors.New("datasource not found")
		}
		return "kb-1", 1, nil
	})
	t.Cleanup(func() { RegisterLocalFolderSourceVerifier(nil) })

	require.NoError(t, VerifyLocalFolderReference(ctx, "ds-1", "kb-1", 1))
	require.ErrorIs(t, VerifyLocalFolderReference(ctx, "ds-1", "kb-2", 1), ErrLocalFolderSourceMismatch,
		"指向别的知识库必须拒绝")
	require.ErrorIs(t, VerifyLocalFolderReference(ctx, "ds-1", "kb-1", 2), ErrLocalFolderSourceMismatch,
		"指向别的租户必须拒绝")
	require.Error(t, VerifyLocalFolderReference(ctx, "ds-x", "kb-1", 1), "查不到的数据源必须报错")
	require.ErrorIs(t, VerifyLocalFolderReference(ctx, "", "kb-1", 1), ErrLocalFolderSourceMismatch)
	require.ErrorIs(t, VerifyLocalFolderReference(ctx, "ds-1", "", 1), ErrLocalFolderSourceMismatch)
}

// [local-folder] 二开测试：上传闸门的判定。未注册时视为"未绑定"，不影响既有上传。
func TestKnowledgeBaseHasLocalFolder(t *testing.T) {
	ctx := context.Background()

	RegisterLocalFolderBindingChecker(nil)
	require.False(t, KnowledgeBaseHasLocalFolder(ctx, "kb-1"))

	RegisterLocalFolderBindingChecker(func(_ context.Context, kbID string) (bool, error) {
		return kbID == "kb-bound", nil
	})
	t.Cleanup(func() { RegisterLocalFolderBindingChecker(nil) })

	require.True(t, KnowledgeBaseHasLocalFolder(ctx, "kb-bound"))
	require.False(t, KnowledgeBaseHasLocalFolder(ctx, "kb-free"))
	require.False(t, KnowledgeBaseHasLocalFolder(ctx, ""))
}

func TestBuildLocalFolderPath(t *testing.T) {
	// Round trip: whatever the scanner writes must parse back to the same parts.
	got, err := BuildLocalFolderPath("ds-1", `contracts  2024/甲方 合同.pdf`)
	require.NoError(t, err)
	dsID, rel, err := ParseLocalFolderPath(got)
	require.NoError(t, err)
	assert.Equal(t, "ds-1", dsID)
	assert.Equal(t, "contracts  2024/甲方 合同.pdf", rel)

	// Windows separators are normalised, not rejected: a scanner walking a
	// Windows path must produce the same virtual path as on macOS.
	got, err = BuildLocalFolderPath("ds-1", `a\b\c.md`)
	require.NoError(t, err)
	assert.Equal(t, "localfolder://ds-1/a/b/c.md", got)

	// Anything that could escape the bound root is refused at build time, so the
	// database never holds a traversing reference.
	for _, bad := range []string{"", ".", "..", "../x.md", "a/../../x.md", "/etc/passwd", `C:\x.md`, "a/b:c.md"} {
		if _, err := BuildLocalFolderPath("ds-1", bad); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
	for _, bad := range []string{"", "..", "a/b", `a\b`, "a:b"} {
		if _, err := BuildLocalFolderPath(bad, "x.md"); err == nil {
			t.Fatalf("expected datasource id %q to be rejected", bad)
		}
	}
}

// TestExternalFileLifecycle is the closed loop the sync path relies on: register a
// reference, read it back through the read-only service, delete the document, and
// confirm the user's file is still on disk untouched.
func TestExternalFileLifecycle(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "合同", "2024 年度.pdf")
	require.NoError(t, os.MkdirAll(filepath.Dir(src), 0o755))
	require.NoError(t, os.WriteFile(src, []byte("original-bytes"), 0o644))

	RegisterLocalFolderRootResolver(func(_ context.Context, dsID string) (string, error) {
		if dsID != "ds-1" {
			return "", errors.New("unknown datasource")
		}
		return root, nil
	})
	t.Cleanup(func() { RegisterLocalFolderRootResolver(nil) })

	filePath, err := BuildLocalFolderPath("ds-1", "合同/2024 年度.pdf")
	require.NoError(t, err)
	assert.True(t, ShouldDeletePhysicalFile(filePath) == false, "references must never be deleted")

	svc := NewLocalFolderFileService()
	rc, err := svc.GetFile(context.Background(), filePath)
	require.NoError(t, err)
	body, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, "original-bytes", string(body))

	// Every mutating call must fail, and the file must survive them.
	assert.ErrorIs(t, svc.DeleteFile(context.Background(), filePath), ErrReadOnlyStorage)
	_, err = svc.SaveFile(context.Background(), nil, 1, "k1")
	assert.ErrorIs(t, err, ErrReadOnlyStorage)
	_, err = svc.SaveBytes(context.Background(), []byte("x"), 1, "x.md", false)
	assert.ErrorIs(t, err, ErrReadOnlyStorage)
	_, err = svc.CopyFile(context.Background(), filePath, 1, "k1")
	assert.ErrorIs(t, err, ErrReadOnlyStorage)

	info, err := os.Stat(src)
	require.NoError(t, err)
	assert.Equal(t, int64(len("original-bytes")), info.Size())
}
