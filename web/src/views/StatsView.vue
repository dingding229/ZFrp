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
import { api, unwrap, type Schemas } from '@/api/client'
import { useRealtimeSubscription } from '@/api/realtime'
import { ErrorAlert, PageHeader } from '@/components'
import { formatBytes } from '@/utils/format'
import TrafficChart from './stats/TrafficChart.vue'
import TrafficTopPanel from './stats/TrafficTopPanel.vue'
import {
  addDaysInZoneMs,
  alignTrafficBounds,
  buildTrafficBuckets,
  resolveDisplayTimeZone,
  startOfDayInZoneMs,
  startOfUtcHourMs,
  type TrafficGranularity,
} from './stats/trafficTime'

type RangePreset = '24h' | '7d' | '30d' | 'custom'
type ScopeKind = 'all' | 'frps' | 'node' | 'tunnel'

interface LoadedSeriesSnapshot {
  data: Schemas['TrafficSeries']
  fromMs: number
  toMs: number
  granularity: TrafficGranularity
  timeZone: string
}

const SCOPE_KIND_OPTIONS: SelectOption[] = [
  { label: '全部范围', value: 'all' },
  { label: '按服务端（frps）', value: 'frps' },
  { label: '按节点', value: 'node' },
  { label: '按隧道', value: 'tunnel' },
]

const loading = ref(false)
const metadataReady = ref(false)
const settingsLoadFailed = ref(false)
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
const loadedSeries = ref<LoadedSeriesSnapshot | null>(null)

let seriesFetchSeq = 0
let seriesAbortCtrl: AbortController | null = null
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

const needScopeSelection = computed(() => scopeKind.value !== 'all' && !scopeId.value)

const effectiveBounds = computed(() => {
  const tz = tzInfo.value.timeZone
  const now = nowAnchorMs.value

  if (preset.value === 'custom' && customRange.value) {
    return alignTrafficBounds(customRange.value[0], customRange.value[1], granularity.value, tz)
  }

  if (granularity.value === 'hour') {
    const curHour = startOfUtcHourMs(now)
    const hours = preset.value === '30d' ? 30 * 24 : preset.value === '7d' ? 7 * 24 : 24
    const fromMs = curHour - (hours - 1) * 3_600_000
    const toMs = curHour + 3_600_000
    return { fromMs, toMs, truncated: false }
  }

  const todayStart = startOfDayInZoneMs(now, tz)
  const days = preset.value === '30d' ? 30 : preset.value === '7d' ? 7 : 2
  const fromMs = addDaysInZoneMs(todayStart, -(days - 1), tz)
  const toMs = addDaysInZoneMs(todayStart, 1, tz)
  return { fromMs, toMs, truncated: false }
})

const fromIso = computed(() => new Date(effectiveBounds.value.fromMs).toISOString())
const toIso = computed(() => new Date(effectiveBounds.value.toMs).toISOString())

// 使用响应自身附带的查询粒度、边界与时区绘制时间桶，避免切换请求未完成时用新粒度混算旧数据
const buckets = computed(() => {
  const snap = loadedSeries.value
  if (!snap) return []
  return buildTrafficBuckets(
    snap.data.points,
    snap.granularity,
    snap.fromMs,
    snap.toMs,
    snap.timeZone,
  )
})

const hasAnyPoint = computed(() => buckets.value.some((b) => !b.missing))

const statsDisplay = computed(() => {
  const snap = loadedSeries.value
  if (!snap || error.value || needScopeSelection.value) {
    return {
      inbound: '—',
      outbound: '—',
      total: '—',
      peakConns: '—',
    }
  }
  const bytesIn = snap.data.total.bytes_in
  const bytesOut = snap.data.total.bytes_out
  let peak: string | number = '—'
  if (hasAnyPoint.value) {
    let max = 0
    for (const b of buckets.value) {
      if (b.maxConns !== null && b.maxConns > max) max = b.maxConns
    }
    peak = max
  }
  return {
    inbound: formatBytes(bytesIn),
    outbound: formatBytes(bytesOut),
    total: formatBytes(bytesIn + bytesOut),
    peakConns: peak,
  }
})

async function fetchAllNodes(): Promise<Schemas['Node'][]> {
  const all: Schemas['Node'][] = []
  let page = 1
  while (page <= 50) {
    const res = await unwrap(api.GET('/nodes', { params: { query: { page, page_size: 100 } } }))
    all.push(...res.items)
    if (all.length >= res.total || res.items.length === 0) break
    page += 1
  }
  return all
}

async function fetchAllTunnels(): Promise<Schemas['Tunnel'][]> {
  const all: Schemas['Tunnel'][] = []
  let page = 1
  while (page <= 50) {
    const res = await unwrap(api.GET('/tunnels', { params: { query: { page, page_size: 100 } } }))
    all.push(...res.items)
    if (all.length >= res.total || res.items.length === 0) break
    page += 1
  }
  return all
}

async function fetchMetadata() {
  const [settingsRes, frpsRes, nodesRes, tunnelsRes] = await Promise.all([
    unwrap(api.GET('/settings')).catch(() => null),
    unwrap(api.GET('/frps')).catch(() => null),
    fetchAllNodes().catch(() => null),
    fetchAllTunnels().catch(() => null),
  ])
  if (settingsRes) {
    panelTimezone.value = settingsRes.timezone
    settingsLoadFailed.value = false
  } else {
    settingsLoadFailed.value = true
  }
  if (frpsRes) frpsList.value = frpsRes.items
  if (nodesRes) nodeList.value = nodesRes
  if (tunnelsRes) tunnelList.value = tunnelsRes
  metadataReady.value = true
}

async function fetchSeries() {
  const seq = ++seriesFetchSeq
  seriesAbortCtrl?.abort()
  seriesAbortCtrl = null

  if (needScopeSelection.value) {
    loading.value = false
    error.value = null
    loadedSeries.value = null
    return
  }

  const reqFromMs = effectiveBounds.value.fromMs
  const reqToMs = effectiveBounds.value.toMs
  const reqGranularity = granularity.value
  const reqTimeZone = tzInfo.value.timeZone

  const controller = new AbortController()
  seriesAbortCtrl = controller
  loading.value = true
  error.value = null

  try {
    const res = await unwrap(
      api.GET('/stats/traffic', {
        params: {
          query: {
            from: new Date(reqFromMs).toISOString(),
            to: new Date(reqToMs).toISOString(),
            granularity: reqGranularity,
            frps_id: scopeKind.value === 'frps' ? (scopeId.value ?? undefined) : undefined,
            node_id: scopeKind.value === 'node' ? (scopeId.value ?? undefined) : undefined,
            tunnel_id: scopeKind.value === 'tunnel' ? (scopeId.value ?? undefined) : undefined,
          },
        },
        signal: controller.signal,
      }),
    )
    if (seq !== seriesFetchSeq) return
    loadedSeries.value = {
      data: res,
      fromMs: reqFromMs,
      toMs: reqToMs,
      granularity: res.granularity ?? reqGranularity,
      timeZone: reqTimeZone,
    }
  } catch (err) {
    if (seq !== seriesFetchSeq) return
    if (err instanceof Error && err.name === 'AbortError') return
    error.value = err
    loadedSeries.value = null
  } finally {
    if (seq === seriesFetchSeq) {
      loading.value = false
      if (seriesAbortCtrl === controller) {
        seriesAbortCtrl = null
      }
    }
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

function handleScopeKindChange(next: ScopeKind) {
  scopeKind.value = next
  scopeId.value = null
  if (next !== 'all') {
    loadedSeries.value = null
  }
}

function refreshAll() {
  if (preset.value !== 'custom') {
    nowAnchorMs.value = Date.now()
  }
  refreshTick.value += 1
  if (metadataReady.value) {
    void fetchSeries()
  }
}

const queryKey = computed(() =>
  JSON.stringify({
    ready: metadataReady.value,
    fromIso: fromIso.value,
    toIso: toIso.value,
    granularity: granularity.value,
    scopeKind: scopeKind.value,
    scopeId: scopeId.value,
    timeZone: tzInfo.value.timeZone,
  }),
)

watch(queryKey, () => {
  if (!metadataReady.value) return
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
})

onUnmounted(() => {
  seriesAbortCtrl?.abort()
  seriesAbortCtrl = null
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

    <NAlert v-if="settingsLoadFailed && granularity === 'day'" type="warning" class="tz-banner">
      <template #icon>
        <NIcon :component="Clock" />
      </template>
      <span>
        未能读取面板设置中的时区，按天统计暂按浏览器本地时区（<strong class="mono">{{ tzInfo.timeZone }}</strong>）对齐，可能与服务端按面板时区切分的自然日存在偏差。
      </span>
    </NAlert>

    <NAlert v-else type="info" class="tz-banner">
      <template #icon>
        <NIcon :component="Clock" />
      </template>
      <span>
        统计时区说明：当前图表按
        <strong class="mono">{{ tzInfo.timeZone }}</strong>
        {{ tzInfo.isFallback ? '（浏览器本地时区）' : '（面板全局设置时区）' }}
        展示；按小时统计对齐到整点，按天统计对齐到面板时区自然日（“近 7 天”含今天共 7 天）。缺失采样的时段在曲线中直接断开，不会补画成 0。
      </span>
    </NAlert>

    <NAlert v-if="effectiveBounds.truncated" type="warning" class="tz-banner">
      所选时间跨度超过按小时展示上限（1000 小时），已自动从结束时间向前截取最近 1000 小时展示；如需更长跨度请切换为「按天」粒度。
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
            :value="scopeKind"
            :options="SCOPE_KIND_OPTIONS"
            aria-label="统计维度"
            class="scope-kind-select"
            @update:value="(v) => handleScopeKindChange(v as ScopeKind)"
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
              <NStatistic label="入站总流量（访问者 → 内网）" :value="statsDisplay.inbound" />
            </NCard>
          </NGi>
          <NGi>
            <NCard size="small">
              <NStatistic label="出站总流量（内网 → 访问者）" :value="statsDisplay.outbound" />
            </NCard>
          </NGi>
          <NGi>
            <NCard size="small">
              <NStatistic label="双向总流量" :value="statsDisplay.total" />
            </NCard>
          </NGi>
          <NGi>
            <NCard size="small">
              <NStatistic label="区间峰值并发连接" :value="statsDisplay.peakConns" />
            </NCard>
          </NGi>
        </NGrid>

        <TrafficChart
          v-if="!error"
          :buckets="buckets"
          :has-loaded="loadedSeries !== null"
          :loading="loading"
          :need-scope-selection="needScopeSelection"
        />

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
