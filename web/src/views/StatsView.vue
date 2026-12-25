<script setup lang="ts">
import { Clock, RefreshCw } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCard,
  NDatePicker,
  NGi,
  NGrid,
  NIcon,
  NRadioButton,
  NRadioGroup,
  NSelect,
  NSpin,
  NStatistic,
  type SelectOption,
} from 'naive-ui'
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { api, isNotImplemented, unwrap, type Schemas } from '@/api/client'
import { useRealtimeSubscription } from '@/api/realtime'
import { ErrorAlert, PageHeader } from '@/components'
import { formatBytes } from '@/utils/format'
import TrafficChart from './stats/TrafficChart.vue'
import TrafficTopPanel from './stats/TrafficTopPanel.vue'
import { buildTrafficBuckets, resolveDisplayTimeZone, type TrafficGranularity } from './stats/trafficTime'

type RangePreset = '24h' | '7d' | '30d' | 'custom'
type ScopeKind = 'all' | 'frps' | 'node' | 'tunnel'

const SCOPE_KIND_OPTIONS: SelectOption[] = [
  { label: '全部范围', value: 'all' },
  { label: '按服务端（frps）', value: 'frps' },
  { label: '按节点', value: 'node' },
  { label: '按隧道', value: 'tunnel' },
]

const loading = ref(false)
const error = ref<unknown>(null)
const refreshTick = ref(0)

const preset = ref<RangePreset>('24h')
const granularity = ref<TrafficGranularity>('hour')
const customRange = ref<[number, number] | null>(null)
const nowAnchorMs = ref(Date.now())

const scopeKind = ref<ScopeKind>('all')
const scopeId = ref<string | null>(null)

const panelTimezone = ref<string | null>(null)
const frpsList = ref<Schemas['Frps'][]>([])
const nodeList = ref<Schemas['Node'][]>([])
const tunnelList = ref<Schemas['Tunnel'][]>([])
const series = ref<Schemas['TrafficSeries'] | null>(null)

let realtimeThrottleTimer: ReturnType<typeof setTimeout> | null = null

const tzInfo = computed(() => resolveDisplayTimeZone(panelTimezone.value))

const scopeTargetOptions = computed<SelectOption[]>(() => {
  if (scopeKind.value === 'frps') {
    return frpsList.value.map((f) => ({ label: `${f.name} (${f.public_host})`, value: f.id }))
  }
  if (scopeKind.value === 'node') {
    return nodeList.value.map((n) => ({ label: `${n.name} (${n.hostname || n.id})`, value: n.id }))
  }
  if (scopeKind.value === 'tunnel') {
    return tunnelList.value.map((t) => ({ label: `${t.name} [${t.type}]`, value: t.id }))
  }
  return []
})

const effectiveBounds = computed(() => {
  if (preset.value === 'custom' && customRange.value) {
    const [start, end] = customRange.value
    return { fromMs: start, toMs: Math.max(start + 60_000, end) }
  }
  const end = nowAnchorMs.value
  const spanMs =
    preset.value === '30d'
      ? 30 * 86_400_000
      : preset.value === '7d'
        ? 7 * 86_400_000
        : 24 * 3_600_000
  return { fromMs: end - spanMs, toMs: end }
})

const fromIso = computed(() => new Date(effectiveBounds.value.fromMs).toISOString())
const toIso = computed(() => new Date(effectiveBounds.value.toMs).toISOString())

const buckets = computed(() =>
  buildTrafficBuckets(
    series.value?.points ?? [],
    granularity.value,
    effectiveBounds.value.fromMs,
    effectiveBounds.value.toMs,
    tzInfo.value.timeZone,
  ),
)

const peakConns = computed(() => {
  let max = 0
  for (const b of buckets.value) {
    if (b.maxConns !== null && b.maxConns > max) max = b.maxConns
  }
  return max
})

const totalBytesIn = computed(() => series.value?.total.bytes_in ?? 0)
const totalBytesOut = computed(() => series.value?.total.bytes_out ?? 0)

async function fetchMetadata() {
  const [settingsRes, frpsRes, nodesRes, tunnelsRes] = await Promise.all([
    unwrap(api.GET('/settings')).catch(() => null),
    unwrap(api.GET('/frps')).catch((err) => (isNotImplemented(err) ? null : null)),
    unwrap(api.GET('/nodes', { params: { query: { page: 1, page_size: 100 } } })).catch(() => null),
    unwrap(api.GET('/tunnels', { params: { query: { page: 1, page_size: 100 } } })).catch(() => null),
  ])
  if (settingsRes) panelTimezone.value = settingsRes.timezone
  if (frpsRes) frpsList.value = frpsRes.items
  if (nodesRes) nodeList.value = nodesRes.items
  if (tunnelsRes) tunnelList.value = tunnelsRes.items
}

async function fetchSeries() {
  if (scopeKind.value !== 'all' && !scopeId.value) {
    series.value = null
    return
  }
  loading.value = true
  error.value = null
  try {
    series.value = await unwrap(
      api.GET('/stats/traffic', {
        params: {
          query: {
            from: fromIso.value,
            to: toIso.value,
            granularity: granularity.value,
            frps_id: scopeKind.value === 'frps' ? (scopeId.value ?? undefined) : undefined,
            node_id: scopeKind.value === 'node' ? (scopeId.value ?? undefined) : undefined,
            tunnel_id: scopeKind.value === 'tunnel' ? (scopeId.value ?? undefined) : undefined,
          },
        },
      }),
    )
  } catch (err) {
    error.value = err
  } finally {
    loading.value = false
  }
}

function handlePresetChange(next: RangePreset) {
  preset.value = next
  if (next === '24h') {
    granularity.value = 'hour'
    nowAnchorMs.value = Date.now()
  } else if (next === '7d' || next === '30d') {
    granularity.value = 'day'
    nowAnchorMs.value = Date.now()
  } else if (next === 'custom' && !customRange.value) {
    const end = Date.now()
    customRange.value = [end - 24 * 3_600_000, end]
  }
}

function refreshAll() {
  if (preset.value !== 'custom') {
    nowAnchorMs.value = Date.now()
  }
  refreshTick.value += 1
  void fetchSeries()
}

watch(scopeKind, () => {
  scopeId.value = null
  if (scopeKind.value === 'all') {
    void fetchSeries()
  }
})

watch([fromIso, toIso, granularity, scopeId], () => {
  void fetchSeries()
})

useRealtimeSubscription(['traffic.updated'], {
  onEvent() {
    if (preset.value === 'custom' || realtimeThrottleTimer !== null) return
    realtimeThrottleTimer = setTimeout(() => {
      realtimeThrottleTimer = null
      refreshAll()
    }, 10_000)
  },
  onResync() {
    refreshAll()
  },
})

onMounted(() => {
  void fetchMetadata()
  void fetchSeries()
})

onUnmounted(() => {
  if (realtimeThrottleTimer !== null) {
    clearTimeout(realtimeThrottleTimer)
    realtimeThrottleTimer = null
  }
})
</script>

<template>
  <section class="stats-page">
    <PageHeader
      title="流量统计"
      subtitle="查看入站/出站流量曲线、并发连接峰值与各维度流量排行。"
    >
      <template #actions>
        <NButton size="small" :loading="loading" @click="refreshAll">
          <template #icon>
            <NIcon :component="RefreshCw" />
          </template>
          刷新
        </NButton>
      </template>
    </PageHeader>

    <NAlert type="info" class="tz-banner">
      <template #icon>
        <NIcon :component="Clock" />
      </template>
      <span>
        统计时区说明：当前图表按
        <strong class="mono">{{ tzInfo.timeZone }}</strong>
        {{ tzInfo.isFallback ? '（浏览器本地时区）' : '（面板全局设置时区）' }}
        展示；其中按小时数据按 UTC 整点汇总、按天数据按面板设置时区切分自然日。缺失采样的时段在曲线中直接断开，不会补画成 0。
      </span>
    </NAlert>

    <NCard size="small" class="filter-card">
      <div class="stats-filters">
        <div class="stats-filter-group">
          <NRadioGroup
            :value="preset"
            size="small"
            @update:value="(v) => handlePresetChange(v as RangePreset)"
          >
            <NRadioButton value="24h">近 24 小时</NRadioButton>
            <NRadioButton value="7d">近 7 天</NRadioButton>
            <NRadioButton value="30d">近 30 天</NRadioButton>
            <NRadioButton value="custom">自定义</NRadioButton>
          </NRadioGroup>

          <NRadioGroup v-model:value="granularity" size="small">
            <NRadioButton value="hour">按小时</NRadioButton>
            <NRadioButton value="day">按天</NRadioButton>
          </NRadioGroup>
        </div>

        <div class="stats-filter-group">
          <NDatePicker
            v-if="preset === 'custom'"
            v-model:value="customRange"
            type="datetimerange"
            placeholder="选择起止时间"
            class="custom-range-picker"
          />

          <NSelect
            v-model:value="scopeKind"
            :options="SCOPE_KIND_OPTIONS"
            aria-label="统计维度"
            class="scope-kind-select"
          />

          <NSelect
            v-if="scopeKind !== 'all'"
            v-model:value="scopeId"
            :options="scopeTargetOptions"
            filterable
            clearable
            placeholder="请选择具体对象"
            aria-label="选择具体对象"
            class="scope-id-select"
          />
        </div>
      </div>
    </NCard>

    <ErrorAlert :error="error" retryable @retry="fetchSeries" />

    <NSpin :show="loading">
      <div class="stats-content">
        <NGrid cols="1 s:2 m:4" :x-gap="12" :y-gap="12" responsive="screen">
          <NGi>
            <NCard size="small">
              <NStatistic label="入站总流量（访问者 → 内网）" :value="formatBytes(totalBytesIn)" />
            </NCard>
          </NGi>
          <NGi>
            <NCard size="small">
              <NStatistic label="出站总流量（内网 → 访问者）" :value="formatBytes(totalBytesOut)" />
            </NCard>
          </NGi>
          <NGi>
            <NCard size="small">
              <NStatistic
                label="双向总流量"
                :value="formatBytes(totalBytesIn + totalBytesOut)"
              />
            </NCard>
          </NGi>
          <NGi>
            <NCard size="small">
              <NStatistic label="区间峰值并发连接" :value="peakConns" />
            </NCard>
          </NGi>
        </NGrid>

        <TrafficChart :buckets="buckets" :loading="loading" />

        <TrafficTopPanel :from-iso="fromIso" :to-iso="toIso" :refresh-tick="refreshTick" />
      </div>
    </NSpin>
  </section>
</template>

<style scoped>
.stats-page {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.tz-banner {
  margin-bottom: 0;
}

.stats-filters {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 10px 16px;
}

.stats-filter-group {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.custom-range-picker {
  min-width: 280px;
}

.scope-kind-select {
  width: 170px;
}

.scope-id-select {
  width: 220px;
}

.stats-content {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

@media (max-width: 767px) {
  .stats-filter-group {
    width: 100%;
  }

  .custom-range-picker,
  .scope-kind-select,
  .scope-id-select {
    width: 100%;
    min-width: 0;
  }
}
</style>
