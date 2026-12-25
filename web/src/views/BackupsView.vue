<script setup lang="ts">
import { Plus } from 'lucide-vue-next'
import { NButton, NIcon, NTabPane, NTabs } from 'naive-ui'
import { onUnmounted, ref, watch } from 'vue'
import { onBeforeRouteLeave } from 'vue-router'
import { useRealtimeSubscription } from '@/api/realtime'
import { PageHeader } from '@/components'
import { useTabKeyboard } from '@/composables/useTabKeyboard'
import BackupListPanel from './backups/BackupListPanel.vue'
import BackupRestorePanel from './backups/BackupRestorePanel.vue'
import BackupSchedulePanel from './backups/BackupSchedulePanel.vue'
import CreateBackupModal from './backups/CreateBackupModal.vue'

const TAB_NAMES = ['list', 'schedule', 'restore'] as const

const activeTab = ref<string>('list')
const createModalOpen = ref(false)

const listPanelRef = ref<InstanceType<typeof BackupListPanel> | null>(null)
const schedulePanelRef = ref<InstanceType<typeof BackupSchedulePanel> | null>(null)
const restorePanelRef = ref<InstanceType<typeof BackupRestorePanel> | null>(null)
const createModalRef = ref<InstanceType<typeof CreateBackupModal> | null>(null)

const { getTabProps, getTabId, getPanelId } = useTabKeyboard(TAB_NAMES, activeTab, {
  idPrefix: 'backups-tab',
  label: '备份与恢复分类',
})

function refreshInventoryViews() {
  void listPanelRef.value?.refresh()
  void schedulePanelRef.value?.refreshCounts()
}

function handleBackupCreated() {
  activeTab.value = 'list'
  refreshInventoryViews()
}

function handleInventoryChanged() {
  void schedulePanelRef.value?.refreshCounts()
}

function clearAllSecrets() {
  createModalOpen.value = false
  createModalRef.value?.clearSecrets()
  schedulePanelRef.value?.clearSecrets()
  restorePanelRef.value?.clearSecrets()
}

useRealtimeSubscription(['backup.changed'], {
  onEvent: () => {
    refreshInventoryViews()
  },
  onResync: () => {
    refreshInventoryViews()
    void schedulePanelRef.value?.refresh()
  },
})

watch(activeTab, (tab) => {
  if (tab === 'schedule') {
    void schedulePanelRef.value?.refreshCounts()
  }
})

onBeforeRouteLeave(() => {
  clearAllSecrets()
})

onUnmounted(() => {
  clearAllSecrets()
})
</script>

<template>
  <section class="backups-page">
    <PageHeader
      title="备份与恢复"
      subtitle="管理面板加密备份、配置定时自动备份策略，或从已有备份文件恢复数据。"
    >
      <template #actions>
        <NButton type="primary" @click="createModalOpen = true">
          <template #icon>
            <NIcon :component="Plus" />
          </template>
          立即备份
        </NButton>
      </template>
    </PageHeader>

    <NTabs v-model:value="activeTab" type="line" animated class="backups-tabs">
      <NTabPane
        :id="getPanelId('list')"
        name="list"
        tab="备份列表"
        role="tabpanel"
        :aria-labelledby="getTabId('list')"
        :tab-props="getTabProps('list')"
        display-directive="show:lazy"
      >
        <BackupListPanel
          ref="listPanelRef"
          @create="createModalOpen = true"
          @inventory-changed="handleInventoryChanged"
        />
      </NTabPane>

      <NTabPane
        :id="getPanelId('schedule')"
        name="schedule"
        tab="定时备份"
        role="tabpanel"
        :aria-labelledby="getTabId('schedule')"
        :tab-props="getTabProps('schedule')"
        display-directive="show:lazy"
      >
        <BackupSchedulePanel ref="schedulePanelRef" />
      </NTabPane>

      <NTabPane
        :id="getPanelId('restore')"
        name="restore"
        tab="从备份恢复"
        role="tabpanel"
        :aria-labelledby="getTabId('restore')"
        :tab-props="getTabProps('restore')"
        display-directive="show:lazy"
      >
        <BackupRestorePanel
          ref="restorePanelRef"
          @switch-to-list="activeTab = 'list'"
        />
      </NTabPane>
    </NTabs>

    <CreateBackupModal
      ref="createModalRef"
      v-model:show="createModalOpen"
      @created="handleBackupCreated"
    />
  </section>
</template>

<style scoped>
.backups-page {
  display: flex;
  flex-direction: column;
  min-width: 0;
}

@media (max-width: 767px) {
  .backups-tabs :deep(.n-tabs-tab-pad) {
    width: 14px;
  }

  .backups-tabs :deep(.n-tabs-tab) {
    font-size: 13px;
  }
}
</style>
