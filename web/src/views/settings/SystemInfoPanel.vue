<script setup lang="ts">
import { RefreshCw } from 'lucide-vue-next'
import { NButton, NCard, NDescriptions, NDescriptionsItem, NIcon, NSpin } from 'naive-ui'
import { onMounted, ref } from 'vue'
import { api, unwrap, type Schemas } from '@/api/client'
import { CopyButton, EmptyState, ErrorAlert } from '@/components'
import { useViewport } from '@/composables/useViewport'
import { formatDateTime } from '@/utils/format'

const { isMobile } = useViewport()
const loading = ref(false)
const error = ref<unknown>(null)
const info = ref<Schemas['SystemInfo'] | null>(null)

async function fetchInfo() {
  loading.value = true
  error.value = null
  try {
    info.value = await unwrap(api.GET('/system/info'))
  } catch (err) {
    error.value = err
  } finally {
    loading.value = false
  }
}

onMounted(() => {
  void fetchInfo()
})
</script>

<template>
  <NSpin :show="loading">
    <ErrorAlert :error="error" retryable @retry="fetchInfo" />

    <NCard v-if="info" title="面板运行信息" size="small">
      <template #header-extra>
        <NButton size="small" quaternary :loading="loading" @click="fetchInfo">
          <template #icon>
            <NIcon :component="RefreshCw" aria-hidden="true" />
          </template>
          刷新
        </NButton>
      </template>

      <NDescriptions bordered :column="isMobile ? 1 : 2" label-placement="left" size="small">
        <NDescriptionsItem label="面板版本">
          <span class="mono">{{ info.version }}</span>
        </NDescriptionsItem>
        <NDescriptionsItem label="Git 提交">
          <span class="mono info-inline">
            {{ info.commit }}
            <CopyButton v-if="info.commit" :text="info.commit" size="tiny" quaternary icon-only />
          </span>
        </NDescriptionsItem>
        <NDescriptionsItem label="数据库架构版本">
          <span class="mono">{{ info.schema_version }}</span>
        </NDescriptionsItem>
        <NDescriptionsItem label="frp 基准版本">
          <span class="mono">{{ info.frp_baseline_version }}</span>
        </NDescriptionsItem>
        <NDescriptionsItem label="Agent 协议范围">
          <span class="mono">v{{ info.agent_protocol.min }} – v{{ info.agent_protocol.max }}</span>
        </NDescriptionsItem>
        <NDescriptionsItem label="启动时间">
          {{ formatDateTime(info.started_at) }}
        </NDescriptionsItem>
      </NDescriptions>
    </NCard>

    <EmptyState v-else-if="!loading && !error" title="暂无系统信息" compact />
  </NSpin>
</template>

<style scoped>
.info-inline {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}
</style>
