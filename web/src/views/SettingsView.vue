<script setup lang="ts">
import { NTabPane, NTabs } from 'naive-ui'
import { ref } from 'vue'
import { PageHeader } from '@/components'
import { useTabKeyboard } from '@/composables/useTabKeyboard'
import { defineRetryableAsyncComponent } from '@/utils/asyncComponent'
import GeneralSettingsPanel from './settings/GeneralSettingsPanel.vue'
import type SessionsPanelType from './settings/SessionsPanel.vue'

const SecuritySettingsPanel = defineRetryableAsyncComponent(
  () => import('./settings/SecuritySettingsPanel.vue'),
  { label: '安全验证设置' },
)
const SessionsPanel = defineRetryableAsyncComponent(() => import('./settings/SessionsPanel.vue'), {
  label: '登录会话列表',
})
const SystemInfoPanel = defineRetryableAsyncComponent(() => import('./settings/SystemInfoPanel.vue'), {
  label: '系统信息',
})

const TAB_NAMES = ['general', 'security', 'sessions', 'system'] as const

const activeTab = ref<string>('general')
const sessionsPanelRef = ref<InstanceType<typeof SessionsPanelType> | null>(null)
const { getTabProps, getTabId, getPanelId } = useTabKeyboard(TAB_NAMES, activeTab, {
  idPrefix: 'settings-tab',
  label: '系统与安全设置分类',
})

function handleSessionsInvalidated() {
  sessionsPanelRef.value?.refresh()
}
</script>

<template>
  <section class="settings-page">
    <PageHeader
      title="设置"
      subtitle="系统与安全设置：配置面板访问地址、数据保留策略、管理员密码、两步验证及活跃会话。"
    />

    <NTabs v-model:value="activeTab" type="line" animated class="settings-tabs">
      <NTabPane
        :id="getPanelId('general')"
        name="general"
        tab="全局设置"
        role="tabpanel"
        :aria-labelledby="getTabId('general')"
        :tab-props="getTabProps('general')"
        display-directive="show:lazy"
      >
        <GeneralSettingsPanel />
      </NTabPane>

      <NTabPane
        :id="getPanelId('security')"
        name="security"
        tab="安全验证"
        role="tabpanel"
        :aria-labelledby="getTabId('security')"
        :tab-props="getTabProps('security')"
        display-directive="show:lazy"
      >
        <SecuritySettingsPanel @sessions-invalidated="handleSessionsInvalidated" />
      </NTabPane>

      <NTabPane
        :id="getPanelId('sessions')"
        name="sessions"
        tab="登录会话"
        role="tabpanel"
        :aria-labelledby="getTabId('sessions')"
        :tab-props="getTabProps('sessions')"
        display-directive="show:lazy"
      >
        <SessionsPanel ref="sessionsPanelRef" />
      </NTabPane>

      <NTabPane
        :id="getPanelId('system')"
        name="system"
        tab="系统信息"
        role="tabpanel"
        :aria-labelledby="getTabId('system')"
        :tab-props="getTabProps('system')"
        display-directive="show:lazy"
      >
        <SystemInfoPanel />
      </NTabPane>
    </NTabs>
  </section>
</template>

<style scoped>
.settings-page {
  display: flex;
  flex-direction: column;
}

@media (max-width: 767px) {
  .settings-tabs :deep(.n-tabs-tab-pad) {
    width: 14px;
  }

  .settings-tabs :deep(.n-tabs-tab) {
    font-size: 13px;
  }
}
</style>
