<script setup lang="ts">
import { computed } from 'vue';

interface KnowledgeItem {
  id: string;
  file_name?: string;
  title?: string;
  type?: string;
  parse_status?: string;
  metadata?: Record<string, any> | null;
}

const props = defineProps<{
  item: KnowledgeItem;
  canDownload: boolean;
  canMutateKnowledge: boolean;
  traceVisible: boolean;
  /** Whether the knowledge base has a folder structure to file documents into. */
  foldersAvailable?: boolean;
}>();

const emit = defineEmits<{
  (e: 'download'): void;
  (e: 'edit'): void;
  (e: 'view-trace'): void;
  (e: 'reparse'): void;
  (e: 'cancel-parse'): void;
  (e: 'move'): void;
  (e: 'move-folder'): void;
  (e: 'batch-manage'): void;
  (e: 'delete', options?: { deleteSourceFiles: boolean }): void;
  /** 本地目录文档：请求由父级打开删除确认框（弹窗不能挂在行菜单里，否则会被菜单宽度压扁）。 */
  (e: 'request-delete'): void;
  /** [desktop-reveal] 二开 FG-1：在系统文件管理器中选中源文件。 */
  (e: 'reveal-source'): void;
  /** [desktop-reveal] 二开 FG-1：用系统默认程序打开源文件。 */
  (e: 'open-source'): void;
}>();


const CANCELABLE_PARSE_STATUSES = new Set(['pending', 'processing', 'finalizing']);

const isParseInFlight = computed(() =>
  CANCELABLE_PARSE_STATUSES.has(String(props.item.parse_status ?? ''))
);

const fileName = computed(() => props.item.file_name || props.item.title || props.item.id);

// [local-folder] 二开：本地目录文档的"文件夹"由磁盘决定，Web 上移动会被下一轮扫描覆盖，
// 因此移动入口置灰并给出提示；删除时要让用户明确选择"只移除索引"还是"连磁盘文件一起移入回收站"。
const isLocalFolder = computed(() => {
  const meta = props.item.metadata as Record<string, any> | undefined;
  const channel = meta?.channel;
  return (channel === true ? 'true' : String(channel ?? '')) === 'local_folder';
});

// [local-folder] 二开：删除确认框由父级渲染。弹窗若留在行菜单容器内，会被菜单宽度限制，
// 且收起菜单会连带卸载弹窗，因此这里只发请求。
const openDeleteDialog = () => {
  emit('request-delete');
};

// [desktop-reveal] 二开 FG-1：只有桌面版（Wails 注入 window.go.main.App）才暴露"跳回磁盘原文"。
// 浏览器/web 版没有该绑定，菜单保持原样，避免出现点了没反应的入口。
const desktopRevealAvailable = computed(() => {
  const app = (window as unknown as { go?: { main?: { App?: Record<string, unknown> } } })
    ?.go?.main?.App;
  return (
    typeof app?.RevealLocalFolderSource === 'function' &&
    typeof app?.OpenLocalFolderSource === 'function'
  );
});
</script>

<template>
  <!-- 下载原始文档 -->
  <div
    v-if="canDownload && (item.type === 'file' || item.type === 'manual')"
    class="doc-action-menu-item"
    @click.stop="emit('download')"
  >
    <t-icon class="icon" name="download" />
    <span>{{ $t('common.download') }}</span>
  </div>

  <!-- 编辑文档 -->
  <div v-if="item.type === 'manual'" class="doc-action-menu-item" @click.stop="emit('edit')">
    <t-icon class="icon" name="edit" />
    <span>{{ $t('knowledgeBase.editDocument') }}</span>
  </div>

  <!-- 查看处理过程 -->
  <div v-if="traceVisible" class="doc-action-menu-item" @click.stop="emit('view-trace')">
    <t-icon class="icon" name="chart-bar" />
    <span>{{ $t('knowledgeStages.viewTrace') }}</span>
  </div>

  <!-- [desktop-reveal] 二开 FG-1：本地目录文档直接跳回磁盘原文（仅桌面版，浏览器版不显示） -->
  <template v-if="isLocalFolder && desktopRevealAvailable">
    <div class="doc-action-menu-item" @click.stop="emit('reveal-source')">
      <t-icon class="icon" name="folder" />
      <span>{{ $t('knowledgeBase.revealInFolder') }}</span>
    </div>
    <div class="doc-action-menu-item" @click.stop="emit('open-source')">
      <t-icon class="icon" name="file" />
      <span>{{ $t('knowledgeBase.openSourceFile') }}</span>
    </div>
  </template>

  <!-- 重建知识 (in-flight: no popconfirm, just emits) -->
  <div v-if="isParseInFlight" class="doc-action-menu-item" @click.stop="emit('reparse')">
    <t-icon class="icon" name="refresh" />
    <span>{{ $t('knowledgeBase.rebuildDocument') }}</span>
  </div>

  <!-- 重建知识 (normal: with popconfirm) -->
  <t-popconfirm v-else theme="warning"
    :content="$t('knowledgeBase.rebuildConfirm', { fileName })"
    :confirm-btn="{ content: $t('common.confirm'), theme: 'primary' }"
    :cancel-btn="{ content: $t('common.cancel') }" placement="left"
    @confirm="emit('reparse')">
    <div class="doc-action-menu-item" @click.stop>
      <t-icon class="icon" name="refresh" />
      <span>{{ $t('knowledgeBase.rebuildDocument') }}</span>
    </div>
  </t-popconfirm>

  <!-- 取消解析 -->
  <t-popconfirm v-if="isParseInFlight" theme="warning"
    :content="$t('knowledgeBase.cancelParseConfirmBody', { title: fileName })"
    :confirm-btn="{ content: $t('knowledgeBase.cancelParse'), theme: 'danger' }"
    :cancel-btn="{ content: $t('common.cancel') }" placement="left"
    @confirm="emit('cancel-parse')">
    <div class="doc-action-menu-item danger" @click.stop>
      <t-icon class="icon" name="close-circle" />
      <span>{{ $t('knowledgeBase.cancelParse') }}</span>
    </div>
  </t-popconfirm>

  <!-- 移动到目录 -->
  <div v-if="canMutateKnowledge && !isLocalFolder" class="doc-action-menu-item" @click.stop="emit('move-folder')">
    <t-icon class="icon" name="folder" />
    <span>{{ $t('knowledgeBase.moveToFolder.action') }}</span>
  </div>
  <div v-else-if="canMutateKnowledge && isLocalFolder" class="doc-action-menu-item is-disabled" :title="$t('knowledgeBase.localMoveBlockedHint')">
    <t-icon class="icon" name="folder" />
    <span>{{ $t('knowledgeBase.moveToFolder.action') }}</span>
  </div>

  <!-- 移动到其他知识库 -->
  <div v-if="canMutateKnowledge && !isLocalFolder" class="doc-action-menu-item" @click.stop="emit('move')">
    <t-icon class="icon" name="swap" />
    <span>{{ $t('knowledgeBase.moveDocument') }}</span>
  </div>
  <div v-else-if="canMutateKnowledge && isLocalFolder" class="doc-action-menu-item is-disabled" :title="$t('knowledgeBase.localMoveBlockedHint')">
    <t-icon class="icon" name="swap" />
    <span>{{ $t('knowledgeBase.moveDocument') }}</span>
  </div>

  <!-- 批量管理 -->
  <div v-if="canMutateKnowledge || canDownload" class="doc-action-menu-item" @click.stop="emit('batch-manage')">
    <t-icon class="icon" name="queue" />
    <span>{{ $t('menu.batchManage') }}</span>
  </div>

  <!-- 删除文档：本地目录文档弹二次确认框，可选择是否连同磁盘文件移入回收站 -->
  <div v-if="isLocalFolder" class="doc-action-menu-item danger" @click.stop="openDeleteDialog">
    <t-icon class="icon" name="delete" />
    <span>{{ $t('knowledgeBase.deleteDocument') }}</span>
  </div>
  <t-popconfirm v-else theme="warning"
    :content="$t('knowledgeBase.confirmDeleteDocument', { fileName })"
    :confirm-btn="{ content: $t('knowledgeBase.confirmDelete'), theme: 'danger' }"
    :cancel-btn="{ content: $t('common.cancel') }" placement="left"
    @confirm="emit('delete', { deleteSourceFiles: false })">
    <div class="doc-action-menu-item danger" @click.stop>
      <t-icon class="icon" name="delete" />
      <span>{{ $t('knowledgeBase.deleteDocument') }}</span>
    </div>
  </t-popconfirm>
</template>

<style scoped lang="less">
.doc-action-menu-item {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 6px 10px;
  font-family: var(--app-font-family);
  font-size: var(--app-text-base);
  font-weight: 400;
  line-height: 20px;
  color: var(--td-text-color-primary);
  cursor: pointer;
  border-radius: var(--app-radius-xs);
  transition: background-color var(--app-motion-fast) cubic-bezier(0.2, 0, 0, 1);

  &:hover {
    background: var(--td-bg-color-container-hover);
  }

  &:active {
    background: var(--td-bg-color-container-active);
  }

  .icon {
    font-size: var(--app-text-2xl);
    color: var(--td-text-color-secondary);
    transition: color var(--app-motion-fast) ease;
  }

  &:hover .icon {
    color: var(--td-text-color-primary);
  }

  &.danger {
    color: var(--td-error-color-6);
    margin-top: 4px;
    position: relative;

    &::before {
      content: '';
      position: absolute;
      top: -3px;
      left: 8px;
      right: 8px;
      height: 1px;
      background: var(--td-component-stroke);
    }

    .icon {
      color: var(--td-error-color-6);
    }

    &:hover {
      background: var(--td-error-color-1);
      color: var(--td-error-color-6);

      .icon {
        color: var(--td-error-color-6);
      }
    }

    &:active {
      background: var(--td-error-color-2);
    }
  }

  &.is-disabled {
    color: var(--td-text-color-placeholder);
    cursor: not-allowed;

    .icon {
      color: var(--td-text-color-placeholder);
    }

    &:hover,
    &:active {
      background: transparent;
    }
  }
}
</style>
