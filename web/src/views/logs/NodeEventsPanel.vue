<script setup lang="ts">
import { RefreshCw } from 'lucide-vue-next'
import { NButton, NDatePicker, NIcon, NSelect, type DataTableColumns, type SelectOption } from 'naive-ui'
import { computed, h, onMounted, ref } from 'vue'
import { api, isNotImplemented, unwrap, type Schemas } from '@/api/client'
import { useRealtimeSubscription } from '@/api/realtime'
import { ErrorAlert, ResponsiveTable, StatusBadge } from '@/components'
import { formatDateTime } from '@/utils/format'

type NodeEvent = Schemas['NodeEvent']
type NodeItem = Schemas['Node']

const LEVEL_OPTIONS: SelectOption[] = [
  { label: '全部级别', value: 'all' },
  { label: '信息', value: 'info' },
  { label: '警告', value: 'warning' },
  { label: '错误', value: 'error' },
]

const loading = ref(false)
const error = ref<unknown>(null)
const items = ref<NodeEvent[]>([])
const nodes = ref<NodeItem[]>([])

const page = ref(1)
const pageSize = ref(20)
const total = ref(0)

const nodeFilter = ref<string | null>(null)
const levelFilter = ref<string>('all')
const timeRange = ref<[number, number] | null>(null)

const nodeOptions = computed<SelectOption[]>(() =>
  nodes.value.map((n) => ({ label: n.name, value: n.id })),
)

async function fetchNodes() {
  try {
    const res = await unwrap(api.GET('/nodes', { params: { query: { page: 1, page_size: 100 } } }))
    nodes.value = res.items
  } catch (err) {
    if (!isNotImplemented(err)) {
      // 节点列表仅用于筛选下拉，不阻塞事件主查询
    }
  }
}

async function fetchEvents() {
  loading.value = true
  error.value = null
  try {
    const res = await unwrap(
      api.GET('/events', {
        params: {
          query: {
            page: page.value,
            page_size: pageSize.value,
            node_id: nodeFilter.value || undefined,
            level:
              levelFilter.value === 'all'
                ? undefined
                : (levelFilter.value as 'info' | 'warning' | 'error'),
            from: timeRange.value ? new Date(timeRange.value[0]).toISOString() : undefined,
            to: timeRange.value ? new Date(timeRange.value[1]).toISOString() : undefined,
          },
        },
      }),
    )
    items.value = res.items
    total.value = res.total
  } catch (err) {
    error.value = err
  } finally {
    loading.value = false
  }
}

function resetAndFetch() {
  page.value = 1
  void fetchEvents()
}

const columns: DataTableColumns<NodeEvent> = [
  {
    title: '时间',
    key: 'occurred_at',
    width: 180,
    render: (row) => h('span', { class: 'mono' }, formatDateTime(row.occurred_at)),
  },
  {
    title: '级别',
    key: 'level',
    width: 96,
    render: (row) => h(StatusBadge, { kind: 'level', value: row.level }),
  },
  {
    title: '节点',
    key: 'node_name',
    width: 150,
    ellipsis: { tooltip: true },
  },
  {
    title: '事件类型',
    key: 'type',
    width: 170,
    render: (row) => h('span', { class: 'mono' }, row.type),
  },
  {
    title: '说明',
    key: 'message',
    minWidth: 240,
    render: (row) => h('span', { class: 'event-msg' }, row.message),
  },
]

useRealtimeSubscription(['node.event'], {
  onEvent() {
    if (page.value === 1) {
      void fetchEvents()
    }
  },
  onResync() {
    void fetchEvents()
  },
})

onMounted(() => {
  void fetchNodes()
  void fetchEvents()
})
</script>

<template>
  <div class="events-panel">
    <ErrorAlert :error="error" retryable @retry="fetchEvents" />

    <ResponsiveTable
      :columns="columns"
      :data="items"
      :row-key="(row) => row.id"
      :loading="loading"
      :scroll-x="840"
      :pagination="{ page, pageSize, total }"
      empty-title="暂无节点或实例事件"
      @update:page="(p) => { page = p; void fetchEvents() }"
      @update:page-size="(s) => { pageSize = s; page = 1; void fetchEvents() }"
    >
      <template #toolbar>
        <div class="events-filters">
          <NSelect
            v-model:value="nodeFilter"
            :options="nodeOptions"
            clearable
            filterable
            placeholder="全部节点"
            aria-label="按节点筛选"
            class="filter-node"
            @update:value="resetAndFetch"
          />
          <NSelect
            v-model:value="levelFilter"
            :options="LEVEL_OPTIONS"
            aria-label="按级别筛选"
            class="filter-level"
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
            <NIcon :component="RefreshCw" />
          </template>
          刷新
        </NButton>
      </template>

      <template #card="{ item }">
        <div class="event-card">
          <div class="event-card-head">
            <StatusBadge kind="level" :value="item.level" />
            <span class="mono event-card-type">{{ item.type }}</span>
          </div>
          <p class="event-card-msg">{{ item.message }}</p>
          <div class="event-card-meta">
            <span>节点：{{ item.node_name }}</span>
            <span class="mono">{{ formatDateTime(item.occurred_at) }}</span>
          </div>
        </div>
      </template>
    </ResponsiveTable>
  </div>
</template>

<style scoped>
.events-panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.events-filters {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  flex: 1 1 420px;
}

.filter-node {
  width: 180px;
}

.filter-level {
  width: 120px;
}

.filter-range {
  min-width: 280px;
}

:deep(.event-msg) {
  overflow-wrap: anywhere;
}

.event-card {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.event-card-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.event-card-type {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.event-card-msg {
  margin: 0;
  font-size: 13.5px;
  line-height: 1.5;
  overflow-wrap: anywhere;
}

.event-card-meta {
  display: flex;
  flex-wrap: wrap;
  justify-content: space-between;
  gap: 4px 12px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

@media (max-width: 767px) {
  .filter-node,
  .filter-level,
  .filter-range {
    width: 100%;
    min-width: 0;
  }
}
</style>
