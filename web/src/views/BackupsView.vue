<script setup lang="ts">
import { HelpCircle, Plus } from 'lucide-vue-next'
import { NAlert, NButton, NIcon, NTabPane, NTabs } from 'naive-ui'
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
const restoreUncertain = ref(false)

const listPanelRef = ref<InstanceType<typeof BackupListPanel> | null>(null)
const schedulePanelRef = ref<InstanceType<typeof BackupSchedulePanel> | null>(null)
const restorePanelRef = ref<InstanceType<typeof BackupRestorePanel> | null>(null)
const createModalRef = ref<InstanceType<typeof CreateBackupModal> | null>(null)

const { getTabProps, getTabId, getPanelId } = useTabKeyboard(TAB_NAMES, activeTab, {
  idPrefix: 'backups-tab',
  label: '备份与恢复分类',
})

function refreshListView() {
  void listPanelRef.value?.refresh()
}

function handleBackupCreated() {
  activeTab.value = 'list'
  refreshListView()
}

function clearAllSecrets() {
  createModalOpen.value = false
  createModalRef.value?.clearSecrets()
  schedulePanelRef.value?.clearSecrets()
  restorePanelRef.value?.clearSecrets()
}

useRealtimeSubscription(['backup.changed'], {
  onEvent: () => {
    refreshListView()
  },
  onResync: () => {
    refreshListView()
    void schedulePanelRef.value?.refresh()
  },
})

// 离开定时或恢复标签时，立即清除未提交的口令与密文，同时保留同一页面内的恢复状态探测与暂停保护
watch(activeTab, (_newTab, oldTab) => {
  if (oldTab === 'schedule') {
    schedulePanelRef.value?.clearSecrets()
  } else if (oldTab === 'restore') {
    restorePanelRef.value?.clearUnsubmittedSecrets()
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

    <NAlert
      v-if="restoreUncertain && activeTab !== 'restore'"
      type="warning"
      title="恢复结果待确认"
      class="restore-uncertain-banner"
    >
      <template #icon>
        <NIcon :component="HelpCircle" />
      </template>
      <div class="restore-uncertain-banner-body">
        <span>
          当前仍有一次恢复请求结果待确认，页面已继续暂停 401 自动登出与跳转。核实备份列表后可切回“从备份恢复”继续核对或手动登录。
        </span>
        <NButton size="small" secondary @click="activeTab = 'restore'">返回恢复状态</NButton>
      </div>
    </NAlert>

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
          @uncertain-change="restoreUncertain = $event"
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

.restore-uncertain-banner {
  margin-bottom: 12px;
}

.restore-uncertain-banner-body {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px 12px;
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
