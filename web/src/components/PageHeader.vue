<script setup lang="ts">
import { ArrowLeft } from 'lucide-vue-next'
import { NButton, NIcon } from 'naive-ui'
import { RouterLink, type RouteLocationRaw } from 'vue-router'

defineProps<{
  title: string
  subtitle?: string
  backTo?: RouteLocationRaw | string
  backLabel?: string
}>()
</script>

<template>
  <header class="page-header">
    <div class="page-header-main">
      <div v-if="backTo" class="page-header-back">
        <RouterLink v-slot="{ navigate, href }" :to="backTo" custom>
          <NButton
            tag="a"
            :href="href"
            size="small"
            quaternary
            class="back-btn"
            @click="navigate"
          >
            <template #icon>
              <NIcon :component="ArrowLeft" aria-hidden="true" />
            </template>
            {{ backLabel ?? '返回' }}
          </NButton>
        </RouterLink>
      </div>
      <div class="page-header-title-row">
        <h1 class="page-header-title">{{ title }}</h1>
        <div v-if="$slots.meta" class="page-header-meta">
          <slot name="meta" />
        </div>
      </div>
      <p v-if="subtitle" class="page-header-subtitle">{{ subtitle }}</p>
    </div>

    <div v-if="$slots.default || $slots.actions" class="page-header-actions">
      <slot />
      <slot name="actions" />
    </div>
  </header>
  <div v-if="$slots.extra" class="page-header-extra">
    <slot name="extra" />
  </div>
</template>

<style scoped>
.page-header {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px 16px;
  margin-bottom: 16px;
  padding-bottom: 12px;
  border-bottom: 1px solid var(--zfrp-border);
}

.page-header-main {
  min-width: 0;
  flex: 1 1 240px;
}

.page-header-back {
  margin-bottom: 6px;
}

.back-btn {
  padding-left: 4px;
  padding-right: 8px;
}

.page-header-title-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 10px;
}

.page-header-title {
  margin: 0;
  font-size: 20px;
  font-weight: 600;
  line-height: 1.35;
  color: var(--zfrp-text);
  overflow-wrap: anywhere;
}

.page-header-meta {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

.page-header-subtitle {
  margin: 4px 0 0;
  font-size: 13px;
  line-height: 1.5;
  color: var(--zfrp-text-muted);
  overflow-wrap: anywhere;
}

.page-header-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.page-header-extra {
  margin-bottom: 16px;
}

@media (max-width: 767px) {
  .page-header-actions {
    width: 100%;
  }
}
</style>
