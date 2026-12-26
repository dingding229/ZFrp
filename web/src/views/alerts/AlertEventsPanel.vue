<script setup lang="ts">
import { RefreshCw } from 'lucide-vue-next'
import {
  NButton,
  NDatePicker,
  NIcon,
  NSelect,
  NSpace,
  NTag,
  type DataTableColumns,
  type SelectOption,
} from 'naive-ui'
import { h, onMounted, onUnmounted, ref } from 'vue'
import { api, unwrap, type Schemas } from '@/api/client'
import { useRealtimeSubscription } from '@/api/realtime'
import { ErrorAlert, ResponsiveTable, StatusBadge } from '@/components'
import { formatDateTime } from '@/utils/format'
import { RULE_TYPE_LABELS } from './alertMeta'

type AlertEvent = Schemas['AlertEvent']
type Delivery = AlertEvent['deliveries'][number]

const STATUS_OPTIONS: SelectOption[] = [
  { label: '全部状态', value: 'all' },
  { label: '告警中', value: 'firing' },
  { label: '已恢复', value: 'resolved' },
]

const DELIVERY_STATUS_META: Record<
  Delivery['status'],
  { label: string; type: 'info' | 'success' | 'error' }
> = {
  pending: { label: '待发送', type: 'info' },
  sent: { label: '已发送', type: 'success' },
  failed: { label: '发送失败', type: 'error' },
}

const loading = ref(false)
const error = ref<unknown>(null)
const events = ref<AlertEvent[]>([])

const page = ref(1)
const pageSize = ref(20)
const total = ref(0)
const statusFilter = ref<string>('all')
const timeRange = ref<[number, number] | null>(null)

let fetchSeq = 0
let abortCtrl: AbortController | null = null
let eventThrottleTimer: ReturnType<typeof setTimeout> | null = null

async function fetchEvents() {
  const seq = ++fetchSeq
  abortCtrl?.abort()
  const controller = new AbortController()
  abortCtrl = controller

  loading.value = true
  error.value = null
  try {
    const res = await unwrap(
      api.GET('/alert-events', {
        params: {
          query: {
            page: page.value,
            page_size: pageSize.value,
            status:
              statusFilter.value === 'all'
                ? undefined
                : (statusFilter.value as 'firing' | 'resolved'),
            from: timeRange.value ? new Date(timeRange.value[0]).toISOString() : undefined,
            to: timeRange.value ? new Date(timeRange.value[1]).toISOString() : undefined,
          },
        },
        signal: controller.signal,
      }),
    )
    if (seq !== fetchSeq) return
    events.value = res.items
    total.value = res.total
  } catch (err) {
    if (seq !== fetchSeq) return
    if (err instanceof Error && err.name === 'AbortError') return
    error.value = err
  } finally {
    if (seq === fetchSeq) {
      loading.value = false
      if (abortCtrl === controller) abortCtrl = null
    }
  }
}

function resetAndFetch() {
  page.value = 1
  void fetchEvents()
}

function scheduleRealtimeRefresh() {
  if (page.value !== 1 || eventThrottleTimer !== null) return
  eventThrottleTimer = setTimeout(() => {
    eventThrottleTimer = null
    if (page.value === 1) void fetchEvents()
  }, 1000)
}

function renderDeliveries(deliveries: Delivery[]) {
  if (!deliveries || deliveries.length === 0) {
    return h('span', { class: 'delivery-empty' }, '无渠道发送记录')
  }
  return h(
    'div',
    { class: 'deliveries-list' },
    deliveries.map((d, idx) => {
      const meta = DELIVERY_STATUS_META[d.status]
      const kindLabel = d.kind === 'resolved' ? '恢复' : '触发'
      return h('div', { key: `${d.channel_name}-${idx}`, class: 'delivery-row' }, [
        h(
          NTag,
          { size: 'small', type: meta.type },
          { default: () => `${d.channel_name}（${kindLabel}·${meta.label}）` },
        ),
        d.last_error
          ? h('span', { class: 'delivery-err' }, d.last_error)
          : null,
      ])
    }),
  )
}

const columns: DataTableColumns<AlertEvent> = [
  {
    title: '状态',
    key: 'status',
    width: 96,
    render: (row) => h(StatusBadge, { kind: 'alert', value: row.status }),
  },
  {
    title: '规则类型',
    key: 'rule_type',
    width: 136,
    render: (row) => h(NTag, { size: 'small' }, { default: () => RULE_TYPE_LABELS[row.rule_type] }),
  },
  {
    title: '目标对象',
    key: 'target_name',
    width: 160,
    render: (row) =>
      h('div', { class: 'target-cell' }, [
        h('span', null, row.target_name || row.target_id),
        h('small', { class: 'mono target-sub' }, row.target_type),
      ]),
  },
  {
    title: '告警内容',
    key: 'message',
    minWidth: 220,
    render: (row) => h('span', { class: 'alert-msg' }, row.message),
  },
  {
    title: '通知投递',
    key: 'deliveries',
    minWidth: 220,
    render: (row) => renderDeliveries(row.deliveries),
  },
  {
    title: '触发 / 恢复时间',
    key: 'fired_at',
    width: 180,
    render: (row) =>
      h('div', { class: 'time-cell mono' }, [
        h('span', null, `触发：${formatDateTime(row.fired_at)}`),
        row.resolved_at ? h('span', null, `恢复：${formatDateTime(row.resolved_at)}`) : null,
      ]),
  },
]

useRealtimeSubscription(['alert.changed'], {
  onEvent() {
    scheduleRealtimeRefresh()
  },
  onResync() {
    void fetchEvents()
  },
})

onMounted(() => {
  void fetchEvents()
})

onUnmounted(() => {
  abortCtrl?.abort()
  abortCtrl = null
  if (eventThrottleTimer !== null) {
    clearTimeout(eventThrottleTimer)
    eventThrottleTimer = null
  }
})
</script>

<template>
  <div class="alert-events-panel">
    <ErrorAlert :error="error" retryable @retry="fetchEvents" />

    <ResponsiveTable
      :columns="columns"
      :data="events"
      :row-key="(row) => row.id"
      :loading="loading"
      :scroll-x="1040"
      :pagination="{ page, pageSize, total }"
      empty-title="暂无告警历史记录"
      @update:page="(p) => { page = p; void fetchEvents() }"
      @update:page-size="(s) => { pageSize = s; page = 1; void fetchEvents() }"
    >
      <template #toolbar>
        <div class="events-filters">
          <NSelect
            v-model:value="statusFilter"
            :options="STATUS_OPTIONS"
            aria-label="按告警状态筛选"
            class="filter-status"
            @update:value="resetAndFetch"
          />
          <NDatePicker
            v-model:value="timeRange"
            type="datetimerange"
            clearable
            placeholder="时间范围"
            class="filter-range"
            @update:value="resetAndFetch"
          />
        </div>
        <NButton size="small" :loading="loading" @click="fetchEvents">
          <template #icon>
            <NIcon :component="RefreshCw" aria-hidden="true" />
          </template>
          刷新
        </NButton>
      </template>

      <template #card="{ item }">
        <div class="alert-event-card">
          <div class="alert-event-head">
            <NSpace size="small">
              <StatusBadge kind="alert" :value="item.status" />
              <NTag size="small">{{ RULE_TYPE_LABELS[item.rule_type] }}</NTag>
            </NSpace>
            <span class="mono alert-event-target">{{ item.target_name || item.target_id }}</span>
          </div>
          <p class="alert-event-msg">{{ item.message }}</p>
          <div class="alert-event-times mono">
            <span>触发：{{ formatDateTime(item.fired_at) }}</span>
            <span v-if="item.resolved_at">恢复：{{ formatDateTime(item.resolved_at) }}</span>
          </div>
          <div v-if="item.deliveries.length > 0" class="alert-event-deliveries">
            <div
              v-for="(d, idx) in item.deliveries"
              :key="`${d.channel_name}-${idx}`"
              class="delivery-row"
            >
              <NTag size="small" :type="DELIVERY_STATUS_META[d.status].type">
                {{ d.channel_name }}（{{ d.kind === 'resolved' ? '恢复' : '触发' }}·{{
                  DELIVERY_STATUS_META[d.status].label
                }}）
              </NTag>
              <span v-if="d.last_error" class="delivery-err">{{ d.last_error }}</span>
            </div>
          </div>
        </div>
      </template>
    </ResponsiveTable>
  </div>
</template>

<style scoped>
.alert-events-panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.events-filters {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  flex: 1 1 360px;
}

.filter-status {
  width: 130px;
}

.filter-range {
  min-width: 280px;
}

:deep(.target-cell),
:deep(.time-cell) {
  display: flex;
  flex-direction: column;
  gap: 2px;
  font-size: 12.5px;
}

:deep(.target-sub) {
  font-size: 11px;
  color: var(--zfrp-text-muted);
}

:deep(.alert-msg) {
  overflow-wrap: anywhere;
}

:deep(.deliveries-list),
.alert-event-deliveries {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

:deep(.delivery-row),
.delivery-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

:deep(.delivery-err),
.delivery-err {
  font-size: 12px;
  color: var(--zfrp-danger);
  overflow-wrap: anywhere;
}

:deep(.delivery-empty) {
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

.alert-event-card {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.alert-event-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.alert-event-target {
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

.alert-event-msg {
  margin: 0;
  font-size: 13.5px;
  line-height: 1.5;
  overflow-wrap: anywhere;
}

.alert-event-times {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 14px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

@media (max-width: 767px) {
  .filter-status,
  .filter-range {
    width: 100%;
    min-width: 0;
  }
}
</style>
