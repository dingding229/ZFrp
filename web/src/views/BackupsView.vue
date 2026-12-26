<script setup lang="ts">
import { HelpCircle, Plus } from 'lucide-vue-next'
import { NAlert, NButton, NIcon, NTabPane, NTabs } from 'naive-ui'
import { computed, onUnmounted, ref, watch } from 'vue'
import { onBeforeRouteLeave } from 'vue-router'
import { useRealtimeSubscription } from '@/api/realtime'
import { PageHeader } from '@/components'
import { useTabKeyboard } from '@/composables/useTabKeyboard'
import { defineRetryableAsyncComponent } from '@/utils/asyncComponent'
import BackupListPanel from './backups/BackupListPanel.vue'
import type { RestoreBannerState } from './backups/BackupRestorePanel.vue'
import type BackupRestorePanelType from './backups/BackupRestorePanel.vue'
import type BackupSchedulePanelType from './backups/BackupSchedulePanel.vue'
import type CreateBackupModalType from './backups/CreateBackupModal.vue'

const BackupRestorePanel = defineRetryableAsyncComponent(() => import('./backups/BackupRestorePanel.vue'), {
  label: '恢复面板',
})
const BackupSchedulePanel = defineRetryableAsyncComponent(() => import('./backups/BackupSchedulePanel.vue'), {
  label: '定时备份设置',
})
const CreateBackupModal = defineRetryableAsyncComponent(() => import('./backups/CreateBackupModal.vue'), {
  overlay: true,
  label: '创建备份弹窗',
})

const TAB_NAMES = ['list', 'schedule', 'restore'] as const

const activeTab = ref<string>('list')
const createModalOpen = ref(false)
const createModalLoaded = ref(false)
const restoreBannerState = ref<RestoreBannerState>('none')

const listPanelRef = ref<InstanceType<typeof BackupListPanel> | null>(null)
const schedulePanelRef = ref<InstanceType<typeof BackupSchedulePanelType> | null>(null)
const restorePanelRef = ref<InstanceType<typeof BackupRestorePanelType> | null>(null)
const createModalRef = ref<InstanceType<typeof CreateBackupModalType> | null>(null)

function openCreateBackupModal() {
  createModalLoaded.value = true
  createModalOpen.value = true
}

const topBannerMeta = computed(() => {
  switch (restoreBannerState.value) {
    case 'uncertain':
      return {
        type: 'warning' as const,
        title: '恢复结果待确认',
        body: '当前仍有一次恢复请求结果待确认，页面已继续暂停 401 自动登出与跳转。核实备份列表后可切回“从备份恢复”继续核对或手动登录。',
      }
    case 'expired_401':
      return {
        type: 'error' as const,
        title: '登录已过期（已暂停自动跳转）',
        body: '此前的恢复请求收到了可验证的 401 响应，为防止丢失页面现场，页面当前未自动登出；继续操作其他接口可能失败，请切回“从备份恢复”手动前往登录页。',
      }
    case 'relogin_required':
      return {
        type: 'info' as const,
        title: '恢复请求已受理（202），页面已暂停自动登出',
        body: '面板此前已返回 202 受理恢复并暂停自动跳转；若旧会话失效或服务正在重启，当前列表请求可能受影响，请切回“从备份恢复”查看探测进展或重新登录。',
      }
    case 'session_still_valid':
      return {
        type: 'warning' as const,
        title: '恢复探测已到期，旧会话仍有效（已恢复正常登录校验）',
        body: '此前收到的 202 恢复请求在探测时限内旧会话仍有效，恢复可能未生效，当前页面已恢复正常的 401 会话校验。请切回“从备份恢复”查看异常排查建议、继续探测或检查面板日志。',
      }
    default:
      return null
  }
})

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
    void schedulePanelRef.value?.refresh({ fromSync: true })
  },
})

// 离开定时或恢复标签时，立即清除未提交的口令与密文，同时保留同一页面内的恢复状态探测与暂停保护；
// 从恢复页切回备份列表时始终重置到第 1 页并强制重新加载，避免分页或旧缓存遗漏最新备份。
watch(activeTab, (newTab, oldTab) => {
  if (oldTab === 'schedule') {
    schedulePanelRef.value?.clearSecrets()
  } else if (oldTab === 'restore') {
    restorePanelRef.value?.clearUnsubmittedSecrets()
  }
  if (newTab === 'list' && oldTab === 'restore') {
    void listPanelRef.value?.refresh({ resetPage: true, fromRestore: true })
  }
})

onBeforeRouteLeave(() => {
  const guardMessage = restorePanelRef.value?.getLeaveGuardMessage()
  if (guardMessage && !window.confirm(guardMessage)) {
    return false
  }
})

// 仅在页面真正卸载（路由导航已成功完成）时再清除口令与待核对状态，避免目标 chunk 加载失败时误清现场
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
        <NButton type="primary" @click="openCreateBackupModal">
          <template #icon>
            <NIcon :component="Plus" aria-hidden="true" />
          </template>
          立即备份
        </NButton>
      </template>
    </PageHeader>

    <NAlert
      v-if="topBannerMeta && activeTab !== 'restore'"
      :type="topBannerMeta.type"
      :title="topBannerMeta.title"
      class="restore-uncertain-banner"
    >
      <template #icon>
        <NIcon :component="HelpCircle" aria-hidden="true" />
      </template>
      <div class="restore-uncertain-banner-body">
        <span>
          {{ topBannerMeta.body }}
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
          @create="openCreateBackupModal"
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
          @banner-state-change="restoreBannerState = $event"
        />
      </NTabPane>
    </NTabs>

    <CreateBackupModal
      v-if="createModalLoaded || createModalOpen"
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
