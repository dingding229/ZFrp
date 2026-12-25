<script setup lang="ts">
import { Check, Copy } from 'lucide-vue-next'
import { NButton, NIcon, useMessage } from 'naive-ui'
import { onUnmounted, ref } from 'vue'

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
const copied = ref(false)
let timer: ReturnType<typeof setTimeout> | null = null

function fallbackCopy(value: string): boolean {
  if (typeof document === 'undefined') return false
  const textarea = document.createElement('textarea')
  textarea.value = value
  textarea.setAttribute('readonly', '')
  textarea.style.position = 'fixed'
  textarea.style.left = '-9999px'
  document.body.appendChild(textarea)
  textarea.select()
  let ok = false
  try {
    ok = document.execCommand('copy')
  } catch {
    ok = false
  }
  document.body.removeChild(textarea)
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
    :size="size"
    :quaternary="quaternary"
    :secondary="!quaternary && secondary"
    :type="copied ? 'success' : type"
    :block="block"
    :disabled="!text"
    :aria-label="iconOnly ? (copied ? copiedLabel : label) : undefined"
    class="copy-btn"
    @click="copy"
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
