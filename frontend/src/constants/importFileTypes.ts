// 可解析文件类型清单（按用途分组）。
//
// 这是 internal/utils/import_filetypes.go 中 supportedImportFileExtensions 的
// 前端镜像：两边必须保持一致，Go 侧才是权威口径（后端会用同一份清单做二次校验）。
// 本地目录数据源用它渲染"允许的文件类型"，勾选结果写入 settings.include_extensions。
export interface ImportFileTypeGroup {
  /** i18n 子键：datasource.localFolder.group.<key> */
  key: string
  /** 含点的小写扩展名 */
  extensions: string[]
}

export const IMPORT_FILE_TYPE_GROUPS: ImportFileTypeGroup[] = [
  {
    key: 'document',
    extensions: ['.pdf', '.doc', '.docx', '.docm', '.odt', '.rtf', '.epub', '.txt', '.md', '.markdown', '.html', '.htm', '.mhtml', '.xmind'],
  },
  {
    key: 'slides',
    extensions: ['.ppt', '.pptx', '.pptm', '.odp'],
  },
  {
    key: 'sheet',
    extensions: ['.xls', '.xlsx', '.xlsm', '.xlsb', '.ods', '.csv'],
  },
  {
    key: 'image',
    extensions: ['.png', '.jpg', '.jpeg', '.gif', '.bmp', '.tiff', '.webp'],
  },
  {
    key: 'audio',
    extensions: ['.mp3', '.wav', '.m4a', '.flac', '.ogg'],
  },
  {
    key: 'data',
    extensions: ['.json'],
  },
]

export const ALL_IMPORT_EXTENSIONS: string[] = IMPORT_FILE_TYPE_GROUPS.flatMap(g => g.extensions)
