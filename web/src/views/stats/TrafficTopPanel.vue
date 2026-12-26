<script setup lang="ts">
import { NAlert, NCard, NProgress, NSelect, NTag, type DataTableColumns, type SelectOption } from 'naive-ui'
import { computed, h, onUnmounted, ref, watch } from 'vue'
import { api, unwrap, type Schemas } from '@/api/client'
import { ErrorAlert, ResponsiveTable } from '@/components'
import { formatBytes, formatDateTime } from '@/utils/format'
import type { TrafficGranularity } from './trafficTime'

type TopBy = 'tunnel' | 'node' | 'frps'
type TopItem = Schemas['TrafficTop']['items'][number]
type TrafficTopPayload = Schemas['TrafficTop'] & {
  effective_from?: string
  effective_to?: string
  effective_bucket?: TrafficGranularity
  saturated?: boolean
}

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
const effectiveFrom = ref<string | null>(null)
const effectiveTo = ref<string | null>(null)
const effectiveBucket = ref<TrafficGranularity | null>(null)
const saturated = ref(false)
const requestedFromSnapshot = ref<string>('')
const requestedToSnapshot = ref<string>('')

let fetchSeq = 0
let abortCtrl: AbortController | null = null

const hasRangeMismatch = computed(() => {
  if (!effectiveFrom.value || !effectiveTo.value) return false
  const ef = Date.parse(effectiveFrom.value)
  const et = Date.parse(effectiveTo.value)
  const rf = Date.parse(requestedFromSnapshot.value)
  const rt = Date.parse(requestedToSnapshot.value)
  if ([ef, et, rf, rt].some(Number.isNaN)) return false
  return Math.abs(ef - rf) >= 60_000 || Math.abs(et - rt) >= 60_000
})

const formatMetric = (bytes: number) => `${saturated.value ? '≥ ' : ''}${formatBytes(bytes)}`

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
  const reqFrom = props.fromIso
  const reqTo = props.toIso
  try {
    const res = (await unwrap(
      api.GET('/stats/top', {
        params: {
          query: {
            from: reqFrom,
            to: reqTo,
            by: by.value,
            limit: limit.value,
          },
        },
        signal: controller.signal,
      }),
    )) as TrafficTopPayload
    if (seq !== fetchSeq) return
    items.value = res.items
    effectiveFrom.value = res.effective_from ?? null
    effectiveTo.value = res.effective_to ?? null
    effectiveBucket.value = res.effective_bucket ?? null
    saturated.value = Boolean(res.saturated)
    requestedFromSnapshot.value = reqFrom
    requestedToSnapshot.value = reqTo
  } catch (err) {
    if (seq !== fetchSeq) return
    if (err instanceof Error && err.name === 'AbortError') return
    items.value = []
    effectiveFrom.value = null
    effectiveTo.value = null
    effectiveBucket.value = null
    saturated.value = false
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
    render: (row) => h('span', { class: 'mono' }, formatMetric(row.bytes_in)),
  },
  {
    title: '出站流量',
    key: 'bytes_out',
    width: 120,
    render: (row) => h('span', { class: 'mono' }, formatMetric(row.bytes_out)),
  },
  {
    title: '总流量与占比',
    key: 'total',
    minWidth: 220,
    render: (row) =>
      h('div', { class: 'top-total-cell' }, [
        h('span', { class: 'mono' }, formatMetric(row.bytes_in + row.bytes_out)),
        h(NProgress, {
          type: 'line',
          percentage: totalPercent(row),
          showIndicator: false,
          height: 6,
          'aria-label': `${row.name || row.id} 流量占比`,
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

    <NAlert
      v-if="hasRangeMismatch || saturated"
      :type="saturated ? 'warning' : 'info'"
      class="top-notice"
    >
      <div v-if="hasRangeMismatch" class="mono">
        排行实际统计范围：{{ formatDateTime(effectiveFrom!) }} ~ {{ formatDateTime(effectiveTo!) }}
        <span v-if="effectiveBucket">（实际粒度：{{ effectiveBucket === 'day' ? '按天' : '按小时' }}）</span>
      </div>
      <div v-if="saturated">
        部分排行对象累计流量已达到统计上限，所示数值为下限（≥）。
      </div>
    </NAlert>
    <p v-else-if="effectiveFrom && effectiveTo" class="top-effective-note mono">
      实际统计范围：{{ formatDateTime(effectiveFrom) }} ~ {{ formatDateTime(effectiveTo) }}
      <template v-if="effectiveBucket">（{{ effectiveBucket === 'day' ? '按天' : '按小时' }}汇总）</template>
    </p>

    <ResponsiveTable
      :columns="columns"
      :data="items"
      :row-key="(row) => `${row.id}-${row.deleted}`"
      :loading="loading"
      :scroll-x="720"
      empty-title="暂无流量排行数据"
      aria-label="流量排行"
    >
      <template #card="{ item, index }">
        <div class="top-card">
          <div class="top-card-head">
            <span class="mono top-card-rank">#{{ index + 1 }}</span>
            <span class="top-card-name">{{ item.name || item.id }}</span>
            <NTag v-if="item.deleted" size="small">已删除</NTag>
          </div>
          <div class="top-card-metrics">
            <span>入站：{{ formatMetric(item.bytes_in) }}</span>
            <span>出站：{{ formatMetric(item.bytes_out) }}</span>
            <strong class="mono">合计：{{ formatMetric(item.bytes_in + item.bytes_out) }}</strong>
          </div>
          <NProgress
            :aria-label="`${item.name || item.id} 流量占比`"
            :percentage="totalPercent(item)"
            :show-indicator="false"
            :height="6"
          />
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

.top-notice {
  margin-bottom: 10px;
}

.top-effective-note {
  margin: 0 0 10px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
  overflow-wrap: anywhere;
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
