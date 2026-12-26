<script setup lang="ts">
import { ArrowDown } from 'lucide-vue-next'
import { NButton, NIcon } from 'naive-ui'
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import type { LogDisplayItem } from './logSession'

export type LogDisplayLine = Extract<LogDisplayItem, { kind: 'line' }>

const ROW_HEIGHT = 26
const OVERSCAN = 12

const props = withDefaults(
  defineProps<{
    items: LogDisplayItem[]
    autoScroll: boolean
    resetTick?: number
    loading?: boolean
    emptyText?: string
  }>(),
  {
    resetTick: 0,
    loading: false,
    emptyText: '暂无日志内容',
  },
)

const emit = defineEmits<{
  'update:autoScroll': [value: boolean]
  selectLine: [line: LogDisplayLine]
}>()

const viewportRef = ref<HTMLElement | null>(null)
const scrollTop = ref(0)
const viewportHeight = ref(420)

let resizeObserver: ResizeObserver | null = null
let rafId: number | null = null
let pendingScrollTop = 0

const totalHeight = computed(() => props.items.length * ROW_HEIGHT)

const startIndex = computed(() => {
  const raw = Math.floor(scrollTop.value / ROW_HEIGHT) - OVERSCAN
  return Math.max(0, raw)
})

const endIndex = computed(() => {
  const visibleCount = Math.ceil(viewportHeight.value / ROW_HEIGHT)
  const raw = Math.floor(scrollTop.value / ROW_HEIGHT) + visibleCount + OVERSCAN
  return Math.min(props.items.length, raw)
})

const visibleItems = computed(() => props.items.slice(startIndex.value, endIndex.value))
const offsetTop = computed(() => startIndex.value * ROW_HEIGHT)

function levelBadgeClass(level: string): string {
  const norm = level.trim().toLowerCase()
  if (norm === 'error' || norm === 'err' || norm === 'fatal') return 'lvl-error'
  if (norm === 'warn' || norm === 'warning') return 'lvl-warn'
  if (norm === 'debug') return 'lvl-debug'
  if (norm === 'trace') return 'lvl-trace'
  return 'lvl-info'
}

function handleScroll() {
  const el = viewportRef.value
  if (!el) return
  pendingScrollTop = el.scrollTop

  const distanceToBottom = el.scrollHeight - el.scrollTop - el.clientHeight
  const atBottom = distanceToBottom <= ROW_HEIGHT * 1.5
  if (atBottom && !props.autoScroll) {
    emit('update:autoScroll', true)
  } else if (!atBottom && props.autoScroll) {
    emit('update:autoScroll', false)
  }

  if (rafId !== null) return
  rafId = requestAnimationFrame(() => {
    rafId = null
    scrollTop.value = pendingScrollTop
  })
}

function scrollToBottom() {
  const el = viewportRef.value
  if (!el) return
  el.scrollTop = el.scrollHeight
  scrollTop.value = el.scrollTop
}

function jumpToBottom() {
  emit('update:autoScroll', true)
  void nextTick(() => {
    scrollToBottom()
  })
}

/** 向前插入历史日志后恢复可视区域偏移量，避免画面跳动。 */
function preservePrependOffset(prependedCount: number) {
  if (prependedCount <= 0) return
  void nextTick(() => {
    const el = viewportRef.value
    if (!el) return
    el.scrollTop += prependedCount * ROW_HEIGHT
    scrollTop.value = el.scrollTop
  })
}

watch(
  [() => props.items.length, () => props.resetTick],
  () => {
    if (!props.autoScroll) return
    void nextTick(() => {
      scrollToBottom()
    })
  },
)

onMounted(() => {
  const el = viewportRef.value
  if (!el) return
  viewportHeight.value = el.clientHeight || 420
  resizeObserver = new ResizeObserver((entries) => {
    for (const entry of entries) {
      viewportHeight.value = entry.contentRect.height || 420
    }
  })
  resizeObserver.observe(el)
})

onUnmounted(() => {
  resizeObserver?.disconnect()
  resizeObserver = null
  if (rafId !== null) {
    cancelAnimationFrame(rafId)
    rafId = null
  }
})

defineExpose({
  scrollToBottom,
  preservePrependOffset,
})
</script>

<template>
  <div class="log-viewer-wrap">
    <div
      ref="viewportRef"
      class="log-viewport"
      tabindex="0"
      role="log"
      aria-label="实例运行日志"
      aria-live="off"
      @scroll.passive="handleScroll"
    >
      <div v-if="items.length === 0 && !loading" class="log-empty">
        {{ emptyText }}
      </div>

      <div v-else class="log-spacer" :style="{ height: `${totalHeight}px` }">
        <div class="log-window" :style="{ transform: `translateY(${offsetTop}px)` }">
          <template v-for="item in visibleItems" :key="item.key">
            <div v-if="item.kind === 'gap'" class="log-gap-row mono">
              —— {{ item.text }} ——
            </div>
            <button
              v-else
              type="button"
              class="log-row"
              @click="emit('selectLine', item)"
            >
              <span v-if="item.timeText" class="log-time mono">{{ item.timeText }}</span>
              <span v-if="item.level" class="log-lvl mono" :class="levelBadgeClass(item.level)">
                {{ item.level.toUpperCase() }}
              </span>
              <span class="log-text mono">{{ item.text }}</span>
            </button>
          </template>
        </div>
      </div>
    </div>

    <NButton
      v-if="!autoScroll && items.length > 0"
      size="small"
      type="primary"
      class="jump-bottom-btn"
      @click="jumpToBottom"
    >
      <template #icon>
        <NIcon :component="ArrowDown" aria-hidden="true" />
      </template>
      回到底部
    </NButton>
  </div>
</template>

<style scoped>
.log-viewer-wrap {
  position: relative;
  border: 1px solid var(--zfrp-border);
  border-radius: 6px;
  background-color: var(--zfrp-surface-muted);
  overflow: hidden;
}

.log-viewport {
  height: clamp(320px, 58vh, 620px);
  overflow: auto;
  overscroll-behavior: contain;
  font-size: 12.5px;
  line-height: 26px;
}

.log-empty {
  display: flex;
  align-items: center;
  justify-content: center;
  height: 100%;
  padding: 24px;
  color: var(--zfrp-text-muted);
  font-size: 13px;
  text-align: center;
}

.log-spacer {
  position: relative;
  min-width: 100%;
}

.log-window {
  position: absolute;
  top: 0;
  left: 0;
  min-width: 100%;
}

.log-gap-row {
  display: flex;
  align-items: center;
  height: 26px;
  padding: 0 12px;
  color: var(--zfrp-warning);
  font-size: 12px;
  white-space: pre;
  user-select: none;
}

.log-row {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  min-width: max-content;
  height: 26px;
  padding: 0 12px;
  border: 0;
  background: transparent;
  color: var(--zfrp-text);
  font: inherit;
  text-align: left;
  cursor: pointer;
  white-space: pre;
}

.log-row:hover,
.log-row:focus-visible {
  background-color: var(--zfrp-surface);
  outline-offset: -2px;
}

.log-time {
  flex-shrink: 0;
  color: var(--zfrp-text-muted);
  font-size: 12px;
}

.log-lvl {
  flex-shrink: 0;
  min-width: 44px;
  font-size: 11px;
  font-weight: 600;
}

.lvl-info {
  color: var(--zfrp-link);
}

.lvl-warn {
  color: var(--zfrp-warning);
}

.lvl-error {
  color: var(--zfrp-danger);
}

.lvl-debug,
.lvl-trace {
  color: var(--zfrp-text-muted);
}

.log-text {
  color: var(--zfrp-text);
}

.jump-bottom-btn {
  position: absolute;
  right: 16px;
  bottom: 16px;
  z-index: 2;
}
</style>
