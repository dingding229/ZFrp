<script setup lang="ts">
import { NTabPane, NTabs } from 'naive-ui'
import { ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { PageHeader } from '@/components'
import { defineRetryableAsyncComponent } from '@/utils/asyncComponent'
import AlertEventsPanel from './alerts/AlertEventsPanel.vue'
import type AlertRulesPanelType from './alerts/AlertRulesPanel.vue'

const AlertChannelsPanel = defineRetryableAsyncComponent(() => import('./alerts/AlertChannelsPanel.vue'), {
  label: '通知渠道',
})
const AlertRulesPanel = defineRetryableAsyncComponent(() => import('./alerts/AlertRulesPanel.vue'), {
  label: '告警规则',
})

type AlertTab = 'events' | 'rules' | 'channels'

const route = useRoute()
const router = useRouter()
const rulesPanelRef = ref<InstanceType<typeof AlertRulesPanelType> | null>(null)

function parseTab(raw: unknown): AlertTab {
  if (raw === 'rules' || raw === 'channels') return raw
  return 'events'
}

const activeTab = ref<AlertTab>(parseTab(route.query.tab))

watch(
  () => route.query.tab,
  (val) => {
    activeTab.value = parseTab(val)
  },
)

function handleTabChange(next: string) {
  const tab = parseTab(next)
  activeTab.value = tab
  if (tab === 'rules') {
    void rulesPanelRef.value?.refreshChannels()
  }
  void router.replace({
    query: {
      ...route.query,
      tab: tab === 'events' ? undefined : tab,
    },
  })
}

function handleChannelsChanged() {
  void rulesPanelRef.value?.refreshChannels()
}
</script>

<template>
  <section class="alerts-page">
    <PageHeader
      title="告警"
      subtitle="管理告警记录、告警触发规则与通知渠道。"
    />

    <NTabs
      :value="activeTab"
      type="line"
      animated
      class="alerts-tabs"
      @update:value="handleTabChange"
    >
      <NTabPane name="events" tab="告警记录" display-directive="show:lazy">
        <AlertEventsPanel />
      </NTabPane>

      <NTabPane name="rules" tab="告警规则" display-directive="show:lazy">
        <AlertRulesPanel ref="rulesPanelRef" />
      </NTabPane>

      <NTabPane name="channels" tab="通知渠道" display-directive="show:lazy">
        <AlertChannelsPanel @changed="handleChannelsChanged" />
      </NTabPane>
    </NTabs>
  </section>
</template>

<style scoped>
.alerts-page {
  display: flex;
  flex-direction: column;
}

@media (max-width: 767px) {
  .alerts-tabs :deep(.n-tabs-tab-pad) {
    width: 14px;
  }

  .alerts-tabs :deep(.n-tabs-tab) {
    font-size: 13px;
  }
}
</style>
