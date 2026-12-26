<script setup lang="ts">
import { RefreshCw } from 'lucide-vue-next'
import {
  NButton,
  NDatePicker,
  NIcon,
  NInput,
  NModal,
  NSelect,
  NSpace,
  NTag,
  type DataTableColumns,
  type SelectOption,
} from 'naive-ui'
import { h, onMounted, onUnmounted, ref } from 'vue'
import { api, unwrap, type Schemas } from '@/api/client'
import { CopyButton, ErrorAlert, ResponsiveTable } from '@/components'
import { formatDateTime } from '@/utils/format'
import { BoundedQueryRunner, DEFAULT_QUERY_TIMEOUT_MS } from './boundedQuery'

type AuditLog = Schemas['AuditLog']

const RESULT_OPTIONS: SelectOption[] = [
  { label: '全部结果', value: 'all' },
  { label: '成功', value: 'success' },
  { label: '失败', value: 'failure' },
]

const ACTOR_LABELS: Record<AuditLog['actor'], string> = {
  admin: '管理员',
  system: '系统',
  agent: '节点 Agent',
}

const loading = ref(false)
const error = ref<unknown>(null)
const items = ref<AuditLog[]>([])
const selectedDetail = ref<AuditLog | null>(null)

const page = ref(1)
const pageSize = ref(20)
const total = ref(0)

const actionFilter = ref('')
const targetIdFilter = ref('')
const resultFilter = ref<string>('all')
const timeRange = ref<[number, number] | null>(null)

let unmounted = false

const auditQuery = new BoundedQueryRunner<{ items: AuditLog[]; total: number }>({
  timeoutMs: DEFAULT_QUERY_TIMEOUT_MS,
  async fetcher(signal) {
    const res = await unwrap(
      api.GET('/audit-logs', {
        params: {
          query: {
            page: page.value,
            page_size: pageSize.value,
            action: actionFilter.value.trim() || undefined,
            target_id: targetIdFilter.value.trim() || undefined,
            result:
              resultFilter.value === 'all'
                ? undefined
                : (resultFilter.value as 'success' | 'failure'),
            from: timeRange.value ? new Date(timeRange.value[0]).toISOString() : undefined,
            to: timeRange.value ? new Date(timeRange.value[1]).toISOString() : undefined,
          },
        },
        signal,
      }),
    )
    return { items: res.items, total: res.total }
  },
  onLoadingChange(val) {
    if (!unmounted) loading.value = val
  },
  onSuccess(data) {
    if (unmounted) return
    items.value = data.items
    total.value = data.total
  },
  onError(err) {
    if (!unmounted) error.value = err
  },
})

function fetchAuditLogs() {
  auditQuery.triggerManual()
}

function resetAndFetch() {
  page.value = 1
  auditQuery.triggerManual()
}

function handleClearAction() {
  actionFilter.value = ''
  resetAndFetch()
}

function handleClearTarget() {
  targetIdFilter.value = ''
  resetAndFetch()
}

function formatDetailText(detail: Record<string, unknown>): string {
  try {
    return JSON.stringify(detail, null, 2)
  } catch {
    return String(detail)
  }
}

const columns: DataTableColumns<AuditLog> = [
  {
    title: '时间',
    key: 'created_at',
    width: 180,
    render: (row) => h('span', { class: 'mono' }, formatDateTime(row.created_at)),
  },
  {
    title: '操作者',
    key: 'actor',
    width: 110,
    render: (row) => ACTOR_LABELS[row.actor] ?? row.actor,
  },
  {
    title: '动作',
    key: 'action',
    width: 170,
    render: (row) => h('span', { class: 'mono' }, row.action),
  },
  {
    title: '目标',
    key: 'target_id',
    minWidth: 180,
    render: (row) =>
      h('span', { class: 'mono' }, row.target_id ? `${row.target_type}:${row.target_id}` : row.target_type || '—'),
  },
  {
    title: '来源 IP',
    key: 'ip',
    width: 140,
    render: (row) => h('span', { class: 'mono' }, row.ip || '—'),
  },
  {
    title: '结果',
    key: 'result',
    width: 90,
    render: (row) =>
      h(
        NTag,
        { type: row.result === 'success' ? 'success' : 'error', size: 'small' },
        { default: () => (row.result === 'success' ? '成功' : '失败') },
      ),
  },
  {
    title: '详情',
    key: 'detail',
    width: 90,
    render: (row) =>
      h(
        NButton,
        {
          size: 'small',
          quaternary: true,
          onClick: (e: MouseEvent) => {
            e.stopPropagation()
            selectedDetail.value = row
          },
        },
        { default: () => '查看' },
      ),
  },
]

onMounted(() => {
  fetchAuditLogs()
})

onUnmounted(() => {
  unmounted = true
  auditQuery.dispose()
})
</script>

<template>
  <div class="audit-panel">
    <ErrorAlert :error="error" retryable @retry="fetchAuditLogs" />

    <ResponsiveTable
      :columns="columns"
      :data="items"
      :row-key="(row) => row.id"
      :loading="loading"
      :scroll-x="920"
      :pagination="{ page, pageSize, total }"
      empty-title="暂无审计记录"
      @update:page="(p) => { page = p; void fetchAuditLogs() }"
      @update:page-size="(s) => { pageSize = s; page = 1; void fetchAuditLogs() }"
    >
      <template #toolbar>
        <div class="audit-filters">
          <NInput
            v-model:value="actionFilter"
            clearable
            placeholder="动作（如 tunnel.create）"
            aria-label="按动作筛选"
            class="filter-action"
            @keydown.enter="resetAndFetch"
            @clear="handleClearAction"
          />
          <NInput
            v-model:value="targetIdFilter"
            clearable
            placeholder="目标 ID"
            aria-label="按目标 ID 筛选"
            class="filter-target"
            @keydown.enter="resetAndFetch"
            @clear="handleClearTarget"
          />
          <NSelect
            v-model:value="resultFilter"
            :options="RESULT_OPTIONS"
            aria-label="按结果筛选"
            class="filter-result"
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
          <NButton secondary @click="resetAndFetch">查询</NButton>
        </div>

        <NButton size="small" :loading="loading" @click="fetchAuditLogs">
          <template #icon>
            <NIcon :component="RefreshCw" aria-hidden="true" />
          </template>
          刷新
        </NButton>
      </template>

      <template #card="{ item }">
        <div class="audit-card">
          <div class="audit-card-head">
            <span class="mono audit-action">{{ item.action }}</span>
            <NTag :type="item.result === 'success' ? 'success' : 'error'" size="small">
              {{ item.result === 'success' ? '成功' : '失败' }}
            </NTag>
          </div>
          <div class="audit-card-meta">
            <span>操作者：{{ ACTOR_LABELS[item.actor] ?? item.actor }}</span>
            <span class="mono">IP：{{ item.ip || '—' }}</span>
          </div>
          <div class="audit-card-meta">
            <span class="mono">
              目标：{{ item.target_id ? `${item.target_type}:${item.target_id}` : item.target_type || '—' }}
            </span>
            <span class="mono">{{ formatDateTime(item.created_at) }}</span>
          </div>
        </div>
      </template>

      <template #card-actions="{ item }">
        <NButton size="small" secondary @click="selectedDetail = item">查看详情</NButton>
      </template>
    </ResponsiveTable>

    <NModal
      :show="!!selectedDetail"
      preset="card"
      title="审计详情（已脱敏）"
      aria-label="审计详情（已脱敏）"
      style="width: min(600px, calc(100vw - 24px))"
      @update:show="(val) => !val && (selectedDetail = null)"
    >
      <div v-if="selectedDetail" class="audit-detail">
        <div class="audit-detail-summary">
          <span class="mono">动作：{{ selectedDetail.action }}</span>
          <span class="mono">时间：{{ formatDateTime(selectedDetail.created_at) }}</span>
        </div>
        <pre class="audit-detail-pre mono">{{ formatDetailText(selectedDetail.detail) }}</pre>
        <NSpace justify="end">
          <CopyButton :text="formatDetailText(selectedDetail.detail)" label="复制 JSON" />
          <NButton @click="selectedDetail = null">关闭</NButton>
        </NSpace>
      </div>
    </NModal>
  </div>
</template>

<style scoped>
.audit-panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.audit-filters {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  flex: 1 1 520px;
}

.filter-action {
  width: 170px;
}

.filter-target {
  width: 150px;
}

.filter-result {
  width: 116px;
}

.filter-range {
  min-width: 260px;
}

.audit-card {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.audit-card-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.audit-action {
  font-weight: 600;
  font-size: 13.5px;
}

.audit-card-meta {
  display: flex;
  flex-wrap: wrap;
  justify-content: space-between;
  gap: 4px 12px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
  overflow-wrap: anywhere;
}

.audit-detail {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.audit-detail-summary {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 16px;
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.audit-detail-pre {
  margin: 0;
  padding: 12px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
  white-space: pre-wrap;
  word-break: break-all;
  font-size: 12.5px;
  line-height: 1.55;
  max-height: 50vh;
  overflow: auto;
}

@media (max-width: 767px) {
  .filter-action,
  .filter-target,
  .filter-result,
  .filter-range {
    width: 100%;
    min-width: 0;
  }
}
</style>
