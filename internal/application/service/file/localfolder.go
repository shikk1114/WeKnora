package file

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	secutils "github.com/Tencent/WeKnora/internal/utils"
)

// [local-folder] 二开文件（原样保留官方代码，新增独立文件）：
// 本地目录数据源的只读文件服务与删除闸门判定。设计要点——
//  1. 文档只存虚拟路径 "localfolder://<数据源ID>/<相对路径>"，绝不存绝对路径；
//  2. 写/删/复制一律返回 ErrReadOnlyStorage，源文件归用户所有；
//  3. 越界防护 = 词法校验 + 逐段 os.Readlink（覆盖 Windows 目录联接）+ EvalSymlinks 复核。
//
// 升级官方版本时本文件可整体保留，只需确认 FileService 接口未增删方法。
//
// LocalFolderScheme is the virtual path scheme used by local-folder data
// sources. Documents ingested from a bound local directory persist a path like
// "localfolder://<datasource-id>/<relative/path>" instead of a real absolute
// path, so that nothing in the delete/replace pipeline can ever touch the
// user's original files.
const LocalFolderScheme = "localfolder://"

// ErrReadOnlyStorage is returned by every mutating operation on a local-folder
// reference. The bound directory is owned by the user, never by WeKnora.
var ErrReadOnlyStorage = errors.New("localfolder datasource is read-only: refusing to write or delete source files")

// LocalFolderRootResolver maps a datasource ID to the absolute root directory
// it was bound to. It is registered once at startup by the datasource wiring.
type LocalFolderRootResolver func(ctx context.Context, datasourceID string) (root string, err error)

var localFolderRootResolver atomic.Value // LocalFolderRootResolver

// RegisterLocalFolderRootResolver installs the process-wide resolver used by
// the read-only file service. Called once during application wiring; tests may
// call it directly.
func RegisterLocalFolderRootResolver(resolver LocalFolderRootResolver) {
	if resolver == nil {
		localFolderRootResolver = atomic.Value{}
		return
	}
	localFolderRootResolver.Store(resolver)
}

func currentLocalFolderRootResolver() (LocalFolderRootResolver, bool) {
	v := localFolderRootResolver.Load()
	if v == nil {
		return nil, false
	}
	r, ok := v.(LocalFolderRootResolver)
	return r, ok && r != nil
}

// IsLocalFolderPath reports whether filePath is a local-folder virtual path.
// It matches the bare "localfolder:" prefix on purpose: a malformed variant
// must still be treated as user-owned so the delete gate fails closed.
func IsLocalFolderPath(filePath string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(filePath)), "localfolder:")
}

// IsManagedFilePath reports whether the physical object behind filePath belongs
// to WeKnora and may therefore be deleted by the app. Local-folder references
// point at user-owned files and must never be treated as managed.
func IsManagedFilePath(filePath string) bool {
	return strings.TrimSpace(filePath) != "" && !IsLocalFolderPath(filePath)
}

// ShouldDeletePhysicalFile is the single gate every delete/replace path must
// ask before unlinking a file. It fails closed for local-folder references.
func ShouldDeletePhysicalFile(filePath string) bool {
	return IsManagedFilePath(filePath)
}

// ParseLocalFolderPath splits "localfolder://<ds>/<rel>" into its parts and
// rejects anything that could escape the bound root.
func ParseLocalFolderPath(filePath string) (datasourceID string, relPath string, err error) {
	if !IsLocalFolderPath(filePath) {
		return "", "", fmt.Errorf("not a %s path: %q", LocalFolderScheme, filePath)
	}
	rest := strings.TrimPrefix(filePath, LocalFolderScheme)
	rest = strings.TrimPrefix(rest, "./")

	slash := strings.Index(rest, "/")
	if slash <= 0 {
		return "", "", fmt.Errorf("malformed %s path (missing datasource id or relative path): %q", LocalFolderScheme, filePath)
	}
	datasourceID = rest[:slash]
	relPath = rest[slash+1:]
	if datasourceID == "" || relPath == "" {
		return "", "", fmt.Errorf("malformed %s path (empty segment): %q", LocalFolderScheme, filePath)
	}

	// Reject Windows drive/UNC style inputs and absolute paths before cleaning,
	// otherwise filepath.Join on Windows could re-anchor them.
	if strings.ContainsAny(relPath, `:\`) || strings.HasPrefix(relPath, "/") {
		return "", "", fmt.Errorf("illegal characters in relative path: %q", relPath)
	}

	cleaned := path.Clean(relPath)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", "", fmt.Errorf("path traversal denied: %q", relPath)
	}
	return datasourceID, cleaned, nil
}

// BuildLocalFolderPath builds the virtual reference for a file stored under a
// bound root. relPath is normalised to '/'-separated form; anything that could
// escape the root (absolute paths, drive letters, "..") is rejected so the
// value written to the database is safe by construction.
func BuildLocalFolderPath(datasourceID, relPath string) (string, error) {
	datasourceID = strings.TrimSpace(datasourceID)
	if datasourceID == "" || strings.ContainsAny(datasourceID, `/\:`) || datasourceID == "." || datasourceID == ".." {
		return "", fmt.Errorf("invalid datasource id: %q", datasourceID)
	}
	rel := strings.ReplaceAll(strings.TrimSpace(relPath), `\`, "/")
	// Absolute input is rejected rather than silently trimmed: the reference
	// written to the database must name exactly the file the scanner saw.
	if strings.HasPrefix(rel, "/") {
		return "", fmt.Errorf("invalid relative path (absolute): %q", relPath)
	}
	cleaned := path.Clean(rel)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, ":") {
		return "", fmt.Errorf("invalid relative path: %q", relPath)
	}
	return LocalFolderScheme + datasourceID + "/" + cleaned, nil
}

// [local-folder] 二开：登记引用前的归属校验。数据源仓库的 FindByID 只按 id 查，
// 不校验租户归属，所以"这个数据源是不是本知识库、本租户的"必须在这里补上，
// 否则将来一旦有别的入口直接调用登记接口，就能把文档指到别人的目录。
// 未注册校验器时一律拒绝（fail-closed）。
var (
	ErrLocalFolderSourceMismatch = errors.New("localfolder datasource does not belong to this knowledge base")
	localFolderSourceVerifier    atomic.Value // LocalFolderSourceVerifier
)

// LocalFolderSourceVerifier reports the knowledge base and tenant that own a
// local_folder data source. Registered once at startup by the datasource wiring.
type LocalFolderSourceVerifier func(ctx context.Context, datasourceID string) (kbID string, tenantID uint64, err error)

// RegisterLocalFolderSourceVerifier installs the ownership check used before a
// reference is written. Tests may call it directly.
func RegisterLocalFolderSourceVerifier(verifier LocalFolderSourceVerifier) {
	if verifier == nil {
		localFolderSourceVerifier = atomic.Value{}
		return
	}
	localFolderSourceVerifier.Store(verifier)
}

// VerifyLocalFolderReference fails closed unless the data source is bound to
// exactly this knowledge base and tenant.
func VerifyLocalFolderReference(ctx context.Context, datasourceID, kbID string, tenantID uint64) error {
	if datasourceID == "" || kbID == "" {
		return fmt.Errorf("%w: empty datasource or knowledge base", ErrLocalFolderSourceMismatch)
	}
	v := localFolderSourceVerifier.Load()
	verifier, ok := v.(LocalFolderSourceVerifier)
	if v == nil || !ok || verifier == nil {
		return fmt.Errorf("%w: no local-folder source verifier registered", ErrLocalFolderSourceMismatch)
	}
	ownerKB, ownerTenant, err := verifier(ctx, datasourceID)
	if err != nil {
		return err
	}
	if ownerKB != kbID || ownerTenant != tenantID {
		return fmt.Errorf("%w: datasource=%s owner_kb=%s owner_tenant=%d want_kb=%s want_tenant=%d",
			ErrLocalFolderSourceMismatch, datasourceID, ownerKB, ownerTenant, kbID, tenantID)
	}
	return nil
}

// [local-folder] 二开：上传闸门。一个知识库绑定本地目录数据源后，文档来源就只有
// 这个目录，"直接上传"会让同一库里混入托管副本，两套删除/同步语义互相打架。
// 由 container 在启动时注册；未注册时视为"未绑定"（fail-open），
// 因为这只是产品约束，不是安全边界，测试环境不注册也应照常工作。
var (
	localFolderBindingChecker      atomic.Value // LocalFolderBindingChecker
	ErrKnowledgeBaseHasLocalFolder = errors.New("knowledge base is bound to a local folder data source")
)

// LocalFolderBindingChecker reports whether a knowledge base already has a
// local_folder data source.
type LocalFolderBindingChecker func(ctx context.Context, kbID string) (bool, error)

// RegisterLocalFolderBindingChecker installs the binding lookup used by the
// upload gate. Tests may call it directly.
func RegisterLocalFolderBindingChecker(checker LocalFolderBindingChecker) {
	if checker == nil {
		localFolderBindingChecker = atomic.Value{}
		return
	}
	localFolderBindingChecker.Store(checker)
}

// KnowledgeBaseHasLocalFolder reports whether the knowledge base is bound to a
// local folder data source. Unregistered checkers answer false.
func KnowledgeBaseHasLocalFolder(ctx context.Context, kbID string) bool {
	v := localFolderBindingChecker.Load()
	checker, ok := v.(LocalFolderBindingChecker)
	if v == nil || !ok || checker == nil {
		return false
	}
	bound, err := checker(ctx, kbID)
	return err == nil && bound
}

// localFolderFileService is a read-only FileService backed by files that stay
// in the user's directory. Only GetFile is functional; every mutating method
// fails so a bug elsewhere cannot destroy source files.
type localFolderFileService struct{}

// NewLocalFolderFileService returns the read-only service for local-folder
// references. Reads resolve through the registered LocalFolderRootResolver.
func NewLocalFolderFileService() interfaces.FileService {
	return &localFolderFileService{}
}

func (s *localFolderFileService) CheckConnectivity(ctx context.Context) error {
	return nil
}

func (s *localFolderFileService) SaveFile(
	ctx context.Context, file *multipart.FileHeader, tenantID uint64, knowledgeID string,
) (string, error) {
	return "", ErrReadOnlyStorage
}

func (s *localFolderFileService) SaveBytes(
	ctx context.Context, data []byte, tenantID uint64, fileName string, temp bool,
) (string, error) {
	return "", ErrReadOnlyStorage
}

func (s *localFolderFileService) GetFile(ctx context.Context, filePath string) (io.ReadCloser, error) {
	resolved, err := ResolveLocalFolderFile(ctx, filePath)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(resolved)
	if err != nil {
		logger.Errorf(ctx, "Failed to open local-folder file: path=%s err=%v", resolved, err)
		return nil, fmt.Errorf("failed to open file: %w", err)
	}
	return f, nil
}

func (s *localFolderFileService) GetFileURL(ctx context.Context, filePath string) (string, error) {
	// No presigned URL exists for a file outside WeKnora's storage. Return the
	// virtual reference unchanged; callers that only need a download handle use
	// GetFile.
	return filePath, nil
}

func (s *localFolderFileService) DeleteFile(ctx context.Context, filePath string) error {
	return ErrReadOnlyStorage
}

func (s *localFolderFileService) CopyFile(
	ctx context.Context, srcPath string, tenantID uint64, knowledgeID string,
) (string, error) {
	return "", ErrReadOnlyStorage
}

// ResolveLocalFolderFile turns a local-folder virtual path into an absolute
// path that is guaranteed to live under the bound root, following no symlink
// out of it.
func ResolveLocalFolderFile(ctx context.Context, filePath string) (string, error) {
	datasourceID, relPath, err := ParseLocalFolderPath(filePath)
	if err != nil {
		return "", err
	}
	resolver, ok := currentLocalFolderRootResolver()
	if !ok {
		return "", fmt.Errorf("%w: no local-folder root resolver registered", ErrReadOnlyStorage)
	}
	root, err := resolver(ctx, datasourceID)
	if err != nil {
		return "", err
	}
	root = strings.TrimSpace(root)
	if root == "" {
		return "", fmt.Errorf("local-folder datasource %s has an empty root", datasourceID)
	}

	// Lexical containment first.
	candidate, err := secutils.SafeJoinUnderBase(root, relPath)
	if err != nil {
		return "", fmt.Errorf("path traversal denied: %w", err)
	}

	// Then walk every segment below the root and refuse any link that points
	// outside it. os.Readlink covers POSIX symlinks and Windows junctions
	// (junctions are reported as directories by Lstat, so Lstat alone is not
	// enough). Walking also keeps a root that is itself a junction usable.
	realRoot, rootErr := filepath.EvalSymlinks(root)
	if rootErr != nil {
		realRoot = root
	}
	if err := rejectLinkEscapes(root, realRoot, candidate); err != nil {
		return "", err
	}

	// Best-effort final canonical check. EvalSymlinks cannot resolve some
	// reparse points on Windows (it returns "cannot find the path"), so a
	// failure here is not an escape — the walk above already vetted the path.
	if realCandidate, err := filepath.EvalSymlinks(candidate); err == nil {
		if _, err := secutils.SafePathUnderBase(realRoot, realCandidate); err != nil {
			return "", fmt.Errorf("path traversal denied (symlink escape): %w", err)
		}
		return realCandidate, nil
	}
	return candidate, nil
}

// rejectLinkEscapes walks root→candidate and fails when any intermediate link
// resolves outside realRoot.
func rejectLinkEscapes(root, realRoot, candidate string) error {
	rel, err := filepath.Rel(root, candidate)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("path traversal denied: %q is outside the bound root", candidate)
	}
	cur := root
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		target, linkErr := os.Readlink(cur)
		if linkErr != nil {
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(cur), target)
		}
		if _, err := secutils.SafePathUnderBase(realRoot, target); err != nil {
			return fmt.Errorf("path traversal denied (link escape): %s -> %s", cur, target)
		}
	}
	return nil
}
