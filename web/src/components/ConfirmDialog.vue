<script setup lang="ts">
import { NButton, NInput, NModal, NSpace } from 'naive-ui'
import { computed, ref, watch } from 'vue'
import ErrorAlert from './ErrorAlert.vue'

const props = withDefaults(
  defineProps<{
    show: boolean
    title: string
    description?: string
    confirmText?: string
    cancelText?: string
    danger?: boolean
    loading?: boolean
    requireInput?: string
    requireInputHint?: string
    error?: unknown
  }>(),
  {
    confirmText: '确认',
    cancelText: '取消',
    danger: false,
    loading: false,
  },
)

const emit = defineEmits<{
  'update:show': [value: boolean]
  confirm: []
  cancel: []
}>()

const inputText = ref('')

watch(
  () => props.show,
  (open) => {
    if (open) inputText.value = ''
  },
)

const confirmDisabled = computed(() => {
  if (!props.requireInput) return false
  return inputText.value.trim() !== props.requireInput
})

function close() {
  if (props.loading) return
  emit('update:show', false)
  emit('cancel')
}
</script>

<template>
  <NModal
    :show="show"
    preset="card"
    :title="title"
    :aria-label="title"
    :mask-closable="!loading"
    :close-on-esc="!loading"
    :closable="!loading"
    class="confirm-dialog"
    style="width: min(460px, calc(100vw - 24px))"
    @update:show="(val) => !val && close()"
  >
    <div class="confirm-body">
      <ErrorAlert :error="error" />
      <p v-if="description" class="confirm-desc">{{ description }}</p>
      <slot />
      <div v-if="requireInput" class="confirm-input-block">
        <p class="confirm-input-hint">
          {{ requireInputHint ?? `请输入“${requireInput}”以确认此操作：` }}
        </p>
        <NInput
          v-model:value="inputText"
          :placeholder="requireInput"
          :disabled="loading"
          @keydown.enter="!confirmDisabled && emit('confirm')"
        />
      </div>
    </div>

    <template #footer>
      <NSpace justify="end">
        <NButton :disabled="loading" @click="close">{{ cancelText }}</NButton>
        <NButton
          :type="danger ? 'error' : 'primary'"
          :loading="loading"
          :disabled="confirmDisabled"
          @click="emit('confirm')"
        >
          {{ confirmText }}
        </NButton>
      </NSpace>
    </template>
  </NModal>
</template>

<style scoped>
.confirm-body {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.confirm-desc {
  margin: 0;
  line-height: 1.6;
  color: var(--zfrp-text);
  overflow-wrap: anywhere;
}

.confirm-input-block {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.confirm-input-hint {
  margin: 0;
  font-size: 13px;
  color: var(--zfrp-text-muted);
}
</style>
