<script setup lang="ts">
import { RefreshCw } from 'lucide-vue-next'
import { NAlert, NButton, NIcon } from 'naive-ui'
import { computed } from 'vue'
import { ApiError, getErrorMessage, isNotImplemented } from '@/api/client'

const props = withDefaults(
  defineProps<{
    error: unknown
    title?: string
    closable?: boolean
    retryable?: boolean
  }>(),
  {
    closable: false,
    retryable: false,
  },
)

const emit = defineEmits<{
  retry: []
  close: []
}>()

const notImpl = computed(() => isNotImplemented(props.error))
const alertType = computed(() => (notImpl.value ? 'info' : 'error'))
const alertTitle = computed(() => {
  if (props.title) return props.title
  if (notImpl.value) return '接口暂未实现（501）'
  return '请求出错'
})

const message = computed(() => {
  if (notImpl.value) {
    return getErrorMessage(props.error, '该功能对应的后端接口尚未实现')
  }
  return getErrorMessage(props.error)
})

const fields = computed(() => (props.error instanceof ApiError ? props.error.fields : []))
const requestId = computed(() => (props.error instanceof ApiError ? props.error.requestId : ''))
</script>

<template>
  <NAlert
    v-if="error"
    :type="alertType"
    :title="alertTitle"
    :closable="closable"
    class="error-alert"
    role="alert"
    @close="emit('close')"
  >
    <div class="error-alert-body">
      <p class="error-alert-msg">{{ message }}</p>
      <ul v-if="fields.length > 0" class="error-alert-fields">
        <li v-for="(item, idx) in fields" :key="`${item.field}-${idx}`">
          <span class="mono">{{ item.field }}</span>：{{ item.message }}
        </li>
      </ul>
      <div v-if="requestId || retryable" class="error-alert-footer">
        <span v-if="requestId" class="error-alert-reqid mono">请求 ID：{{ requestId }}</span>
        <NButton v-if="retryable" size="small" secondary @click="emit('retry')">
          <template #icon>
            <NIcon :component="RefreshCw" aria-hidden="true" />
          </template>
          重试
        </NButton>
      </div>
    </div>
  </NAlert>
</template>

<style scoped>
.error-alert {
  margin-bottom: 12px;
}

.error-alert-body {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.error-alert-msg {
  margin: 0;
  overflow-wrap: anywhere;
}

.error-alert-fields {
  margin: 2px 0 0;
  padding-left: 18px;
  font-size: 13px;
}

.error-alert-footer {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-top: 2px;
}

.error-alert-reqid {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}
</style>
