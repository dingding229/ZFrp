<script setup lang="ts">
import { NTabPane, NTabs } from 'naive-ui'
import { ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { PageHeader } from '@/components'
import { useTabKeyboard } from '@/composables/useTabKeyboard'
import { defineRetryableAsyncComponent } from '@/utils/asyncComponent'
import InstanceLogsPanel from './logs/InstanceLogsPanel.vue'

const AuditLogsPanel = defineRetryableAsyncComponent(() => import('./logs/AuditLogsPanel.vue'), {
  label: '审计日志',
})
const NodeEventsPanel = defineRetryableAsyncComponent(() => import('./logs/NodeEventsPanel.vue'), {
  label: '节点事件',
})

type LogTab = 'instance' | 'events' | 'audit'

const route = useRoute()
const router = useRouter()

function parseTab(raw: unknown): LogTab {
  if (raw === 'events' || raw === 'audit') return raw
  return 'instance'
}

const LOG_TAB_NAMES = ['instance', 'events', 'audit'] as const
const activeTab = ref<LogTab>(parseTab(route.query.tab))

const { getTabProps, getTabId, getPanelId } = useTabKeyboard(LOG_TAB_NAMES, activeTab, {
  idPrefix: 'logs-tab',
  label: '日志分类',
  onActivate: handleTabChange,
})

watch(
  () => route.query.tab,
  (val) => {
    activeTab.value = parseTab(val)
  },
)

function handleTabChange(next: string) {
  const tab = parseTab(next)
  activeTab.value = tab
  void router.replace({
    query: {
      ...route.query,
      tab: tab === 'instance' ? undefined : tab,
    },
  })
}
</script>

<template>
  <section class="logs-page">
    <PageHeader
      title="日志"
      subtitle="查看设备端 frp 实例实时与历史日志、设备状态事件及管理员操作审计记录。"
    />

    <NTabs
      :value="activeTab"
      type="line"
      animated
      class="logs-tabs"
      @update:value="handleTabChange"
    >
      <NTabPane
        :id="getPanelId('instance')"
        name="instance"
        tab="实例日志"
        role="tabpanel"
        :aria-labelledby="getTabId('instance')"
        :tab-props="getTabProps('instance')"
        display-directive="show:lazy"
      >
        <InstanceLogsPanel />
      </NTabPane>

      <NTabPane
        :id="getPanelId('events')"
        name="events"
        tab="节点事件"
        role="tabpanel"
        :aria-labelledby="getTabId('events')"
        :tab-props="getTabProps('events')"
        display-directive="show:lazy"
      >
        <NodeEventsPanel />
      </NTabPane>

      <NTabPane
        :id="getPanelId('audit')"
        name="audit"
        tab="审计日志"
        role="tabpanel"
        :aria-labelledby="getTabId('audit')"
        :tab-props="getTabProps('audit')"
        display-directive="show:lazy"
      >
        <AuditLogsPanel />
      </NTabPane>
    </NTabs>
  </section>
</template>

<style scoped>
.logs-page {
  display: flex;
  flex-direction: column;
}

@media (max-width: 767px) {
  .logs-tabs :deep(.n-tabs-tab-pad) {
    width: 14px;
  }

  .logs-tabs :deep(.n-tabs-tab) {
    font-size: 13px;
  }
}
</style>
