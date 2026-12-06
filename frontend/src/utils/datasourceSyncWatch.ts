import { listDataSources } from '@/api/datasource'

/**
 * 数据源同步结束后，让知识库文档列表自己刷新。
 *
 * 官方前端只有数据源卡片自己在轮询同步日志，跑完不会通知文档列表，
 * 用户必须手动刷新才能看到新增/更新/失效的文档。这里做一个脱离组件
 * 生命周期的看护：触发同步后每 2 秒查一次数据源列表，直到没有 running
 * 的同步，再派发官方既有的 knowledgeFileUploaded 事件（与上传成功后的
 * 刷新走同一条链路）。
 *
 * 同一个知识库同时只保留一个看护，避免重复刷新；最长看护 5 分钟，
 * 超时也刷新一次，防止异常状态把轮询永久挂住。
 */
const WATCH_INTERVAL_MS = 2_000
const WATCH_MAX_TICKS = 150
// 触发接口返回时同步日志可能还没落库，第一轮很容易查不到 running。
// 至少看两轮（约 4 秒）再判断"没有同步在跑"，避免文档还没写入就刷新。
const WATCH_MIN_TICKS = 2
// 最多等 10 秒还没看到这一轮同步开始（定时任务/日志被清），就刷新一次收尾。
const WATCH_MAX_IDLE_TICKS = 5
const watching = new Map<string, number>()

export function watchDataSourceSync(kbId: string): void {
  if (!kbId || watching.has(kbId)) return

  let ticks = 0
  // 触发接口返回时新的同步日志可能还没落库。先记下每一条数据源当前的日志 ID，
  // 只有“看到 running”或“日志 ID 换了”才算这一轮同步真的开始过，避免拿上一轮
  // 的 success 误判成“已经跑完”。
  let baseline: Map<string, string> | null = null
  let sawRunning = false
  let sawNewLog = false

  const finish = () => {
    const timer = watching.get(kbId)
    if (timer !== undefined) {
      window.clearInterval(timer)
      watching.delete(kbId)
    }
    window.dispatchEvent(new CustomEvent('knowledgeFileUploaded', {
      detail: { kbId, settled: true },
    }))
  }

  const timer = window.setInterval(async () => {
    ticks += 1
    if (ticks > WATCH_MAX_TICKS) {
      finish()
      return
    }
    try {
      const res: any = await listDataSources(kbId)
      const list: any[] = res?.data || res || []
      const snapshot = new Map<string, string>()
      let running = false
      for (const ds of list) {
        const log = ds.latest_sync_log
        snapshot.set(String(ds.id), String(log?.id || ''))
        if (log?.status === 'running') running = true
      }

      if (baseline === null) {
        baseline = snapshot
      } else if (!sawNewLog) {
        for (const [id, logId] of snapshot) {
          if (logId && logId !== (baseline.get(id) || '')) {
            sawNewLog = true
            break
          }
        }
      }
      if (running) sawRunning = true

      const started = sawRunning || sawNewLog
      if (!running && started && ticks >= WATCH_MIN_TICKS) finish()
      // 至少看两轮还没开始，就不再等：可能同步是定时任务触发的，或日志被清理。
      if (!running && !started && ticks >= WATCH_MAX_IDLE_TICKS) finish()
    } catch {
      // 查询失败不当作同步结束，下一轮再试；由最大时长兜底。
    }
  }, WATCH_INTERVAL_MS)

  watching.set(kbId, timer)
}
