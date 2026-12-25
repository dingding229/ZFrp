<script setup lang="ts">
import { NTabPane, NTabs } from 'naive-ui'
import { ref } from 'vue'
import { PageHeader } from '@/components'
import { useTabKeyboard } from '@/composables/useTabKeyboard'
import GeneralSettingsPanel from './settings/GeneralSettingsPanel.vue'
import SecuritySettingsPanel from './settings/SecuritySettingsPanel.vue'
import SessionsPanel from './settings/SessionsPanel.vue'
import SystemInfoPanel from './settings/SystemInfoPanel.vue'

const TAB_NAMES = ['general', 'security', 'sessions', 'system'] as const

const activeTab = ref<string>('general')
const sessionsPanelRef = ref<InstanceType<typeof SessionsPanel> | null>(null)
const { getTabProps } = useTabKeyboard(TAB_NAMES, activeTab)

function handleSessionsInvalidated() {
  sessionsPanelRef.value?.refresh()
}
</script>

<template>
  <section class="settings-page">
    <PageHeader
      title="系统与安全设置"
      subtitle="配置面板访问地址、数据保留策略、管理员密码、两步验证及活跃会话。"
    />

    <NTabs v-model:value="activeTab" type="line" animated class="settings-tabs">
      <NTabPane
        name="general"
        tab="全局设置"
        :tab-props="getTabProps('general')"
        display-directive="show:lazy"
      >
        <GeneralSettingsPanel />
      </NTabPane>

      <NTabPane
        name="security"
        tab="安全验证"
        :tab-props="getTabProps('security')"
        display-directive="show:lazy"
      >
        <SecuritySettingsPanel @sessions-invalidated="handleSessionsInvalidated" />
      </NTabPane>

      <NTabPane
        name="sessions"
        tab="登录会话"
        :tab-props="getTabProps('sessions')"
        display-directive="show:lazy"
      >
        <SessionsPanel ref="sessionsPanelRef" />
      </NTabPane>

      <NTabPane
        name="system"
        tab="系统信息"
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
