import { listDataSources } from '@/api/datasource'
import { watchDataSourceSync } from '@/utils/datasourceSyncWatch'

// 页面级“定时同步”看护：设置面板关着时，定时任务跑完也要让列表自己更新。
// 空闲 60 秒一次（与右上角通知铃铛同频），页面隐藏时完全不发请求；
// 一旦发现某条数据源正在同步，就交给 datasourceSyncWatch 以 2 秒节奏盯着，
// 避免为了“尽快看到完成”把空闲轮询也压到几秒一次。
const POLL_MS = 60_000

interface PollState {
  stop: () => void
}

const running = new Map<string, PollState>()

export function startDatasourceSyncPoll(kbId: string): void {
  if (!kbId || running.has(kbId)) return

  let stopped = false
  let inFlight = false
  let initialized = false
  let timer: ReturnType<typeof setInterval> | undefined
  const baseline = new Map<string, string>()

  const refresh = () => {
    window.dispatchEvent(new CustomEvent('knowledgeFileUploaded', {
      detail: { kbId, settled: true },
    }))
  }

  const tick = async () => {
    if (stopped || inFlight || document.visibilityState === 'hidden') return
    inFlight = true
    try {
      const res: any = await listDataSources(kbId)
      const list = Array.isArray(res) ? res : (res?.data ?? [])
      let changed = false
      let watching = false
      for (const ds of list) {
        const log = ds?.latest_sync_log
        const id = String(log?.id || '')
        if (!id) continue
        const prev = baseline.get(ds.id)
        if (log.status === 'running') {
          baseline.set(ds.id, id)
          if (prev !== id) {
            // 正在跑：交给 2 秒看护，结束时由它派发刷新。
            watchDataSourceSync(kbId)
            watching = true
          }
          continue
        }
        if (prev !== id) {
          baseline.set(ds.id, id)
          // 首次取基线不算变化；之后出现新的已结束日志才刷新。
          if (initialized || prev) changed = true
        }
      }
      initialized = true
      if (changed && !watching) refresh()
    } catch {
      // 轮询失败静默：下一轮再试，不打扰用户。
    } finally {
      inFlight = false
    }
  }

  const onVisible = () => {
    if (document.visibilityState === 'visible') void tick()
  }

  const state: PollState = {
    stop: () => {
      stopped = true
      clearInterval(timer)
      document.removeEventListener('visibilitychange', onVisible)
      running.delete(kbId)
    },
  }
  running.set(kbId, state)

  void tick()
  timer = setInterval(() => { void tick() }, POLL_MS)
  document.addEventListener('visibilitychange', onVisible)
}

export function stopDatasourceSyncPoll(kbId: string): void {
  running.get(kbId)?.stop()
}
