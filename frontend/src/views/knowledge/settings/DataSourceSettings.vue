<script setup lang="ts">
import { ref, computed, watch, onMounted, onBeforeUnmount } from 'vue'
import { MessagePlugin, DialogPlugin } from 'tdesign-vue-next'
import { useI18n } from 'vue-i18n'
import { useConnectorLabel } from '@/composables/useConnectorLabel'
import {
  listDataSources,
  deleteDataSource,
  triggerSync,
  rebuildDataSource,
  purgeMissingDocuments,
  getLocalFolderStatus,
  pauseDataSource,
  resumeDataSource,
  type DataSource,
} from '@/api/datasource'
import { humanizeCron, relativeTime } from '@/utils/cronHumanize'
import { watchDataSourceSync } from '@/utils/datasourceSyncWatch'
import DataSourceEditorDialog from './DataSourceEditorDialog.vue'
import DataSourceSyncLogs from './DataSourceSyncLogs.vue'
import DataSourceTypeIcon from './DataSourceTypeIcon.vue'
import { useAuthStore } from '@/stores/auth'
import { useAssistantDataChange } from '@/utils/assistantDataChange'

const props = defineProps<{ kbId: string }>()
const emit = defineEmits<{ (e: 'count', value: number): void }>()
const { t } = useI18n()
const authStore = useAuthStore()

// 后端 /datasource 的 list/logs 是 Viewer+，但所有写操作（POST/PUT/DELETE
// 以及 sync/pause/resume/validate）都是 Admin+。低权限用户保留只读视图，
// 增删改和触发同步全部隐藏，而不是按下去再撞 403。
const canManageDataSource = computed(() => authStore.hasRole('admin'))

const dataSources = ref<DataSource[]>([])
const loading = ref(false)
const editorVisible = ref(false)
const editingDs = ref<DataSource | null>(null)
const logsVisible = ref(false)
const logsDsId = ref('')
const logsDsName = ref('')
const logsDsType = ref('')
const pollTimer = ref<number | null>(null)
const localStatus = ref<Record<string, any>>({})
// [FG-2] 本次「立即同步」从点击到出回执之间的占位状态（见 handleSync 注释）。
const pendingSync = ref<Record<string, true>>({})
// 每个数据源上一次触发的时间戳，仅用于 4 秒内的误连点防护。
const lastSyncTriggerAt = ref<Record<string, number>>({})

function stopPolling() {
  if (pollTimer.value !== null) {
    window.clearTimeout(pollTimer.value)
    pollTimer.value = null
  }
}

function schedulePolling() {
  stopPolling()
  pollTimer.value = window.setTimeout(() => {
    loadList(true)
  }, 3000)
}

async function loadList(silent = false) {
  if (!silent) loading.value = true
  try {
    const res = await listDataSources(props.kbId)
    dataSources.value = res?.data || res || []
    if (editingDs.value) {
      const updated = dataSources.value.find(d => d.id === editingDs.value?.id)
      if (updated) editingDs.value = updated
    }
    emit('count', dataSources.value.length)
    void loadLocalStatuses()

    // 有同步在跑 → 交给独立的看护去等它结束，然后通知文档列表刷新。
    if (dataSources.value.some(ds => ds.latest_sync_log?.status === 'running')) {
      watchDataSourceSync(props.kbId)
    }

    const hasRunningSync = dataSources.value.some(ds => ds.latest_sync_log?.status === 'running')
    if (hasRunningSync) {
      schedulePolling()
    } else {
      stopPolling()
    }
  } catch (e: any) {
    console.error(e)
  } finally {
    if (!silent) loading.value = false
  }
}

async function loadLocalStatuses() {
  const local = dataSources.value.filter(ds => ds.type === 'local_folder')
  if (!local.length) return
  const results = await Promise.all(
    local.map(async (ds) => {
      try {
        const res: any = await getLocalFolderStatus(ds.id)
        return [ds.id, res?.data?.data || res?.data || null] as const
      } catch {
        return [ds.id, null] as const
      }
    }),
  )
  const next: Record<string, any> = {}
  for (const [id, status] of results) {
    if (status) next[id] = status
  }
  localStatus.value = next
}

function openCreate() {
  editingDs.value = null
  editorVisible.value = true
}

function openEdit(ds: DataSource) {
  editingDs.value = ds
  editorVisible.value = true
}

function openLogs(ds: DataSource) {
  logsDsId.value = ds.id
  logsDsName.value = ds.name
  logsDsType.value = ds.type
  logsVisible.value = true
}

async function removeDataSource(ds: DataSource) {
  try {
    await deleteDataSource(ds.id)
    MessagePlugin.success(t('datasource.deleteSuccess'))
    await loadList()
  } catch (e: any) {
    MessagePlugin.error(e?.message || e?.error || t('datasource.deleteFailed'))
  }
}

// [FG-2] 「立即同步」的回执与防重。
//
// 现场成因（2026-12-28 22:09，见 45 号总账 FG-2 行）：本地目录没有变化时，
// 一次同步任务 25.88ms 就跑完了（created/updated/skipped 全 0）。于是
//   ① 按钮上"同步中"几乎闪不出来，用户看到的只是"点了一下什么都没发生"；
//   ② 上游 0.9.1 的 datasource_service.enqueueSync 已不再用 409 拒绝重复触发
//      （ErrSyncAlreadyRunning 全仓只剩注释），所以"连点也没提示"不是被拦，
//      而是根本没有任何反馈。
// 因此这里做成三段口径，各自含义不同，不要混：
//   ① 真的在跑（服务端 latest_sync_log.status === 'running'）或刚提交未落地
//      → 「已有同步任务正在运行」；
//   ② 上一次触发还在 SYNC_REPEAT_GUARD_MS 内（典型是手抖连点） → 「同步刚刚已
//      提交」；这条只管"别把一次点击变成两条同步日志"，不影响正常的再次同步；
//   ③ 同步结束 → 用真实日志状态给带计数的回执。耗时长的同步按真实结束时间弹，
//      不按固定延时；轮询预算用完仍没结束，就明确说"仍在进行、去日志看进度"，
//      绝不在没结束时假装完成。
const SYNC_MIN_FEEDBACK_MS = 800
// 前 SYNC_FAST_POLL_MAX 次用快节奏（覆盖绝大多数毫秒级/秒级同步）。
const SYNC_FAST_POLL_MS = 1200
const SYNC_FAST_POLL_MAX = 15
// 之后降频，总预算约 8 分钟，够覆盖整库重扫这类长任务。
const SYNC_SLOW_POLL_MS = 4000
const SYNC_SLOW_POLL_MAX = 120
// 同一数据源两次触发的间隔下限：只防误连点，不做业务节流。
const SYNC_REPEAT_GUARD_MS = 4000

function sleep(ms: number) {
  return new Promise<void>(resolve => window.setTimeout(resolve, ms))
}

function isSyncPending(ds: DataSource) {
  return Boolean(pendingSync.value[ds.id])
}

function markSyncPending(id: string, on: boolean) {
  const next = { ...pendingSync.value }
  if (on) next[id] = true
  else delete next[id]
  pendingSync.value = next
}

function isSyncBusy(ds: DataSource) {
  return isSyncRunning(ds) || isSyncPending(ds)
}

// reportSyncResult 等这次触发的同步日志收口，然后给一条带计数的回执。
// 只读 GET /datasource，不动任何状态；查不到（比如日志被清理）就静默结束，
// 由卡片上的状态与日志页作为权威来源。
async function reportSyncResult(dsId: string, logId: string) {
  const budget = SYNC_FAST_POLL_MAX + SYNC_SLOW_POLL_MAX
  for (let i = 0; i < budget; i += 1) {
    await sleep(i < SYNC_FAST_POLL_MAX ? SYNC_FAST_POLL_MS : SYNC_SLOW_POLL_MS)
    let list: DataSource[] = []
    try {
      const res: any = await listDataSources(props.kbId)
      list = res?.data || res || []
    } catch {
      return
    }
    const ds = list.find(item => item.id === dsId)
    const log = ds?.latest_sync_log
    // 日志还没写进 latest_sync_log（刚好在提交瞬间）：继续等。
    if (!log) continue
    // 已经有更新的日志了：说明这次触发被后续任务覆盖/去重，不再追。
    if (log.id !== logId) {
      if (log.status !== 'running') return
      continue
    }
    if (log.status === 'running') continue
    if (log.status === 'failed' || log.status === 'canceled') {
      MessagePlugin.error(
        t('datasource.syncDoneFailed', { message: log.error_message || '-' }),
      )
      return
    }
    MessagePlugin.success(
      t('datasource.syncDone', {
        created: log.items_created ?? 0,
        updated: log.items_updated ?? 0,
        deleted: log.items_deleted ?? 0,
        skipped: log.items_skipped ?? 0,
      }),
    )
    return
  }
  // 预算用完仍在跑：不谎报完成，指向日志页。
  MessagePlugin.info(t('datasource.syncStillRunning'))
}

async function handleSync(ds: DataSource) {
  // 真在跑 / 刚提交还没落地：明确告知，而不是让 disabled 把点击吃掉
  // （用户会判定"没反应"，2026-12-28 现场就是这么反馈的）。
  if (isSyncBusy(ds)) {
    MessagePlugin.info(t('datasource.syncAlreadyRunning'))
    return
  }
  const last = lastSyncTriggerAt.value[ds.id] || 0
  if (Date.now() - last < SYNC_REPEAT_GUARD_MS) {
    MessagePlugin.info(t('datasource.syncJustTriggered'))
    return
  }
  lastSyncTriggerAt.value = { ...lastSyncTriggerAt.value, [ds.id]: Date.now() }
  markSyncPending(ds.id, true)
  try {
    const res: any = await triggerSync(ds.id)
    const logId = String(res?.id || res?.data?.id || '')
    MessagePlugin.success(t('datasource.syncTriggered'))
    // 最少停留 SYNC_MIN_FEEDBACK_MS：否则 26ms 的同步会让"同步中"完全看不见。
    await sleep(SYNC_MIN_FEEDBACK_MS)
    // 脱开组件的看护：即使马上关掉设置面板，同步跑完后列表也会自己刷新。
    watchDataSourceSync(props.kbId)
    await loadList(true)
    // 触发接口返回时日志可能还没落库，补一次 3 秒后的复查刷新卡片状态。
    schedulePolling()
    if (logId) void reportSyncResult(ds.id, logId)
  } catch (e: any) {
    // 上游已不再用 409 拒绝重复触发，这段保留只为兼容旧后端/旧分支；
    // 真遇到 409 也要按"正在同步中"解释，而不是报"同步失败"。
    if (e?.status === 409) {
      MessagePlugin.warning(t('datasource.syncAlreadyRunning'))
      return
    }
    MessagePlugin.error(e?.message || e?.error || t('datasource.syncFailed'))
  } finally {
    markSyncPending(ds.id, false)
  }
}

// [local-folder] 二开：低频维护动作。全量重建要二次确认（不可撤销、会重解析全部文件），
// 补跑失败文档代价小，也保留一次确认以免误触。
function confirmRebuild(ds: DataSource, scope: 'all' | 'failed') {
  const isAll = scope === 'all'
  // 暂停只停定时轮询：这里再明确一次，避免用户以为"点了暂停却还在跑"是 bug。
  const pausedNote = ds.status === 'paused' ? `\n\n${t('datasource.rebuildWhilePaused')}` : ''
  const dialog = DialogPlugin.confirm({
    header: isAll ? t('datasource.rebuildAllConfirmTitle') : t('datasource.rebuildFailedConfirmTitle'),
    body: (isAll
      ? t('datasource.rebuildAllConfirm', { name: ds.name })
      : t('datasource.rebuildFailedConfirm')) + pausedNote,
    confirmBtn: { content: isAll ? t('datasource.rebuildAll') : t('datasource.rebuildFailed'), theme: isAll ? 'danger' : 'primary' },
    cancelBtn: { content: t('common.cancel') },
    onConfirm: async () => {
      dialog.destroy()
      try {
        const res: any = await rebuildDataSource(ds.id, scope)
        if (isAll) {
          MessagePlugin.success(t('datasource.rebuildAllTriggered'))
          watchDataSourceSync(props.kbId)
          await loadList(true)
          schedulePolling()
        } else {
          const count = Number(res?.reparsed ?? res?.data?.reparsed ?? 0)
          if (count > 0) {
            MessagePlugin.success(t('datasource.rebuildFailedDone', { count }))
            await loadList(true)
            schedulePolling()
          } else {
            MessagePlugin.info(t('datasource.rebuildFailedNone'))
          }
        }
      } catch (e: any) {
        const msg = e?.message || e?.error || ''
        MessagePlugin.error(/already running|运行中/i.test(msg) ? t('datasource.rebuildBusy') : msg || t('datasource.syncFailed'))
      }
    },
  })
}

function usesImmediatePurge(ds: DataSource) {  return ds.type === 'local_folder'
    && Number((ds.config as any)?.settings?.missing_retention_days) === -1
}

async function handlePurgeMissing(ds: DataSource) {
  // "立即清理"档位下不会积累失效文档，入口本身隐藏，这里再兜一层防止误触。
  if (usesImmediatePurge(ds)) return
  try {
    const preview: any = await purgeMissingDocuments(ds.id, true)
    const count = Number(preview?.purged || 0)
    if (!count) {
      // 干跑为 0 不一定是“没有失效文档”：更常见的是文档还在保留期内。
      // 这里补一次状态查询，把“几篇未到期、保留几天、最早何时到期”讲清楚。
      const rawStatus: any = await getLocalFolderStatus(ds.id, 1)
      const detail: any = rawStatus?.data?.data || rawStatus?.data || {}
      const missing = Number(detail.missing || 0)
      const days = Number(detail.retention_days ?? 0)
      if (missing > 0 && days > 0) {
        const earliest = detail.next_expiry_at
          ? new Date(detail.next_expiry_at).toLocaleString()
          : ''
        MessagePlugin.info(t('datasource.localFolder.purgeMissingNonePending', {
          missing,
          days,
          time: earliest,
        }))
      } else {
        MessagePlugin.info(t('datasource.localFolder.purgeMissingNone'))
      }
      return
    }
    const status: any = await getLocalFolderStatus(ds.id, 20)
    const detail = status?.data?.data || status?.data || {}
    const files = (detail.items || [])
      .filter((item: any) => item.expired)
      .slice(0, 10)
      .map((item: any) => item.title || item.external_id)
      .filter(Boolean)
    let body = t('datasource.localFolder.purgeMissingConfirm', {
      name: ds.name,
      count,
      days: Number((ds.config as any)?.settings?.missing_retention_days ?? 30),
    })
    if (files.length) {
      body += `\n\n${t('datasource.localFolder.purgeMissingList', { files: files.join('、') })}`
    }
    const dialog = DialogPlugin.confirm({
      header: t('datasource.localFolder.purgeMissing'),
      body,
      confirmBtn: { content: t('datasource.localFolder.purgeMissing'), theme: 'danger' },
      onConfirm: async () => {
        dialog.destroy()
        try {
          const res: any = await purgeMissingDocuments(ds.id, false)
          MessagePlugin.success(
            t('datasource.localFolder.purgeMissingDone', { count: Number(res?.purged || 0) }),
          )
          loadList()
        } catch (e: any) {
          MessagePlugin.error(e?.message || e?.error || t('datasource.syncFailed'))
        }
      },
    })
  } catch (e: any) {
    MessagePlugin.error(
      t('datasource.localFolder.purgeMissingDryRunFail', { error: e?.message || e?.error || '' }),
    )
  }
}

async function handlePause(ds: DataSource) {
  try {
    await pauseDataSource(ds.id)
    MessagePlugin.success(t('datasource.pausedToast'))
    loadList()
  } catch (e: any) {
    MessagePlugin.error(e?.message || e?.error || t('datasource.pauseFailed'))
  }
}

async function handleResume(ds: DataSource) {
  try {
    await resumeDataSource(ds.id, ds.type)
    MessagePlugin.success(t('datasource.resumed'))
    loadList()
  } catch (e: any) {
    MessagePlugin.error(ds.type === 'wecom_drive' && e?.$httpStatus === 429
      ? t('datasource.wecomDrive.rateLimited')
      : e?.message || e?.error || t('datasource.resumeFailed'))
  }
}

function statusLabel(ds: DataSource) {
  // 暂停只停“后续定时同步”；已经在跑的一轮会继续收尾（有明确的数据一致性
  // 原因，不能半路丢断点）。两个状态同时出现时把语义写清楚，避免看起来像 bug。
  if (ds.status === 'paused' && isSyncRunning(ds)) {
    return t('datasource.status.pausedSyncDraining')
  }
  return t(`datasource.status.${ds.status}`)
}

// Shared with DataSourceTypeIcon: the icon's alt text and this subtitle have to
// name a connector the same way. The helper moved to a composable because the
// inline `t(key) || type` it replaced never fell back — vue-i18n echoes the key
// back for a missing message — so a connector with no translation (the registry
// ships several) rendered as "datasource.connector.github".
const { connectorLabel } = useConnectorLabel()

function syncModeLabel(mode: string) {
  return t(`datasource.syncMode.${mode}`)
}

function scheduleLabel(cron: string) {
  return humanizeCron(cron, t)
}

function lastSyncTime(ds: DataSource) {
  return relativeTime(ds.last_sync_at, t)
}

function lastSyncFullTime(ds: DataSource) {
  if (!ds.last_sync_at) return ''
  return new Date(ds.last_sync_at).toLocaleString()
}

// Pills may describe an older run than the "上次同步" time (the newest run can
// be a 0-change minute check). Show that run's own time on hover so the number
// and its timestamp never disagree.
function headlineSyncFullTime(ds: DataSource) {
  const log = ds.headline_sync_log || ds.latest_sync_log
  const at = log?.finished_at || log?.started_at
  if (!at) return ''
  return new Date(at).toLocaleString()
}

function syncResultPills(ds: DataSource) {
  // Pills show the last run that actually moved files, so a minute-level
  // schedule idling at "0 changes" does not erase the last visible result.
  // Status and time still come from latest_sync_log.
  const log = ds.headline_sync_log || ds.latest_sync_log
  if (!log) return []
  const pills: { text: string; cls: string }[] = []
  if (log.items_created > 0) pills.push({ text: `+${log.items_created}`, cls: 'created' })
  if (log.items_updated > 0) pills.push({ text: `~${log.items_updated}`, cls: 'updated' })
  if (log.items_deleted > 0) pills.push({ text: `-${log.items_deleted}`, cls: 'deleted' })
  if (log.items_failed > 0) pills.push({ text: `${log.items_failed} ${t('datasource.logMetric.failed')}`, cls: 'failed' })
  if (log.items_skipped > 0) pills.push({ text: `${log.items_skipped} ${t('datasource.logMetric.skipped')}`, cls: 'skipped' })
  return pills
}

function lastSyncStatusLabel(ds: DataSource) {
  const log = ds.latest_sync_log
  if (!log) return '--'
  return t(`datasource.logStatus.${log.status}`)
}

function retryHint(ds: DataSource) {
  if (ds.status !== 'error' || !ds.error_retry_at) return ''
  const at = new Date(ds.error_retry_at)
  if (isNaN(at.getTime())) return ''
  return t('datasource.autoRetryAt', { time: at.toLocaleString() })
}

function isSyncRunning(ds: DataSource) {
  return ds.latest_sync_log?.status === 'running'
}

function onEditorSaved() {
  editorVisible.value = false
  loadList()
}

onMounted(loadList)
watch(logsVisible, (open, wasOpen) => {
  if (!open && wasOpen) void loadList(true)
})
useAssistantDataChange(() => { void loadList(true) }, { areas: ['data_source'] })
onBeforeUnmount(stopPolling)
</script>

<template>
  <div class="ds-settings">
    <div class="section-header">
      <h2>{{ t('datasource.title') }}</h2>
      <p class="section-description">{{ t('datasource.description') }}</p>
    </div>

    <t-loading :loading="loading" size="small" class="ds-list-loading">
      <div
        v-if="!loading && dataSources.length === 0 && !canManageDataSource"
        class="empty-state"
      >
        <t-empty :description="t('datasource.empty')" />
      </div>

      <div v-else-if="!loading" class="ds-grid">
        <component
          :is="canManageDataSource ? 'button' : 'div'"
          v-for="ds in dataSources"
          :key="ds.id"
          :type="canManageDataSource ? 'button' : undefined"
          :class="['ds-card', `ds-card--${ds.type}`, { 'ds-card--clickable': canManageDataSource }]"
          @click="canManageDataSource ? openEdit(ds) : undefined"
        >
          <div class="ds-card__badge">
            <DataSourceTypeIcon :type="ds.type" variant="badge" />
          </div>
          <div class="ds-card__body">
            <div class="ds-card__header">
              <h3 class="ds-card__title" :title="ds.name">{{ ds.name }}</h3>
              <div class="ds-card__actions" @click.stop>
                <t-dropdown trigger="click" :min-column-width="140" attach="body">
                  <t-button
                    variant="text"
                    shape="square"
                    size="small"
                    class="ds-card__action-btn"
                    @click.stop
                  >
                    <template #icon><t-icon name="ellipsis" /></template>
                  </t-button>
                  <template #dropdown>
                    <t-dropdown-menu>
                      <t-dropdown-item v-if="canManageDataSource" @click="openEdit(ds)">
                        <t-icon name="edit" /> {{ t('datasource.edit') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-if="canManageDataSource"
                        @click="handleSync(ds)"
                      >
                        <t-icon name="refresh" :class="{ 'ds-icon-spin': isSyncBusy(ds) }" />
                        {{ isSyncBusy(ds) ? t('datasource.logStatus.running') : t('datasource.syncNow') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-if="canManageDataSource && ds.type === 'local_folder'"
                        :disabled="isSyncRunning(ds)"
                        @click="confirmRebuild(ds, 'all')"
                      >
                        <t-icon name="refresh" /> {{ t('datasource.rebuildAll') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-if="canManageDataSource && ds.type === 'local_folder'"
                        @click="confirmRebuild(ds, 'failed')"
                      >
                        <t-icon name="rollback" /> {{ t('datasource.rebuildFailed') }}
                      </t-dropdown-item>
                      <t-dropdown-item @click="openLogs(ds)">
                        <t-icon name="root-list" /> {{ t('datasource.logs') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-if="canManageDataSource && ds.type === 'local_folder' && !usesImmediatePurge(ds)"
                        :disabled="isSyncRunning(ds)"
                        @click="handlePurgeMissing(ds)"
                      >
                        <t-icon name="delete" /> {{ t('datasource.localFolder.purgeMissing') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-if="canManageDataSource && ds.status === 'active'"
                        @click="handlePause(ds)"
                      >
                        <t-icon name="pause-circle" /> {{ t('datasource.pause') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-else-if="canManageDataSource && ds.status === 'paused'"
                        @click="handleResume(ds)"
                      >
                        <t-icon name="play-circle" /> {{ t('datasource.resume') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-if="canManageDataSource"
                        theme="error"
                        class="ds-dropdown-delete-item"
                      >
                        <t-popconfirm
                          :content="ds.type === 'local_folder' ? t('datasource.localFolder.unbindConfirm') : t('datasource.deleteConfirm')"
                          :confirm-btn="{ content: ds.type === 'local_folder' ? t('datasource.localFolder.unbind') : t('datasource.delete'), theme: 'danger' }"
                          :cancel-btn="{ content: t('common.cancel') }"
                          placement="left"
                          attach="body"
                          @confirm="removeDataSource(ds)"
                        >
                          <span class="ds-dropdown-delete-trigger" @click.stop>
                            <t-icon name="delete" />
                            <span>{{ ds.type === 'local_folder' ? t('datasource.localFolder.unbind') : t('datasource.delete') }}</span>
                          </span>
                        </t-popconfirm>
                      </t-dropdown-item>
                    </t-dropdown-menu>
                  </template>
                </t-dropdown>
              </div>
            </div>
            <p class="ds-card__subtitle">
              {{ connectorLabel(ds.type) }} · {{ syncModeLabel(ds.sync_mode) }}
              <span class="ds-card__sep">·</span>
              <span class="ds-card__status" :class="`ds-card__status--${ds.status}`">
                <span class="ds-status-dot" aria-hidden="true" />
                {{ statusLabel(ds) }}
              </span>
            </p>
            <p class="ds-card__detail">
              {{ scheduleLabel(ds.sync_schedule) }}
              <span class="ds-card__sep">·</span>
              <t-tooltip :content="lastSyncFullTime(ds)" :disabled="!lastSyncFullTime(ds)">
                <span>{{ lastSyncTime(ds) || '--' }}</span>
              </t-tooltip>
              <template v-if="ds.latest_sync_log">
                <span class="ds-card__sep">·</span>
                <span
                  class="ds-card__sync-result"
                  :class="`ds-card__sync-result--${ds.latest_sync_log.status}`"
                >
                  {{ lastSyncStatusLabel(ds) }}
                </span>
                <span
                  v-for="pill in syncResultPills(ds)"
                  :key="pill.cls"
                  class="ds-card__metric"
                  :title="headlineSyncFullTime(ds)"
                >{{ pill.text }}</span>
              </template>
            </p>
            <div v-if="localStatus[ds.id] && (localStatus[ds.id].missing || localStatus[ds.id].excluded)" class="ds-card__local-status">
              <span v-if="localStatus[ds.id].missing" class="ds-card__local-status--missing">
                {{ t('datasource.localFolder.statusMissing', { count: localStatus[ds.id].missing }) }}
              </span>
              <span v-if="localStatus[ds.id].excluded" class="ds-card__local-status--excluded">
                {{ t('datasource.localFolder.statusExcluded', { count: localStatus[ds.id].excluded }) }}
              </span>
            </div>
            <div v-if="ds.error_message" class="ds-card__error">
              <t-icon name="error-circle-filled" size="14px" />
              <span>{{ ds.error_message }}</span>
            </div>
            <div v-if="retryHint(ds)" class="ds-card__retry">
              <t-icon name="time" size="14px" />
              <span>{{ retryHint(ds) }}</span>
            </div>
          </div>
        </component>

        <button
          v-if="canManageDataSource"
          type="button"
          class="ds-card ds-card--add"
          @click="openCreate"
        >
          <span class="ds-card--add__icon" aria-hidden="true">
            <t-icon name="add" />
          </span>
          <span class="ds-card--add__label">{{ t('datasource.add') }}</span>
        </button>
      </div>
    </t-loading>

    <DataSourceEditorDialog
      v-model:visible="editorVisible"
      :kb-id="kbId"
      :data-source="editingDs"
      @refresh="loadList(true)"
      @saved="onEditorSaved"
    />

    <DataSourceSyncLogs
      v-model:visible="logsVisible"
      :data-source-id="logsDsId"
      :data-source-name="logsDsName"
      :data-source-type="logsDsType"
    />
  </div>
</template>

<style scoped lang="less">
@import './datasource-surface.less';
.ds-settings {
  width: 100%;
}

.section-header {
  margin-bottom: 28px;

  h2 {
    font-size: var(--app-text-3xl);
    font-weight: 600;
    color: var(--td-text-color-primary);
    margin: 0 0 8px 0;
  }

  .section-description {
    font-size: var(--app-text-base);
    color: var(--td-text-color-secondary);
    margin: 0;
    line-height: 1.6;
  }
}

.ds-list-loading {
  min-height: 120px;
}

.empty-state {
  padding: 32px 0;
}

.ds-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(320px, 1fr));
  gap: 12px;

  .ds-card--add {
    width: 100%;
    height: 100%;
  }
}

.ds-card {
  position: relative;
  display: flex;
  align-items: flex-start;
  gap: 12px;
  padding: 14px 16px;
  .ds-surface-card();
  text-align: left;
  font: inherit;
  color: inherit;
  min-width: 0;

  &--clickable {
    cursor: pointer;
    width: 100%;
    .ds-surface-card--interactive();
  }

  &--add {
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 8px;
    min-height: 68px;
    border-style: dashed;
    background: transparent;
    color: var(--td-text-color-placeholder);
    cursor: pointer;
    width: 100%;

    &:hover,
    &:focus-visible {
      color: var(--td-brand-color);
      border-color: var(--td-brand-color);
      background: color-mix(in srgb, var(--td-brand-color) 6%, transparent);
      box-shadow: none;
    }

    &:focus-visible {
      outline: 2px solid var(--td-brand-color);
      outline-offset: 2px;
    }

    &__icon {
      display: flex;
      align-items: center;
      justify-content: center;
      width: 32px;
      height: 32px;
      border-radius: var(--app-radius-md);
      background: color-mix(in srgb, var(--td-brand-color) 10%, transparent);
      color: var(--td-brand-color);
      font-size: var(--app-text-2xl);
    }

    &__label {
      font-size: var(--app-text-md);
      font-weight: 500;
      line-height: 1.4;
    }
  }

  &__badge {
    flex-shrink: 0;
    width: 36px;
    height: 36px;
    border-radius: 9px;
    display: flex;
    align-items: center;
    justify-content: center;
    margin-top: 1px;
    font-size: var(--app-text-lg);
    font-weight: 600;
    letter-spacing: 0.02em;
    background: color-mix(in srgb, var(--td-brand-color) 12%, transparent);
    color: #07c05f;
    overflow: hidden;
  }

  &--feishu .ds-card__badge,
  &--notion .ds-card__badge,
  &--yuque .ds-card__badge,
  &--ima .ds-card__badge,
  &--rss .ds-card__badge {
    background: var(--td-bg-color-container);
    box-shadow: inset 0 0 0 1px var(--td-component-stroke);
  }

  &__body {
    flex: 1;
    min-width: 0;
  }

  &__header {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
  }

  &__title {
    flex: 1;
    min-width: 0;
    margin: 0;
    font-size: var(--app-text-base);
    font-weight: 600;
    line-height: 1.4;
    color: var(--td-text-color-primary);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__subtitle {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 4px;
    margin: 2px 0 0;
    font-size: var(--app-text-sm);
    line-height: 1.5;
    color: var(--td-text-color-secondary);
    min-width: 0;
  }

  &__status {
    display: inline-flex;
    align-items: center;
    gap: 4px;

    &--active {
      color: var(--td-success-color);
    }

    &--paused {
      color: var(--td-warning-color);
    }

    &--error {
      color: var(--td-error-color);
    }
  }

  &__detail {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 4px;
    margin: 4px 0 0;
    font-size: var(--app-text-sm);
    line-height: 1.45;
    color: var(--td-text-color-placeholder);
    min-width: 0;
  }

  &__sync-result {
    font-weight: 500;
    color: var(--td-text-color-secondary);

    &--success {
      color: var(--td-success-color);
    }

    &--failed {
      color: var(--td-error-color);
    }

    &--running {
      color: var(--td-brand-color);
    }

    &--partial {
      color: var(--td-warning-color);
    }
  }

  &__metric {
    font-size: var(--app-text-xs);
    font-variant-numeric: tabular-nums;
    color: var(--td-text-color-disabled);
  }

  &__sep {
    color: var(--td-text-color-disabled);
    user-select: none;
  }

  &__error {
    display: flex;
    align-items: flex-start;
    gap: 6px;
    margin-top: 8px;
    padding: 8px 10px;
    border-radius: var(--app-radius-sm);
    background: var(--td-error-color-1);
    color: var(--td-error-color);
    font-size: var(--app-text-sm);
    line-height: 1.45;
    text-align: left;
  }

  &__retry {
    display: flex;
    align-items: center;
    gap: 4px;
    margin-top: 6px;
    font-size: var(--app-text-xs);
    line-height: 1.4;
    color: var(--td-warning-color);
  }

  &__local-status {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
    margin-top: 6px;
    font-size: var(--app-text-xs);

    span {
      padding: 1px 8px;
      border-radius: 999px;
      background: var(--td-bg-color-secondarycontainer);
      color: var(--td-text-color-secondary);
    }

    &--missing {
      background: var(--td-warning-color-1);
      color: var(--td-warning-color);
    }

    &--excluded {
      background: var(--td-bg-color-secondarycontainer);
      color: var(--td-text-color-placeholder);
    }
  }

  &__actions {
    flex-shrink: 0;
    display: flex;
    align-items: center;
    gap: 2px;
    margin-left: auto;
  }

  &__action-btn {
    flex-shrink: 0;
    padding: 2px;
    opacity: 0;
    color: var(--td-text-color-placeholder);
    transition: opacity var(--app-motion-fast) ease, color var(--app-motion-fast) ease;

    &:hover,
    &:focus-visible {
      background: var(--td-bg-color-secondarycontainer);
      color: var(--td-text-color-primary);
    }
  }

  &:hover .ds-card__action-btn,
  &:focus-within .ds-card__action-btn,
  &__actions:focus-within .ds-card__action-btn {
    opacity: 1;
  }
}

.ds-status-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: currentColor;
  flex-shrink: 0;
}

.ds-icon-spin {
  animation: wk-spin 1s linear infinite;
}

:deep(.t-dropdown__item.ds-dropdown-delete-item) {
  border-top: 1px solid var(--td-component-stroke);
  margin-top: 4px;
  padding-top: 4px;

  .t-popup__reference {
    display: block;
    width: 100%;
  }
}

.ds-dropdown-delete-trigger {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  cursor: pointer;
  line-height: 22px;
}
</style>
