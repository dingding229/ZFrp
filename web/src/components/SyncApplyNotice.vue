<script setup lang="ts">
import { NAlert, NButton } from 'naive-ui'
import { computed } from 'vue'
import { RouterLink } from 'vue-router'
import type { Schemas } from '@/api/client'
import { getSyncDetailInfo } from '@/utils/syncStatus'

const props = withDefaults(
  defineProps<{
    sync: Schemas['Sync']
    nodeOnline?: boolean | null
    nowMs?: number
    redeploying?: boolean
  }>(),
  {
    nodeOnline: null,
    nowMs: () => Date.now(),
    redeploying: false,
  },
)

const emit = defineEmits<{
  redeploy: []
}>()

const detail = computed(() =>
  getSyncDetailInfo(props.sync, {
    nodeOnline: props.nodeOnline,
    nowMs: props.nowMs,
  }),
)
</script>

<template>
  <NAlert
    v-if="detail.isSlowDownload"
    type="warning"
    title="下载 frp 已用至少 2 分钟"
    class="sync-apply-alert"
  >
    <div class="sync-slow-body">
      <p class="sync-slow-text">
        若当前网络下载较慢，可到
        <RouterLink to="/settings" class="sync-settings-link">设置</RouterLink>
        填写「frp 下载镜像前缀」，回来点击「重新下发」，再重启该设备上的
        <code class="sync-inline-code">zfrp-agent</code>，否则要等旧下载超时。
      </p>
      <div class="sync-slow-actions">
        <NButton size="small" type="warning" secondary :loading="redeploying" @click="emit('redeploy')">
          重新下发
        </NButton>
      </div>
    </div>
  </NAlert>
</template>

<style scoped>
.sync-apply-alert {
  margin-top: 10px;
}

.sync-slow-body {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.sync-slow-text {
  margin: 0;
  font-size: 13px;
  line-height: 1.6;
}

.sync-settings-link {
  color: var(--zfrp-link);
  font-weight: 600;
  text-decoration: underline;
  text-underline-offset: 2px;
}

.sync-inline-code {
  font-family: var(--zfrp-font-mono);
  font-size: 12px;
  padding: 1px 5px;
  border-radius: 4px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
  color: var(--zfrp-text);
  overflow-wrap: anywhere;
}

.sync-slow-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}
</style>
