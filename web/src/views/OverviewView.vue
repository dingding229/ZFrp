<script setup lang="ts">
import {
  Activity,
  AlertTriangle,
  ArrowRight,
  BellRing,
  Cable,
  Cpu,
  RefreshCw,
  Server,
} from 'lucide-vue-next'
import { NButton, NCard, NIcon, NSpin, NTag } from 'naive-ui'
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { api, unwrap, type Schemas } from '@/api/client'
import { useRealtimeSubscription } from '@/api/realtime'
import { EmptyState, ErrorAlert, PageHeader, StatusBadge } from '@/components'
import { formatBytes, formatDateTime, formatRelativeTime } from '@/utils/format'
import { createCoalescedScheduler, createVersionedChannel } from '@/utils/requestGuard'
import OnboardingGuide, { type OnboardingKnown } from './overview/OnboardingGuide.vue'

type OverviewData = Schemas['Overview']
type SystemInfoData = Schemas['SystemInfo']
type TrafficAmount = Schemas['TrafficAmount']

const loading = ref(false)
const overview = ref<OverviewData | null>(null)
const overviewError = ref<unknown>(null)

const systemInfo = ref<SystemInfoData | null>(null)
const systemInfoError = ref<unknown>(null)

const overviewChannel = createVersionedChannel()
const systemInfoChannel = createVersionedChannel()
const refreshScheduler = createCoalescedScheduler(() => {
  void loadOverviewOnly()
})

// 当 /overview 返回异常时，分别记录各个接口是否成功，失败项不视为 0
const fallbackCounts = ref<{
  nodesTotal: number
  nodesOnline: number
  frpsTotal: number
  frpcTotal: number
  tunnelsTotal: number
  known: OnboardingKnown
}>({
  nodesTotal: 0,
  nodesOnline: 0,
  frpsTotal: 0,
  frpcTotal: 0,
  tunnelsTotal: 0,
  known: { nodes: false, frps: false, frpc: false, tunnels: false },
})

async function loadFallbackCounts(token: number) {
  const [nodesRes, frpsRes, frpcRes, tunnelsRes] = await Promise.allSettled([
    unwrap(api.GET('/nodes', { params: { query: { page: 1, page_size: 100 } } })),
    unwrap(api.GET('/frps')),
    unwrap(api.GET('/frpc')),
    unwrap(api.GET('/tunnels', { params: { query: { page: 1, page_size: 1 } } })),
  ])

  if (!overviewChannel.isCurrent(token)) return

  let onlineCount = 0
  let nodesKnown = nodesRes.status === 'fulfilled'
  if (nodesRes.status === 'fulfilled') {
    onlineCount = nodesRes.value.items.filter((n) => n.online).length
    if (nodesRes.value.total > nodesRes.value.items.length) {
      if (!overviewChannel.isCurrent(token)) return
      const onlineRes = await unwrap(
        api.GET('/nodes', { params: { query: { page: 1, page_size: 1, online: true } } }),
      ).catch(() => null)
      if (!overviewChannel.isCurrent(token)) return
      if (onlineRes) {
        onlineCount = onlineRes.total
      } else {
        nodesKnown = false
      }
    }
  }

  fallbackCounts.value = {
    nodesTotal: nodesRes.status === 'fulfilled' ? nodesRes.value.total : 0,
    nodesOnline: onlineCount,
    frpsTotal: frpsRes.status === 'fulfilled' ? frpsRes.value.items.length : 0,
    frpcTotal: frpcRes.status === 'fulfilled' ? frpcRes.value.items.length : 0,
    tunnelsTotal: tunnelsRes.status === 'fulfilled' ? tunnelsRes.value.total : 0,
    known: {
      nodes: nodesKnown,
      frps: frpsRes.status === 'fulfilled',
      frpc: frpcRes.status === 'fulfilled',
      tunnels: tunnelsRes.status === 'fulfilled',
    },
  }
}

async function loadOverviewOnly() {
  const token = overviewChannel.begin()
  if (token < 0) return
  loading.value = true
  overviewError.value = null
  try {
    const data = await unwrap(api.GET('/overview'))
    if (!overviewChannel.isCurrent(token)) return
    overview.value = data
  } catch (err) {
    if (!overviewChannel.isCurrent(token)) return
    overview.value = null
    overviewError.value = err
    await loadFallbackCounts(token)
  } finally {
    if (overviewChannel.isCurrent(token)) {
      loading.value = false
    }
  }
}

async function loadSystemInfo() {
  const token = systemInfoChannel.begin()
  if (token < 0) return
  systemInfoError.value = null
  try {
    const data = await unwrap(api.GET('/system/info'))
    if (!systemInfoChannel.isCurrent(token)) return
    systemInfo.value = data
  } catch (err) {
    if (!systemInfoChannel.isCurrent(token)) return
    systemInfo.value = null
    systemInfoError.value = err
  }
}

async function loadAll() {
  await Promise.all([loadOverviewOnly(), loadSystemInfo()])
}

function scheduleRefresh() {
  refreshScheduler.schedule('overview')
}

const guideCounts = computed(() => {
  if (overview.value) {
    return {
      nodesTotal: overview.value.nodes.total,
      nodesOnline: overview.value.nodes.online,
      frpsTotal: overview.value.frps.total,
      frpcTotal: overview.value.frpc.total,
      tunnelsTotal: overview.value.tunnels.total,
      known: { nodes: true, frps: true, frpc: true, tunnels: true },
    }
  }
  return fallbackCounts.value
})

/**
 * traffic_today 正在由 O2 改为可空：为 null/undefined 时显示“暂无数据”，严禁显示 0。
 */
const trafficToday = computed<TrafficAmount | null>(() => {
  if (!overview.value) return null
  const val: TrafficAmount | null | undefined = overview.value.traffic_today
  if (!val || typeof val !== 'object') return null
  return val
})

const trafficTotalText = computed(() => {
  if (!trafficToday.value) return '暂无数据'
  return formatBytes(trafficToday.value.bytes_in + trafficToday.value.bytes_out)
})

useRealtimeSubscription(
  ['node.changed', 'instance.changed', 'tunnel.changed', 'alert.changed', 'node.event', 'traffic.updated'],
  {
    onEvent: () => {
      scheduleRefresh()
    },
    onResync: () => {
      refreshScheduler.cancelPending()
      void loadAll()
    },
  },
)

onMounted(() => {
  void loadAll()
})

onUnmounted(() => {
  refreshScheduler.dispose()
  overviewChannel.dispose()
  systemInfoChannel.dispose()
})
</script>

<template>
  <div class="overview-page">
    <PageHeader title="总览" subtitle="设备、服务端、客户端、隧道运行状态与接入引导">
      <template #actions>
        <NButton secondary :loading="loading" @click="loadAll">
          <template #icon>
            <NIcon :component="RefreshCw" aria-hidden="true" />
          </template>
          刷新
        </NButton>
      </template>
    </PageHeader>

    <OnboardingGuide
      :nodes-total="guideCounts.nodesTotal"
      :nodes-online="guideCounts.nodesOnline"
      :frps-total="guideCounts.frpsTotal"
      :frpc-total="guideCounts.frpcTotal"
      :tunnels-total="guideCounts.tunnelsTotal"
      :known="guideCounts.known"
    />

    <ErrorAlert v-if="overviewError" :error="overviewError" retryable @retry="loadAll" />

    <NSpin :show="loading && !overview">
      <div v-if="overview" class="metrics-grid">
        <NCard size="small" class="metric-card">
          <div class="metric-top">
            <span class="metric-label">设备</span>
            <NIcon :component="Cpu" :size="18" class="metric-icon" aria-hidden="true" />
          </div>
          <div class="metric-value">
            <span class="mono">{{ overview.nodes.online }}</span>
            <span class="metric-sub mono"> / {{ overview.nodes.total }} 在线</span>
          </div>
          <div class="metric-footer">
            <span class="metric-meta">
              离线 {{ Math.max(0, overview.nodes.total - overview.nodes.online) }} 台
            </span>
            <RouterLink to="/devices" class="metric-link">
              管理设备
              <NIcon :component="ArrowRight" :size="14" aria-hidden="true" />
            </RouterLink>
          </div>
        </NCard>

        <NCard size="small" class="metric-card">
          <div class="metric-top">
            <span class="metric-label">服务端（frps）</span>
            <NIcon :component="Server" :size="18" class="metric-icon" aria-hidden="true" />
          </div>
          <div class="metric-value">
            <span class="mono">{{ overview.frps.running }}</span>
            <span class="metric-sub mono"> / {{ overview.frps.total }} 运行中</span>
          </div>
          <div class="metric-footer">
            <NTag
              v-if="overview.frps.failed > 0"
              size="small"
              type="error"
              :bordered="false"
            >
              <template #icon>
                <NIcon :component="AlertTriangle" aria-hidden="true" />
              </template>
              异常 {{ overview.frps.failed }}
            </NTag>
            <span v-else class="metric-meta">无异常实例</span>
            <RouterLink to="/frps" class="metric-link">
              查看 frps
              <NIcon :component="ArrowRight" :size="14" aria-hidden="true" />
            </RouterLink>
          </div>
        </NCard>

        <NCard size="small" class="metric-card">
          <div class="metric-top">
            <span class="metric-label">客户端（frpc）</span>
            <NIcon :component="Cpu" :size="18" class="metric-icon" aria-hidden="true" />
          </div>
          <div class="metric-value">
            <span class="mono">{{ overview.frpc.running }}</span>
            <span class="metric-sub mono"> / {{ overview.frpc.total }} 运行中</span>
          </div>
          <div class="metric-footer">
            <NTag
              v-if="overview.frpc.failed > 0"
              size="small"
              type="error"
              :bordered="false"
            >
              <template #icon>
                <NIcon :component="AlertTriangle" aria-hidden="true" />
              </template>
              异常 {{ overview.frpc.failed }}
            </NTag>
            <span v-else class="metric-meta">无异常连接</span>
            <RouterLink :to="{ name: 'devices', query: { tab: 'frpc' } }" class="metric-link">
              管理连接
              <NIcon :component="ArrowRight" :size="14" aria-hidden="true" />
            </RouterLink>
          </div>
        </NCard>

        <NCard size="small" class="metric-card">
          <div class="metric-top">
            <span class="metric-label">隧道</span>
            <NIcon :component="Cable" :size="18" class="metric-icon" aria-hidden="true" />
          </div>
          <div class="metric-value">
            <span class="mono">{{ overview.tunnels.running }}</span>
            <span class="metric-sub mono"> / {{ overview.tunnels.total }} 运行中</span>
          </div>
          <div class="metric-footer">
            <NTag
              v-if="overview.tunnels.error > 0"
              size="small"
              type="error"
              :bordered="false"
            >
              <template #icon>
                <NIcon :component="AlertTriangle" aria-hidden="true" />
              </template>
              隧道错误 {{ overview.tunnels.error }}
            </NTag>
            <span v-else class="metric-meta">已启用 {{ overview.tunnels.enabled }} 条</span>
            <RouterLink to="/tunnels" class="metric-link">
              管理隧道
              <NIcon :component="ArrowRight" :size="14" aria-hidden="true" />
            </RouterLink>
          </div>
        </NCard>

        <NCard size="small" class="metric-card">
          <div class="metric-top">
            <span class="metric-label">今日流量</span>
            <NIcon :component="Activity" :size="18" class="metric-icon" aria-hidden="true" />
          </div>
          <div class="metric-value">
            <span :class="{ mono: trafficToday !== null }">{{ trafficTotalText }}</span>
          </div>
          <div class="metric-footer">
            <span v-if="trafficToday" class="metric-meta mono">
              入 {{ formatBytes(trafficToday.bytes_in) }} · 出 {{ formatBytes(trafficToday.bytes_out) }}
            </span>
            <span v-else class="metric-meta">尚未收到今日流量采样</span>
            <RouterLink to="/stats" class="metric-link">
              流量详情
              <NIcon :component="ArrowRight" :size="14" aria-hidden="true" />
            </RouterLink>
          </div>
        </NCard>

        <NCard size="small" class="metric-card">
          <div class="metric-top">
            <span class="metric-label">活动告警</span>
            <NIcon :component="BellRing" :size="18" class="metric-icon" aria-hidden="true" />
          </div>
          <div class="metric-value">
            <span class="mono">{{ overview.firing_alerts }}</span>
            <span class="metric-sub"> 条告警中</span>
          </div>
          <div class="metric-footer">
            <StatusBadge
              kind="alert"
              :value="overview.firing_alerts > 0 ? 'firing' : 'resolved'"
              :label="overview.firing_alerts > 0 ? '有告警待处理' : '当前无告警'"
            />
            <RouterLink to="/alerts" class="metric-link">
              告警中心
              <NIcon :component="ArrowRight" :size="14" aria-hidden="true" />
            </RouterLink>
          </div>
        </NCard>
      </div>
    </NSpin>

    <div class="bottom-grid">
      <NCard size="small" title="最近设备与实例事件" class="events-card">
        <template #header-extra>
          <RouterLink :to="{ name: 'logs', query: { tab: 'events' } }" class="metric-link">
            查看日志与事件
            <NIcon :component="ArrowRight" :size="14" aria-hidden="true" />
          </RouterLink>
        </template>

        <EmptyState
          v-if="overview && overview.recent_events.length === 0"
          title="暂无最近事件"
          description="设备连接、配置下发或实例异常等事件会在此显示。"
          compact
        />
        <div v-else-if="overview" class="event-list">
          <RouterLink
            v-for="ev in overview.recent_events"
            :key="ev.id"
            :to="{
              name: 'logs',
              query: {
                tab: 'events',
                node_id: ev.node_id || undefined,
              },
            }"
            class="event-item event-item-link"
          >
            <div class="event-head">
              <div class="event-badges">
                <StatusBadge kind="level" :value="ev.level" />
                <span class="event-node">{{ ev.node_name }}</span>
                <span class="event-type mono">{{ ev.type }}</span>
              </div>
              <span class="event-time" :title="formatDateTime(ev.occurred_at)">
                {{ formatRelativeTime(ev.occurred_at) }}
              </span>
            </div>
            <p class="event-msg">{{ ev.message }}</p>
          </RouterLink>
        </div>
        <EmptyState
          v-else-if="!loading"
          title="事件数据暂不可用"
          description="总览接口返回数据后将展示最近 10 条事件。"
          compact
        />
      </NCard>

      <NCard size="small" title="面板运行信息" class="sysinfo-card">
        <ErrorAlert v-if="systemInfoError" :error="systemInfoError" />
        <dl v-else-if="systemInfo" class="sysinfo-dl">
          <div class="sysinfo-row">
            <dt>面板版本</dt>
            <dd class="mono">{{ systemInfo.version }}</dd>
          </div>
          <div class="sysinfo-row">
            <dt>提交号</dt>
            <dd class="mono">{{ systemInfo.commit || '—' }}</dd>
          </div>
          <div class="sysinfo-row">
            <dt>基准 frp 版本</dt>
            <dd class="mono">{{ systemInfo.frp_baseline_version }}</dd>
          </div>
          <div class="sysinfo-row">
            <dt>数据库架构版本</dt>
            <dd class="mono">{{ systemInfo.schema_version }}</dd>
          </div>
          <div class="sysinfo-row">
            <dt>Agent 协议范围</dt>
            <dd class="mono">
              v{{ systemInfo.agent_protocol.min }} – v{{ systemInfo.agent_protocol.max }}
            </dd>
          </div>
          <div class="sysinfo-row">
            <dt>启动时间</dt>
            <dd>{{ formatDateTime(systemInfo.started_at) }}</dd>
          </div>
        </dl>
      </NCard>
    </div>
  </div>
</template>

<style scoped>
.overview-page {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.metrics-grid {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 12px;
}

@media (max-width: 1024px) {
  .metrics-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

@media (max-width: 640px) {
  .metrics-grid {
    grid-template-columns: 1fr;
  }
}

.metric-card {
  min-width: 0;
}

.metric-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 8px;
}

.metric-label {
  font-size: 13px;
  font-weight: 500;
  color: var(--zfrp-text-muted);
}

.metric-icon {
  color: var(--zfrp-text-muted);
  flex-shrink: 0;
}

.metric-value {
  font-size: 24px;
  font-weight: 700;
  line-height: 1.25;
  color: var(--zfrp-text);
  margin-bottom: 10px;
}

.metric-sub {
  font-size: 13px;
  font-weight: 400;
  color: var(--zfrp-text-muted);
}

.metric-footer {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding-top: 8px;
  border-top: 1px solid var(--zfrp-border);
  font-size: 12.5px;
}

.metric-meta {
  color: var(--zfrp-text-muted);
}

.metric-link {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  color: var(--zfrp-link);
  text-decoration: none;
  font-weight: 500;
  min-height: 24px;
}

.metric-link:hover {
  text-decoration: underline;
}

.event-item-link {
  display: block;
  text-decoration: none;
  color: inherit;
  border-radius: 6px;
  transition: background-color 0.15s ease;
}

.event-item-link:hover {
  background-color: var(--zfrp-surface-muted);
}

.event-item-link:focus-visible {
  outline: 2px solid var(--zfrp-focus-ring);
  outline-offset: 2px;
}

.bottom-grid {
  display: grid;
  grid-template-columns: minmax(0, 2fr) minmax(0, 1fr);
  gap: 12px;
  align-items: start;
}

@media (max-width: 960px) {
  .bottom-grid {
    grid-template-columns: 1fr;
  }
}

.events-card,
.sysinfo-card {
  min-width: 0;
}

.event-list {
  display: flex;
  flex-direction: column;
}

.event-item {
  padding: 10px 8px;
  border-bottom: 1px solid var(--zfrp-border);
}

.event-item:last-child {
  border-bottom: none;
}

.event-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 6px 12px;
  margin-bottom: 4px;
}

.event-badges {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.event-node {
  font-size: 13px;
  font-weight: 600;
  color: var(--zfrp-text);
}

.event-type {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.event-time {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.event-msg {
  margin: 0;
  font-size: 13px;
  line-height: 1.5;
  color: var(--zfrp-text);
  overflow-wrap: anywhere;
}

.sysinfo-dl {
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.sysinfo-row {
  display: flex;
  justify-content: space-between;
  align-items: baseline;
  gap: 12px;
  font-size: 13px;
  padding-bottom: 8px;
  border-bottom: 1px solid var(--zfrp-border);
}

.sysinfo-row:last-child {
  padding-bottom: 0;
  border-bottom: none;
}

.sysinfo-row dt {
  color: var(--zfrp-text-muted);
  flex-shrink: 0;
}

.sysinfo-row dd {
  margin: 0;
  text-align: right;
  overflow-wrap: anywhere;
}
</style>
