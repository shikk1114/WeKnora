// Package localfolder 把"用户本机已有的一个目录"接入为数据源。
//
// [local-folder] 二开：官方 0.9.1 已有 19 个连接器与完整的数据源框架
// （调度、同步日志、冲突策略、状态机、增量游标）。本地目录做成第 20 个连接器，
// 不新增表、不新建状态机：同步时只产出"引用式条目"（FetchedItem.LocalPath），
// 由 service 登记为只读文档，文件本体不复制、不改名、不改目录结构。
package localfolder

import (
	"fmt"
	"os"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
)

// Settings 键名。前端与文档共用同一组字面量，避免两端各写一份字符串。
const (
	SettingRootPath          = "root_path"
	SettingIncludeExtensions = "include_extensions"
	SettingExcludeExtensions = "exclude_extensions"
	SettingExcludeFolders    = "exclude_folders"
	SettingExcludePatterns   = "exclude_patterns"
	SettingMaxFileSizeMB     = "max_file_size_mb"
	SettingMaxScanEntries    = "max_scan_entries"
	SettingAllowNetworkPath  = "allow_network_path"
)

// 内置硬忽略目录：无论用户怎么配都不进扫描。
// 这些目录要么是版本库元数据、要么是依赖与缓存，扫进来只会产生噪声，
// 且体积通常远大于用户真正想入库的文档。
var builtinIgnoredDirs = map[string]bool{
	".git": true, ".svn": true, ".hg": true, ".bzr": true,
	".obsidian": true, ".idea": true, ".vscode": true,
	"node_modules": true, ".cache": true, "__pycache__": true,
	".venv": true, "venv": true, ".tox": true, ".gradle": true,
	".next": true, ".nuxt": true, ".mypy_cache": true, ".pytest_cache": true,
	"$recycle.bin": true, "system volume information": true,
}

// 扫描规模上限。本地目录可能包含几十万文件，设置上限避免一次同步拖垮进程。
const (
	defaultMaxScanEntries = 200000
	maxScanEntriesMin     = 10000
	maxScanEntriesMax     = 2000000
	maxScanDepth          = 32
	// 断点不能只按变更条数落盘：几十万小文件的扫描会在短时间内触发大量
	// 整包游标写入。改为“条数 + 最短时间”双阈值，降低写放大。
	checkpointEvery       = 200
	checkpointMinInterval = 2 * time.Minute
)

type config struct {
	root            string          // 清理后的绝对路径
	roots           []string        // 选中的子范围（'/' 分隔，相对 root）
	include         map[string]bool // 允许的扩展名，含点；空表示"全部受支持类型"
	exclude         map[string]bool // 排除的扩展名，含点
	excludeFolders  []string        // 排除的文件夹（相对路径，小写，'/' 分隔）
	excludePatterns []string        // 排除的文件名模式（小写 glob）
	limit           int64           // 单文件大小上限（字节）
	allowNetwork    bool            // 是否允许网络路径（UNC / 网络盘）
	maxEntries      int             // 单轮扫描条目上限（默认 20 万）
}

// parseConfig 把 DataSourceConfig 解析成扫描配置，所有校验都收敛在这里。
func parseConfig(ds *types.DataSourceConfig) (config, error) {
	if ds == nil {
		return config{}, fmt.Errorf("%w: 本地目录数据源配置缺失", datasource.ErrInvalidConfig)
	}
	raw, _ := ds.Settings[SettingRootPath].(string)
	allowNetwork, err := boolSetting(ds.Settings[SettingAllowNetworkPath])
	if err != nil {
		return config{}, err
	}
	root, err := normalizeRoot(raw, allowNetwork)
	if err != nil {
		return config{}, err
	}
	include, err := extensions(ds.Settings[SettingIncludeExtensions])
	if err != nil {
		return config{}, err
	}
	exclude, err := extensions(ds.Settings[SettingExcludeExtensions])
	if err != nil {
		return config{}, err
	}
	folders, err := folderFilters(ds.Settings[SettingExcludeFolders])
	if err != nil {
		return config{}, err
	}
	patterns, err := patternFilters(ds.Settings[SettingExcludePatterns])
	if err != nil {
		return config{}, err
	}
	limit, err := sizeLimit(ds.Settings[SettingMaxFileSizeMB])
	if err != nil {
		return config{}, err
	}
	maxEntries, err := scanEntryLimit(ds.Settings[SettingMaxScanEntries])
	if err != nil {
		return config{}, err
	}
	roots, err := collapseRoots(ds.ResourceIDs)
	if err != nil {
		return config{}, err
	}
	return config{
		root: root, roots: roots,
		include: include, exclude: exclude,
		excludeFolders: folders, excludePatterns: patterns,
		limit: limit, allowNetwork: allowNetwork, maxEntries: maxEntries,
	}, nil
}

// normalizeRoot 校验并规范化根目录。
// 拒绝相对路径、整块盘根、用户主目录与网络路径（后者需显式开启），
// 避免一次误选把整台机器扫进知识库。
func normalizeRoot(raw string, allowNetwork bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("%w: 请先选择要绑定的本地文件夹（root_path 为空）", datasource.ErrInvalidConfig)
	}
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return "", fmt.Errorf("%w: 目录路径包含不可见控制字符", datasource.ErrInvalidConfig)
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("%w: 目录必须是绝对路径", datasource.ErrInvalidConfig)
	}
	if isNetworkPath(raw) && !allowNetwork {
		return "", fmt.Errorf("%w: 当前不支持网络盘 / NAS 路径，如需绑定请先开启「允许网络路径」", datasource.ErrInvalidConfig)
	}
	clean := filepath.Clean(raw)
	if isVolumeRoot(clean) {
		return "", fmt.Errorf("%w: 不能直接绑定整块磁盘的根目录，请选择具体的文件夹", datasource.ErrInvalidConfig)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.EqualFold(filepath.Clean(home), clean) {
		return "", fmt.Errorf("%w: 不能绑定整个用户主目录，请选择具体的文件夹", datasource.ErrInvalidConfig)
	}
	info, err := os.Stat(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%w: 目录不存在或未挂载：%s", datasource.ErrResourceNotFound, clean)
		}
		if os.IsPermission(err) {
			return "", fmt.Errorf("%w: 没有读取该目录的权限：%s", datasource.ErrInvalidConfig, clean)
		}
		return "", fmt.Errorf("%w: 无法访问目录 %s: %v", datasource.ErrInvalidConfig, clean, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: 绑定的路径不是文件夹", datasource.ErrInvalidConfig)
	}
	return clean, nil
}

// isNetworkPath 识别 UNC 路径（\\server\share）、\\?\UNC\ 形式，
// 以及 Windows 映射盘符（Z:\）。映射盘在文件 API 层与本地盘无差别，
// 必须靠 GetDriveType 才能识别，否则“允许网络路径”开关形同虚设。
func isNetworkPath(p string) bool {
	if runtime.GOOS != "windows" {
		return strings.HasPrefix(p, "//")
	}
	u := strings.ReplaceAll(p, "/", `\`)
	if strings.HasPrefix(u, `\\?\UNC\`) {
		return true
	}
	if strings.HasPrefix(u, `\\`) && !strings.HasPrefix(u, `\\?\`) {
		return true
	}
	return isMappedNetworkDrive(u)
}

func isVolumeRoot(p string) bool {
	vol := filepath.VolumeName(p)
	if vol == "" {
		return p == string(filepath.Separator)
	}
	rest := strings.TrimPrefix(p, vol)
	return rest == "" || rest == string(filepath.Separator)
}

func boolSetting(value any) (bool, error) {
	switch v := value.(type) {
	case nil:
		return false, nil
	case bool:
		return v, nil
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return false, fmt.Errorf("%w: 布尔配置项取值无法识别", datasource.ErrInvalidConfig)
		}
		return parsed, nil
	default:
		return false, fmt.Errorf("%w: 布尔配置项类型不正确", datasource.ErrInvalidConfig)
	}
}

// extensions 解析扩展名清单：支持 "pdf, md"、"pdf" 与数组三种写法。
func extensions(value any) (map[string]bool, error) {
	values, err := stringList(value)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(values))
	for _, v := range values {
		ext := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(v), "."))
		if ext == "" || strings.ContainsAny(ext, "/\\.*?,") || strings.ContainsFunc(ext, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}) {
			return nil, fmt.Errorf("%w: 扩展名「%s」不合法", datasource.ErrInvalidConfig, v)
		}
		out["."+ext] = true
	}
	return out, nil
}

// folderFilters 解析排除文件夹：按相对路径归一化为 '/' 分隔的小写形式。
func folderFilters(value any) ([]string, error) {
	values, err := stringList(value)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		rel := strings.Trim(strings.ReplaceAll(strings.TrimSpace(v), `\`, "/"), "/")
		rel = strings.ToLower(rel)
		if rel == "" || rel == "." || rel == ".." || strings.Contains(rel, "/../") || strings.HasSuffix(rel, "/..") {
			return nil, fmt.Errorf("%w: 排除文件夹「%s」不合法", datasource.ErrInvalidConfig, v)
		}
		out = append(out, rel)
	}
	sort.Strings(out)
	return out, nil
}

// patternFilters 解析文件名模式：逗号分隔的 glob（如 ~$*, *.draft.*）。
func patternFilters(value any) ([]string, error) {
	values, err := stringList(value)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		p := strings.ToLower(strings.TrimSpace(v))
		if p == "" {
			continue
		}
		// Windows 用户常把通配符写成 `synthesis\*.md`。Go 的 path.Match 会把
		// 反斜杠当转义符，`\*` 变成字面量星号，规则永远匹配不到。
		// 本地目录模式的 `\` 实际是路径分隔符，因此归一化成 `/`，而不是丢掉。
		p = strings.ReplaceAll(p, `\*`, "/*")
		p = strings.ReplaceAll(p, `\?`, "/?")
		p = strings.ReplaceAll(p, `\[`, "/[")
		if _, err := filepath.Match(p, "x"); err != nil {
			return nil, fmt.Errorf("%w: 文件名模式「%s」不合法", datasource.ErrInvalidConfig, v)
		}
		out = append(out, p)
	}
	return out, nil
}

func stringList(value any) ([]string, error) {
	switch v := value.(type) {
	case nil:
		return nil, nil
	case string:
		return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '\n' }), nil
	case []string:
		return v, nil
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%w: 列表配置项只能包含字符串", datasource.ErrInvalidConfig)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: 列表配置项类型不正确", datasource.ErrInvalidConfig)
	}
}

// sizeLimit 计算单文件上限：默认跟随系统 MAX_FILE_SIZE_MB，
// 数据源只能调小不能调大，避免绕过全局上传限制。
func scanEntryLimit(value any) (int, error) {
	if value == nil {
		return defaultMaxScanEntries, nil
	}
	v := 0
	switch n := value.(type) {
	case float64:
		v = int(n)
	case int:
		v = n
	case int64:
		v = int(n)
	case string:
		if strings.TrimSpace(n) == "" {
			return defaultMaxScanEntries, nil
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(n))
		if err != nil {
			return 0, fmt.Errorf("%w: 扫描条目上限必须是整数", datasource.ErrInvalidConfig)
		}
		v = parsed
	default:
		return 0, fmt.Errorf("%w: 扫描条目上限类型不正确", datasource.ErrInvalidConfig)
	}
	if v < maxScanEntriesMin || v > maxScanEntriesMax {
		return 0, fmt.Errorf("%w: 扫描条目上限需在 %d–%d 之间", datasource.ErrInvalidConfig,
			maxScanEntriesMin, maxScanEntriesMax)
	}
	return v, nil
}

func sizeLimit(value any) (int64, error) {
	system := utils.GetMaxFileSize()
	switch v := value.(type) {
	case nil:
		return system, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return system, nil
		}
		mb, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, fmt.Errorf("%w: 单文件上限必须是数字", datasource.ErrInvalidConfig)
		}
		return capLimit(int64(mb*1024*1024), system)
	case float64:
		return capLimit(int64(v*1024*1024), system)
	case int:
		return capLimit(int64(v)*1024*1024, system)
	case int64:
		return capLimit(v*1024*1024, system)
	default:
		return 0, fmt.Errorf("%w: 单文件上限类型不正确", datasource.ErrInvalidConfig)
	}
}

func capLimit(want, system int64) (int64, error) {
	if want <= 0 {
		return 0, fmt.Errorf("%w: 单文件上限必须大于 0", datasource.ErrInvalidConfig)
	}
	if system > 0 && want > system {
		return system, nil
	}
	return want, nil
}

// includes 判断扩展名是否在扫描范围内：
// 先过"系统是否支持解析"，再过用户白/黑名单。
// 不支持解析的文件即便被勾选也无法入库，这里直接跳过并计入统计。
func (c config) includes(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	if !utils.IsSupportedImportExtension(ext) {
		return false
	}
	if c.exclude[ext] {
		return false
	}
	return len(c.include) == 0 || c.include[ext]
}

// ignoreDir 判断目录是否被内置规则或用户排除规则命中。
func (c config) ignoreDir(rel string) bool {
	base := strings.ToLower(pathBase(rel))
	if builtinIgnoredDirs[base] || strings.HasPrefix(base, ".") {
		return true
	}
	lower := strings.ToLower(rel)
	for _, raw := range c.excludeFolders {
		f := strings.ToLower(strings.TrimSpace(raw))
		if f == "" {
			continue
		}
		// 不含 "/" 的是目录名：任何层级同名目录都应命中，面板文案是
		// “名称或相对路径”。只做整路径前缀匹配会漏掉嵌套目录，例如
		// 填写“三方系统参考资料”却匹配不到
		// G-工银投资/1.【产品功能需求】/三方系统参考资料。
		if !strings.Contains(f, "/") {
			if base == f {
				return true
			}
			continue
		}
		if lower == f || strings.HasPrefix(lower, f+"/") {
			return true
		}
	}
	return c.matchPattern(rel, base)
}

// exclusionReason 判断一个仍然存在于磁盘上的旧文件，为什么没有出现在本轮扫描。
// 只用于删除对账：命中规则的文件应标“已排除”，不能标“源文件缺失”。
func (c config) exclusionReason(rel string, info os.FileInfo) string {
	parts := strings.Split(rel, "/")
	if len(parts) > maxScanDepth {
		return "too_deep"
	}
	// [local-folder] 二开：文件本身或任一父目录带 Windows 隐藏/系统属性时，
	// 扫描器在 walk 阶段就直接跳过，既不入库也不产生事件。这里必须给出明确的
	// 排除原因，否则对账会把它当成"本轮瞬时漏扫"而保留原状态——结果是隐藏后
	// 的文档仍然带 enabled 继续被召回，与"隐藏即离开检索范围"的语义相反。
	// 取消隐藏后文件重新出现在扫描结果里，会走正常的更新/认领路径自动恢复。
	for i := 1; i <= len(parts); i++ {
		hidden := filepath.Join(c.root, filepath.FromSlash(strings.Join(parts[:i], "/")))
		if isHiddenAttr(hidden) {
			return "excluded_hidden"
		}
	}
	for i := 1; i < len(parts); i++ {
		if c.ignoreDir(strings.Join(parts[:i], "/")) {
			return "excluded_folder"
		}
	}
	base := strings.ToLower(parts[len(parts)-1])
	if c.matchPattern(rel, base) {
		return "excluded_name"
	}
	if !c.includes(base) {
		return "extension"
	}
	if c.limit > 0 && info.Size() > c.limit {
		return "too_large"
	}
	if info.Size() == 0 {
		return "empty"
	}
	return ""
}

// matchPattern 做大小写不敏感匹配。
// 不含分隔符的模式只匹配文件名（兼容旧配置：*.draft.* 同时挡住各级目录里的草稿）；
// 含 "/" 的模式按相对路径匹配（如 docs/*.docx），支持按目录限定。
func (c config) matchPattern(rel, base string) bool {
	rel = strings.ToLower(filepath.ToSlash(rel))
	for _, p := range c.excludePatterns {
		target := base
		if strings.Contains(p, "/") {
			target = rel
		}
		if ok, _ := pathpkg.Match(p, target); ok {
			return true
		}
	}
	return false
}

// scope 把游标绑定到根目录：换目录后旧游标失效，避免拿旧清单误删新目录的文档。
func (c config) scope() string {
	return hashScope(strings.ToLower(filepath.Clean(c.root)))
}

func pathBase(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func posixRel(root, abs string) (string, error) {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

func fileStamp(info os.FileInfo) string {
	return strconv.FormatInt(info.ModTime().UnixNano(), 10) + ":" + strconv.FormatInt(info.Size(), 10)
}

// ExcludedPath 是“保存新过滤规则后会被挡在扫描范围外”的一篇已登记文档。
// 供保存前影响面预览使用：这里只做只读 stat，不写游标、不动索引。
type ExcludedPath struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ExcludedPaths 用候选 settings 对已登记相对路径做一次只读分类。
// 只返回“文件仍在磁盘、但会被新规则挡住”的条目；已物理删除的条目不算在内。
func ExcludedPaths(settings map[string]interface{}, paths []string) ([]ExcludedPath, error) {
	cfg, err := parseConfig(&types.DataSourceConfig{Settings: settings})
	if err != nil {
		return nil, err
	}
	out := make([]ExcludedPath, 0)
	for _, p := range paths {
		info, statErr := os.Stat(filepath.Join(cfg.root, filepath.FromSlash(p)))
		if statErr != nil {
			continue
		}
		if reason := cfg.exclusionReason(p, info); reason != "" {
			out = append(out, ExcludedPath{Path: p, Reason: reason})
		}
	}
	return out, nil
}

// collapseRoots 把"选了父目录又选了子目录"折叠成父目录，避免同一文件被扫两遍。
// 空选择表示整个根目录。
func collapseRoots(ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	selected := make(map[string]bool, len(ids))
	for _, id := range ids {
		p, err := normalizeRel(id)
		if err != nil {
			return nil, err
		}
		selected[p] = true
	}
	var roots []string
	for p := range selected {
		covered := false
		for parent := p; parent != ""; {
			parent = relDir(parent)
			if selected[parent] {
				covered = true
				break
			}
		}
		if !covered {
			roots = append(roots, p)
		}
	}
	sort.Strings(roots)
	return roots, nil
}

// normalizeRel 归一化"相对根目录的子路径"：统一 '/'，拒绝 . / .. / 绝对路径。
func normalizeRel(p string) (string, error) {
	p = strings.Trim(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"), "/")
	if p == "" || p == "." {
		return "", nil
	}
	if filepath.IsAbs(p) || strings.Contains(p, ":") {
		return "", fmt.Errorf("%w: 子路径必须是相对路径", datasource.ErrInvalidConfig)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: 子路径不能包含 . 或 ..", datasource.ErrInvalidConfig)
		}
	}
	return p, nil
}

func relDir(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i]
	}
	return ""
}
