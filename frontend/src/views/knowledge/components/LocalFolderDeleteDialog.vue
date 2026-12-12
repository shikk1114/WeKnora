<script setup lang="ts">
import { ref, watch } from 'vue';

// [local-folder] 二开：本地目录文档的删除二次确认。
// 必须由父级（列表/卡片视图）渲染：放在行菜单容器里会被菜单宽度压扁，且菜单收起会连带卸载弹窗。
const props = defineProps<{
  visible: boolean;
  fileName: string;
}>();

const emit = defineEmits<{
  (e: 'update:visible', value: boolean): void;
  (e: 'confirm', options: { deleteSourceFiles: boolean }): void;
}>();

const deleteSourceFiles = ref(false);

watch(
  () => props.visible,
  (v) => {
    if (v) deleteSourceFiles.value = false;
  },
);

const onConfirm = () => {
  emit('update:visible', false);
  emit('confirm', { deleteSourceFiles: deleteSourceFiles.value });
};

const onCancel = () => {
  emit('update:visible', false);
};
</script>

<template>
  <t-dialog
    :visible="visible"
    :header="$t('knowledgeBase.localDeleteTitle')"
    :confirm-btn="{ content: $t('knowledgeBase.confirmDelete'), theme: 'danger' }"
    :cancel-btn="{ content: $t('common.cancel') }"
    placement="center"
    width="440px"
    attach="body"
    :z-index="3000"
    @update:visible="(v: boolean) => emit('update:visible', v)"
    @confirm="onConfirm"
    @cancel="onCancel"
    @close="onCancel"
  >
    <p class="local-delete-body">{{ $t('knowledgeBase.localDeleteBody', { fileName }) }}</p>
    <t-checkbox v-model="deleteSourceFiles">
      {{ $t('knowledgeBase.localDeleteTrashOption') }}
    </t-checkbox>
    <p class="local-delete-hint">{{ $t('knowledgeBase.localDeleteHint') }}</p>
  </t-dialog>
</template>

<style scoped lang="less">
.local-delete-body {
  margin: 0 0 12px;
  color: var(--td-text-color-primary);
}

.local-delete-hint {
  margin: 8px 0 0;
  font-size: var(--app-text-sm);
  color: var(--td-text-color-secondary);
}
</style>
