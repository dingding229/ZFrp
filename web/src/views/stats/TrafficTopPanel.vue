<script setup lang="ts">
import { NCard, NProgress, NSelect, NTag, type DataTableColumns, type SelectOption } from 'naive-ui'
import { computed, h, onUnmounted, ref, watch } from 'vue'
import { api, unwrap, type Schemas } from '@/api/client'
import { ErrorAlert, ResponsiveTable } from '@/components'
import { formatBytes } from '@/utils/format'

type TopBy = 'tunnel' | 'node' | 'frps'
type TopItem = Schemas['TrafficTop']['items'][number]

const props = defineProps<{
  fromIso: string
  toIso: string
  refreshTick: number
}>()

const BY_OPTIONS: SelectOption[] = [
  { label: '按隧道排行', value: 'tunnel' },
  { label: '按节点排行', value: 'node' },
  { label: '按服务端（frps）排行', value: 'frps' },
]

const LIMIT_OPTIONS: SelectOption[] = [
  { label: '前 10 项', value: 10 },
  { label: '前 20 项', value: 20 },
  { label: '前 50 项', value: 50 },
]

const by = ref<TopBy>('tunnel')
const limit = ref<number>(10)
const loading = ref(false)
const error = ref<unknown>(null)
const items = ref<TopItem[]>([])

let fetchSeq = 0
let abortCtrl: AbortController | null = null

const maxTotal = computed(() => {
  let max = 0
  for (const item of items.value) {
    const sum = item.bytes_in + item.bytes_out
    if (sum > max) max = sum
  }
  return max
})

function totalPercent(item: TopItem): number {
  if (maxTotal.value <= 0) return 0
  return Math.round(((item.bytes_in + item.bytes_out) / maxTotal.value) * 100)
}

async function fetchTop() {
  const seq = ++fetchSeq
  abortCtrl?.abort()
  const controller = new AbortController()
  abortCtrl = controller

  loading.value = true
  error.value = null
  try {
    const res = await unwrap(
      api.GET('/stats/top', {
        params: {
          query: {
            from: props.fromIso,
            to: props.toIso,
            by: by.value,
            limit: limit.value,
          },
        },
        signal: controller.signal,
      }),
    )
    if (seq !== fetchSeq) return
    items.value = res.items
  } catch (err) {
    if (seq !== fetchSeq) return
    if (err instanceof Error && err.name === 'AbortError') return
    items.value = []
    error.value = err
  } finally {
    if (seq === fetchSeq) {
      loading.value = false
      if (abortCtrl === controller) abortCtrl = null
    }
  }
}

const columns: DataTableColumns<TopItem> = [
  {
    title: '排名',
    key: 'rank',
    width: 68,
    render: (_row, index) => h('span', { class: 'mono' }, `#${index + 1}`),
  },
  {
    title: '对象',
    key: 'name',
    minWidth: 180,
    render: (row) =>
      h('div', { class: 'top-name-cell' }, [
        h('span', { class: 'top-name-text' }, row.name || row.id),
        row.deleted
          ? h(NTag, { size: 'small', type: 'default' }, { default: () => '已删除' })
          : null,
      ]),
  },
  {
    title: '入站流量',
    key: 'bytes_in',
    width: 120,
    render: (row) => h('span', { class: 'mono' }, formatBytes(row.bytes_in)),
  },
  {
    title: '出站流量',
    key: 'bytes_out',
    width: 120,
    render: (row) => h('span', { class: 'mono' }, formatBytes(row.bytes_out)),
  },
  {
    title: '总流量与占比',
    key: 'total',
    minWidth: 220,
    render: (row) =>
      h('div', { class: 'top-total-cell' }, [
        h('span', { class: 'mono' }, formatBytes(row.bytes_in + row.bytes_out)),
        h(NProgress, {
          type: 'line',
          percentage: totalPercent(row),
          showIndicator: false,
          height: 6,
        }),
      ]),
  },
]

watch(by, () => {
  items.value = []
})

watch(
  [() => props.fromIso, () => props.toIso, () => props.refreshTick, by, limit],
  () => {
    void fetchTop()
  },
  { immediate: true },
)

onUnmounted(() => {
  abortCtrl?.abort()
  abortCtrl = null
})
</script>

<template>
  <NCard title="流量排行" size="small">
    <template #header-extra>
      <div class="top-controls">
        <NSelect
          v-model:value="by"
          :options="BY_OPTIONS"
          aria-label="排行维度"
          class="top-select"
        />
        <NSelect
          v-model:value="limit"
          :options="LIMIT_OPTIONS"
          aria-label="显示数量"
          class="top-limit"
        />
      </div>
    </template>

    <ErrorAlert :error="error" retryable @retry="fetchTop" />

    <ResponsiveTable
      :columns="columns"
      :data="items"
      :row-key="(row) => `${row.id}-${row.deleted}`"
      :loading="loading"
      :scroll-x="720"
      empty-title="暂无流量排行数据"
    >
      <template #card="{ item, index }">
        <div class="top-card">
          <div class="top-card-head">
            <span class="mono top-card-rank">#{{ index + 1 }}</span>
            <span class="top-card-name">{{ item.name || item.id }}</span>
            <NTag v-if="item.deleted" size="small">已删除</NTag>
          </div>
          <div class="top-card-metrics">
            <span>入站：{{ formatBytes(item.bytes_in) }}</span>
            <span>出站：{{ formatBytes(item.bytes_out) }}</span>
            <strong class="mono">合计：{{ formatBytes(item.bytes_in + item.bytes_out) }}</strong>
          </div>
          <NProgress :percentage="totalPercent(item)" :show-indicator="false" :height="6" />
        </div>
      </template>
    </ResponsiveTable>
  </NCard>
</template>

<style scoped>
.top-controls {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.top-select {
  width: 170px;
}

.top-limit {
  width: 110px;
}

:deep(.top-name-cell) {
  display: flex;
  align-items: center;
  gap: 8px;
}

:deep(.top-name-text) {
  overflow-wrap: anywhere;
}

:deep(.top-total-cell) {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.top-card {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.top-card-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.top-card-rank {
  font-weight: 600;
  color: var(--zfrp-text-muted);
}

.top-card-name {
  font-weight: 600;
  overflow-wrap: anywhere;
}

.top-card-metrics {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 12px;
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

@media (max-width: 767px) {
  .top-controls {
    width: 100%;
  }

  .top-select,
  .top-limit {
    width: 100%;
  }
}
</style>
