<script setup lang="ts">
import { Inbox } from 'lucide-vue-next'
import { NEmpty, NIcon } from 'naive-ui'
import type { Component } from 'vue'

withDefaults(
  defineProps<{
    title?: string
    description?: string
    icon?: Component
    compact?: boolean
  }>(),
  {
    title: '暂无数据',
    compact: false,
  },
)
</script>

<template>
  <div class="empty-state" :class="{ 'empty-state-compact': compact }">
    <NEmpty :description="title">
      <template #icon>
        <slot name="icon">
          <NIcon :component="icon ?? Inbox" :size="compact ? 28 : 36" aria-hidden="true" />
        </slot>
      </template>
      <template v-if="description || $slots.default || $slots.actions" #extra>
        <p v-if="description" class="empty-state-desc">{{ description }}</p>
        <div v-if="$slots.default || $slots.actions" class="empty-state-actions">
          <slot />
          <slot name="actions" />
        </div>
      </template>
    </NEmpty>
  </div>
</template>

<style scoped>
.empty-state {
  padding: 36px 16px;
  border: 1px dashed var(--zfrp-border);
  border-radius: 6px;
  background-color: var(--zfrp-surface);
}

.empty-state-compact {
  padding: 20px 12px;
}

.empty-state-desc {
  margin: 4px 0 0;
  font-size: 13px;
  color: var(--zfrp-text-muted);
  max-width: 420px;
}

.empty-state-actions {
  margin-top: 12px;
  display: flex;
  flex-wrap: wrap;
  justify-content: center;
  gap: 8px;
}
</style>
