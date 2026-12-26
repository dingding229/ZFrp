<script setup lang="ts">
import type { Chart as ChartInstance, ChartConfiguration } from 'chart.js'
import { NAlert, NButton, NCard, NSpace, NTag, type DataTableColumns } from 'naive-ui'
import { computed, h, onMounted, onUnmounted, ref, watch } from 'vue'
import { EmptyState, ResponsiveTable } from '@/components'
import { useViewport } from '@/composables/useViewport'
import { useThemeStore } from '@/stores/theme'
import { formatBytes } from '@/utils/format'
import type { TrafficBucket } from './trafficTime'

let chartCtorPromise: Promise<typeof import('chart.js').Chart> | null = null
async function getChartConstructor(): Promise<typeof import('chart.js').Chart> {
  if (!chartCtorPromise) {
    chartCtorPromise = import('chart.js')
      .then((mod) => {
        mod.Chart.register(
          mod.LineController,
          mod.LineElement,
          mod.PointElement,
          mod.CategoryScale,
          mod.LinearScale,
          mod.Tooltip,
          mod.Legend,
        )
        return mod.Chart
      })
      .catch((err) => {
        // 失败的 Promise 不能持久缓存，否则后续重试与刷新无法重新加载图库
        chartCtorPromise = null
        throw err
      })
  }
  return chartCtorPromise
}

const props = defineProps<{
  buckets: TrafficBucket[]
  hasLoaded: boolean
  loading?: boolean
  needScopeSelection?: boolean
}>()

const theme = useThemeStore()
const { isMobile } = useViewport()

const trafficCanvasRef = ref<HTMLCanvasElement | null>(null)
const connsCanvasRef = ref<HTMLCanvasElement | null>(null)
const showTable = ref(false)
const chartLoadError = ref<unknown>(null)
const chartRetryExhausted = ref(false)

let trafficChart: ChartInstance<'line', Array<number | null>, string> | null = null
let connsChart: ChartInstance<'line', Array<number | null>, string> | null = null
let renderSeq = 0
let unmounted = false

const hasAnyPoint = computed(() => props.buckets.some((b) => !b.missing))
const missingCount = computed(() => props.buckets.filter((b) => b.missing).length)

const chartPalette = computed(() => {
  const dark = theme.isDark
  return {
    text: dark ? '#cbd5e1' : '#334155',
    muted: dark ? '#94a3b8' : '#64748b',
    grid: dark ? 'rgba(148, 163, 184, 0.16)' : 'rgba(15, 23, 42, 0.08)',
    tooltipBg: dark ? '#1e293b' : '#0f172a',
    tooltipText: '#f8fafc',
    inbound: dark ? '#38bdf8' : '#2563eb',
    outbound: dark ? '#fbbf24' : '#d97706',
    conns: dark ? '#34d399' : '#059669',
  }
})

function buildTrafficConfig(): ChartConfiguration<'line', Array<number | null>, string> {
  const palette = chartPalette.value
  const labels = props.buckets.map((b) => b.label)
  const inSeries = props.buckets.map((b) => b.bytesIn)
  const outSeries = props.buckets.map((b) => b.bytesOut)
  const pointRadius = props.buckets.length > 48 ? 2 : 3.5

  return {
    type: 'line',
    data: {
      labels,
      datasets: [
        {
          label: '入站流量（实线·圆点）',
          data: inSeries,
          borderColor: palette.inbound,
          backgroundColor: palette.inbound,
          borderWidth: 2,
          borderDash: [],
          pointStyle: 'circle',
          pointRadius,
          pointHoverRadius: 5,
          spanGaps: false,
          tension: 0.15,
        },
        {
          label: '出站流量（虚线·三角）',
          data: outSeries,
          borderColor: palette.outbound,
          backgroundColor: palette.outbound,
          borderWidth: 2,
          borderDash: [6, 4],
          pointStyle: 'triangle',
          pointRadius,
          pointHoverRadius: 5,
          spanGaps: false,
          tension: 0.15,
        },
      ],
    },
    options: {
      responsive: true,
      maintainAspectRatio: false,
      animation: false,
      interaction: {
        mode: 'index',
        intersect: false,
      },
      plugins: {
        legend: {
          position: 'top',
          align: 'start',
          labels: {
            color: palette.text,
            usePointStyle: true,
            boxWidth: 18,
            padding: 14,
            font: { size: isMobile.value ? 11 : 12 },
          },
        },
        tooltip: {
          backgroundColor: palette.tooltipBg,
          titleColor: palette.tooltipText,
          bodyColor: palette.tooltipText,
          padding: 10,
          callbacks: {
            title(items) {
              const idx = items[0]?.dataIndex
              if (idx === undefined) return ''
              return props.buckets[idx]?.fullLabel ?? ''
            },
            label(ctx) {
              const val = ctx.parsed.y
              if (val === null || val === undefined) {
                return `${ctx.dataset.label}: 无采样数据（断开）`
              }
              return `${ctx.dataset.label}: ${formatBytes(val)} (${val.toLocaleString()} B)`
            },
            afterBody(items) {
              const idx = items[0]?.dataIndex
              if (idx === undefined) return []
              const bucket = props.buckets[idx]
              if (!bucket || bucket.missing) return ['该时段无采样数据，图表保持断开']
              return [`峰值并发连接：${bucket.maxConns ?? 0}`]
            },
          },
        },
      },
      scales: {
        x: {
          grid: { color: palette.grid },
          ticks: {
            color: palette.muted,
            maxRotation: 0,
            autoSkip: true,
            maxTicksLimit: isMobile.value ? 5 : 10,
            font: { size: 11 },
          },
        },
        y: {
          beginAtZero: true,
          grid: { color: palette.grid },
          ticks: {
            color: palette.muted,
            font: { size: 11 },
            callback(value) {
              return formatBytes(Number(value))
            },
          },
        },
      },
    },
  }
}

function buildConnsConfig(): ChartConfiguration<'line', Array<number | null>, string> {
  const palette = chartPalette.value
  const labels = props.buckets.map((b) => b.label)
  const connsSeries = props.buckets.map((b) => b.maxConns)
  const pointRadius = props.buckets.length > 48 ? 2 : 3

  return {
    type: 'line',
    data: {
      labels,
      datasets: [
        {
          label: '最大并发连接数（点线·方块）',
          data: connsSeries,
          borderColor: palette.conns,
          backgroundColor: palette.conns,
          borderWidth: 2,
          borderDash: [2, 3],
          pointStyle: 'rect',
          pointRadius,
          pointHoverRadius: 5,
          spanGaps: false,
          tension: 0.15,
        },
      ],
    },
    options: {
      responsive: true,
      maintainAspectRatio: false,
      animation: false,
      interaction: {
        mode: 'index',
        intersect: false,
      },
      plugins: {
        legend: {
          position: 'top',
          align: 'start',
          labels: {
            color: palette.text,
            usePointStyle: true,
            boxWidth: 18,
            font: { size: isMobile.value ? 11 : 12 },
          },
        },
        tooltip: {
          backgroundColor: palette.tooltipBg,
          titleColor: palette.tooltipText,
          bodyColor: palette.tooltipText,
          callbacks: {
            title(items) {
              const idx = items[0]?.dataIndex
              if (idx === undefined) return ''
              return props.buckets[idx]?.fullLabel ?? ''
            },
            label(ctx) {
              const val = ctx.parsed.y
              if (val === null || val === undefined) {
                return '最大并发连接数：无采样数据'
              }
              return `最大并发连接数：${val}`
            },
          },
        },
      },
      scales: {
        x: {
          grid: { color: palette.grid },
          ticks: {
            color: palette.muted,
            maxRotation: 0,
            autoSkip: true,
            maxTicksLimit: isMobile.value ? 5 : 10,
            font: { size: 11 },
          },
        },
        y: {
          beginAtZero: true,
          grid: { color: palette.grid },
          ticks: {
            color: palette.muted,
            precision: 0,
            font: { size: 11 },
          },
        },
      },
    },
  }
}

async function renderCharts(isRetry = false) {
  const seq = ++renderSeq
  chartLoadError.value = null
  if (!props.hasLoaded || !hasAnyPoint.value) {
    chartRetryExhausted.value = false
    trafficChart?.destroy()
    trafficChart = null
    connsChart?.destroy()
    connsChart = null
    return
  }

  let ChartCtor: typeof import('chart.js').Chart
  try {
    ChartCtor = await getChartConstructor()
  } catch (err) {
    if (!unmounted && seq === renderSeq) {
      if (isRetry) {
        chartRetryExhausted.value = true
      }
      chartLoadError.value = err
    }
    return
  }
  if (unmounted || seq !== renderSeq || !props.hasLoaded || !hasAnyPoint.value) {
    return
  }

  chartRetryExhausted.value = false

  if (trafficCanvasRef.value) {
    trafficChart?.destroy()
    trafficChart = new ChartCtor(trafficCanvasRef.value, buildTrafficConfig())
  }
  if (connsCanvasRef.value) {
    connsChart?.destroy()
    connsChart = new ChartCtor(connsCanvasRef.value, buildConnsConfig())
  }
}

function retryLoadChart() {
  if (chartRetryExhausted.value) return
  void renderCharts(true)
}

function reloadPage() {
  window.location.reload()
}

const tableColumns: DataTableColumns<TrafficBucket> = [
  {
    title: '时段',
    key: 'fullLabel',
    minWidth: 200,
    render: (row) => h('span', { class: 'mono' }, row.fullLabel),
  },
  {
    title: '入站流量',
    key: 'bytesIn',
    width: 140,
    render: (row) => (row.missing ? '无数据（断开）' : formatBytes(row.bytesIn)),
  },
  {
    title: '出站流量',
    key: 'bytesOut',
    width: 140,
    render: (row) => (row.missing ? '无数据（断开）' : formatBytes(row.bytesOut)),
  },
  {
    title: '最大并发连接',
    key: 'maxConns',
    width: 130,
    render: (row) => (row.missing ? '—' : String(row.maxConns ?? 0)),
  },
]

watch(
  [() => props.buckets, () => props.hasLoaded, () => theme.isDark, isMobile],
  () => {
    void renderCharts()
  },
  { flush: 'post' },
)

onMounted(() => {
  void renderCharts()
})

onUnmounted(() => {
  unmounted = true
  renderSeq += 1
  trafficChart?.destroy()
  trafficChart = null
  connsChart?.destroy()
  connsChart = null
})
</script>

<template>
  <div class="traffic-charts-stack">
    <NCard title="流量趋势" size="small">
      <template #header-extra>
        <div class="chart-header-extra">
          <NTag v-if="hasLoaded && missingCount > 0 && hasAnyPoint" size="small" type="info">
            缺失 {{ missingCount }} 个时段（已断开）
          </NTag>
          <NButton
            v-if="hasLoaded && buckets.length > 0"
            size="small"
            secondary
            @click="showTable = !showTable"
          >
            {{ showTable ? '隐藏数据明细' : '查看数据明细' }}
          </NButton>
        </div>
      </template>

      <EmptyState
        v-if="needScopeSelection"
        title="请选择具体查询对象"
        description="已在筛选栏选定统计维度，请在右侧下拉框中选择具体的服务端、节点或隧道。"
        compact
      />

      <EmptyState
        v-else-if="!hasLoaded && !loading"
        title="暂无图表数据"
        description="当前未能加载流量曲线数据。"
        compact
      />

      <EmptyState
        v-else-if="hasLoaded && !loading && !hasAnyPoint"
        title="所选时段暂无流量采样"
        description="缺失数据的时段不会按 0 填充；当设备上报采样数据后将自动绘制曲线。"
        compact
      />

      <NAlert v-else-if="hasLoaded && hasAnyPoint && chartLoadError" type="error" title="图表库加载失败">
        <p style="margin: 0 0 10px">
          <template v-if="!chartRetryExhausted">
            未能加载图表渲染模块（可能面板已升级或网络波动），您仍可点击右上角“查看数据明细”查看表格数据。
          </template>
          <template v-else>
            原地重试仍失败（可能是共享依赖文件失效或面板已升级），请手动刷新页面以重新加载图表模块（当前筛选条件需在刷新后重新选择）。
          </template>
        </p>
        <NSpace size="small">
          <NButton
            v-if="!chartRetryExhausted"
            size="small"
            type="primary"
            @click="retryLoadChart"
          >
            重试加载
          </NButton>
          <NButton
            size="small"
            :type="chartRetryExhausted ? 'primary' : 'default'"
            :secondary="!chartRetryExhausted"
            @click="reloadPage"
          >
            刷新页面
          </NButton>
        </NSpace>
      </NAlert>

      <template v-else-if="hasLoaded && hasAnyPoint">
        <p class="chart-a11y-hint">
          入站为实线圆点，出站为虚线三角，无数据时段保持断开（不计为 0）。支持点击或悬停查看数值。
        </p>
        <div class="chart-box" :class="{ 'chart-box-mobile': isMobile }">
          <canvas
            ref="trafficCanvasRef"
            role="img"
            aria-label="入站与出站流量趋势折线图，缺失时段已断开"
          />
        </div>
      </template>
    </NCard>

    <NCard v-if="hasLoaded && hasAnyPoint && !chartLoadError" title="最大并发连接数" size="small">
      <div class="chart-box-sm" :class="{ 'chart-box-sm-mobile': isMobile }">
        <canvas
          ref="connsCanvasRef"
          role="img"
          aria-label="最大并发连接数折线图，缺失时段已断开"
        />
      </div>
    </NCard>

    <NCard v-if="showTable && hasLoaded && buckets.length > 0" title="时段数据明细" size="small">
      <ResponsiveTable
        :columns="tableColumns"
        :data="buckets"
        :row-key="(row) => row.key"
        :scroll-x="620"
        aria-label="时段数据明细"
      >
        <template #card="{ item }">
          <div class="bucket-card">
            <div class="mono bucket-card-time">{{ item.fullLabel }}</div>
            <div v-if="item.missing" class="bucket-card-missing">无采样数据（图表断开）</div>
            <div v-else class="bucket-card-metrics">
              <span>入站：{{ formatBytes(item.bytesIn) }}</span>
              <span>出站：{{ formatBytes(item.bytesOut) }}</span>
              <span>并发：{{ item.maxConns ?? 0 }}</span>
            </div>
          </div>
        </template>
      </ResponsiveTable>
    </NCard>
  </div>
</template>

<style scoped>
.traffic-charts-stack {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.chart-header-extra {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.chart-a11y-hint {
  margin: 0 0 8px;
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

.chart-box {
  position: relative;
  width: 100%;
  height: 320px;
}

.chart-box-mobile {
  height: 240px;
}

.chart-box-sm {
  position: relative;
  width: 100%;
  height: 220px;
}

.chart-box-sm-mobile {
  height: 180px;
}

.bucket-card {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.bucket-card-time {
  font-size: 12.5px;
  font-weight: 600;
}

.bucket-card-missing {
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

.bucket-card-metrics {
  display: flex;
  flex-wrap: wrap;
  gap: 6px 14px;
  font-size: 12.5px;
  color: var(--zfrp-text);
}
</style>
