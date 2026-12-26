<script setup lang="ts">
import { RefreshCw, RotateCcw } from 'lucide-vue-next'
import { NAlert, NButton, NIcon, NModal, NSpace } from 'naive-ui'

withDefaults(
  defineProps<{
    overlay?: boolean
    label?: string
    detail?: string
    allowRetry?: boolean
    hasDraft?: boolean
  }>(),
  {
    overlay: false,
    label: '页面组件',
    detail: '',
    allowRetry: true,
    hasDraft: false,
  },
)

const emit = defineEmits<{
  retry: []
  reload: []
  close: []
}>()
</script>

<template>
  <NModal
    v-if="overlay"
    :show="true"
    preset="card"
    :title="`${label}加载失败`"
    :aria-label="`${label}加载失败`"
    style="width: min(460px, 92vw)"
    :mask-closable="true"
    @update:show="(v) => !v && emit('close')"
  >
    <NAlert type="error" :title="`${label}未能完成加载`">
      <p class="async-err-msg">
        <template v-if="allowRetry">
          可能是面板已更新发布或网络波动导致资源获取失败，当前页面已填写的草稿不会丢失。请先尝试原地重试；若仍失败，请由您决定是否刷新页面。
        </template>
        <template v-else>
          原地重试仍未能恢复加载（可能是共享依赖文件已失效或面板已升级），请手动刷新页面重新加载最新版本。
          <strong v-if="hasDraft" class="async-err-warn">
            注意：当前页面存在未提交内容，刷新页面将会丢失这些内容。
          </strong>
        </template>
      </p>
      <p v-if="detail" class="async-err-detail mono">{{ detail }}</p>
    </NAlert>
    <template #footer>
      <NSpace justify="end">
        <NButton @click="emit('close')">关闭</NButton>
        <NButton :type="allowRetry ? 'default' : 'primary'" :secondary="allowRetry" @click="emit('reload')">
          <template #icon><NIcon :component="RotateCcw" aria-hidden="true" /></template>
          刷新页面
        </NButton>
        <NButton v-if="allowRetry" type="primary" @click="emit('retry')">
          <template #icon><NIcon :component="RefreshCw" aria-hidden="true" /></template>
          重试加载
        </NButton>
      </NSpace>
    </template>
  </NModal>

  <NAlert v-else type="error" :title="`${label}加载失败`" class="async-err-inline">
    <p class="async-err-msg">
      <template v-if="allowRetry">
        可能是面板已更新发布或网络波动导致模块获取失败，当前页面的状态与输入已保留，请先尝试重试加载。
      </template>
      <template v-else>
        原地重试仍失败（可能共享依赖资源已失效或面板已升级），请手动刷新页面重新加载。
        <strong v-if="hasDraft" class="async-err-warn">
          注意：当前页面存在未提交内容，刷新页面将会丢失这些内容。
        </strong>
      </template>
    </p>
    <p v-if="detail" class="async-err-detail mono">{{ detail }}</p>
    <div class="async-err-actions">
      <NButton v-if="allowRetry" size="small" type="primary" @click="emit('retry')">
        <template #icon><NIcon :component="RefreshCw" aria-hidden="true" /></template>
        重试加载
      </NButton>
      <NButton size="small" :type="allowRetry ? 'default' : 'primary'" :secondary="allowRetry" @click="emit('reload')">
        <template #icon><NIcon :component="RotateCcw" aria-hidden="true" /></template>
        刷新页面
      </NButton>
    </div>
  </NAlert>
</template>

<style scoped>
.async-err-inline {
  margin: 8px 0;
}

.async-err-msg {
  margin: 0;
  line-height: 1.5;
}

.async-err-warn {
  display: block;
  margin-top: 6px;
}

.async-err-detail {
  margin: 6px 0 0;
  font-size: 12px;
  color: var(--zfrp-text-muted);
  overflow-wrap: anywhere;
}

.async-err-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  margin-top: 10px;
}
</style>
