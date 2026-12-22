// Minute-level cadences are only offered for local folders: a read-only disk
// scan is cheap, while every cloud connector calls a remote API and does not
// belong on a 1-minute poll. Kept dependency-free so it can be unit tested.
export const LOCAL_FOLDER_SCHEDULE_PRESETS = [
  { key: 'schedule1min', value: '0 * * * * *' },
  { key: 'schedule5min', value: '0 */5 * * * *' },
  { key: 'schedule10min', value: '0 */10 * * * *' },
] as const

export const SHARED_SCHEDULE_PRESETS = [
  { key: 'schedule30min', value: '0 */30 * * * *' },
  { key: 'schedule1h', value: '0 0 * * * *' },
  { key: 'schedule6h', value: '0 0 */6 * * *' },
  { key: 'schedule12h', value: '0 0 */12 * * *' },
  { key: 'schedule24h', value: '0 0 2 * * *' },
] as const

// C12：本地目录是引用式登记，默认 30 分钟足够；5/10 分钟仍保留为手动选项，
// 避免新用户默认就把磁盘扫描压成分钟级。
export const LOCAL_FOLDER_DEFAULT_SCHEDULE = '0 */30 * * * *'
export const DEFAULT_SCHEDULE = '0 0 */6 * * *'

export function schedulePresetsFor(type: string): readonly { key: string; value: string }[] {
  return type === 'local_folder'
    ? [...LOCAL_FOLDER_SCHEDULE_PRESETS, ...SHARED_SCHEDULE_PRESETS]
    : SHARED_SCHEDULE_PRESETS
}

export function isMinuteLevelSchedule(schedule: string): boolean {
  return LOCAL_FOLDER_SCHEDULE_PRESETS.some((preset) => preset.value === schedule)
}
