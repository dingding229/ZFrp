<script setup lang="ts">
import { Check, Copy } from 'lucide-vue-next'
import { NButton, NIcon, useMessage } from 'naive-ui'
import { onUnmounted, ref, type ComponentPublicInstance } from 'vue'

const props = withDefaults(
  defineProps<{
    text: string
    label?: string
    copiedLabel?: string
    size?: 'tiny' | 'small' | 'medium' | 'large'
    quaternary?: boolean
    secondary?: boolean
    type?: 'default' | 'primary' | 'info'
    iconOnly?: boolean
    block?: boolean
  }>(),
  {
    label: '复制',
    copiedLabel: '已复制',
    size: 'small',
    quaternary: false,
    secondary: true,
    type: 'default',
    iconOnly: false,
    block: false,
  },
)

const message = useMessage()
const btnRef = ref<ComponentPublicInstance | null>(null)
const copied = ref(false)
let timer: ReturnType<typeof setTimeout> | null = null

function fallbackCopy(value: string): boolean {
  if (typeof document === 'undefined') return false
  const btnEl = btnRef.value?.$el instanceof HTMLElement ? btnRef.value.$el : null
  // 将临时 textarea 挂载到当前弹窗/抽屉或父容器内，避免 naive-ui 焦点锁定抢走选区
  const container =
    btnEl?.closest('.n-modal, .n-drawer, [role="dialog"]') ??
    btnEl?.parentElement ??
    document.body

  const textarea = document.createElement('textarea')
  textarea.value = value
  textarea.setAttribute('readonly', '')
  textarea.style.position = 'fixed'
  textarea.style.top = '0'
  textarea.style.left = '0'
  textarea.style.width = '1px'
  textarea.style.height = '1px'
  textarea.style.padding = '0'
  textarea.style.border = '0'
  textarea.style.opacity = '0'
  textarea.style.pointerEvents = 'none'
  container.appendChild(textarea)

  let ok = false
  try {
    textarea.focus({ preventScroll: true })
    textarea.select()
    textarea.setSelectionRange(0, value.length)
    ok = document.execCommand('copy')
  } catch {
    ok = false
  } finally {
    container.removeChild(textarea)
    btnEl?.focus({ preventScroll: true })
  }
  return ok
}

async function copy() {
  if (!props.text) return
  let ok = false
  if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(props.text)
      ok = true
    } catch {
      ok = fallbackCopy(props.text)
    }
  } else {
    ok = fallbackCopy(props.text)
  }

  if (!ok) {
    message.error('复制失败，请手动选中复制')
    return
  }

  copied.value = true
  if (timer !== null) clearTimeout(timer)
  timer = setTimeout(() => {
    copied.value = false
    timer = null
  }, 2000)
}

onUnmounted(() => {
  if (timer !== null) clearTimeout(timer)
})
</script>

<template>
  <NButton
    ref="btnRef"
    :size="size"
    :quaternary="quaternary"
    :secondary="!quaternary && secondary"
    :type="copied ? 'success' : type"
    :block="block"
    :disabled="!text"
    :aria-label="iconOnly ? (copied ? copiedLabel : label) : undefined"
    class="copy-btn"
    @click.stop="copy"
  >
    <template #icon>
      <NIcon :component="copied ? Check : Copy" aria-hidden="true" />
    </template>
    <span v-if="!iconOnly">{{ copied ? copiedLabel : label }}</span>
    <span class="sr-only" aria-live="polite">{{ copied ? copiedLabel : '' }}</span>
  </NButton>
</template>

<style scoped>
.copy-btn {
  flex-shrink: 0;
}
</style>
