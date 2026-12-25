<script setup lang="ts">
import { RefreshCw, RotateCcw } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCard,
  NIcon,
  NPagination,
  NProgress,
  NSpin,
  NTag,
} from 'naive-ui'
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { api, unwrap, type Schemas } from '@/api/client'
import { useRealtimeSubscription } from '@/api/realtime'
import { EmptyState, ErrorAlert, StatusBadge } from '@/components'
import { useViewport } from '@/composables/useViewport'
import { formatDateTime } from '@/utils/format'
import { UPGRADE_ITEM_DESC, UPGRADE_ITEM_STEP_PERCENT } from './releaseMeta'

type UpgradeJob = Schemas['UpgradeJob']
type UpgradeJobItem = UpgradeJob['items'][number]

const props = defineProps<{
  focusJobId: string | null
}>()

const { isMobile } = useViewport()
const loading = ref(false)
const refreshingId = ref<string | null>(null)
const error = ref<unknown>(null)
const jobs = ref<UpgradeJob[]>([])

const page = ref(1)
const pageSize = ref(10)
const total = ref(0)

let pollTimer: ReturnType<typeof setInterval> | null = null

const activeJobs = computed(() =>
  jobs.value.filter((j) => j.status === 'pending' || j.status === 'running'),
)

function summarizeJob(job: UpgradeJob) {
  let succeeded = 0
  let rolledBack = 0
  let failed = 0
  let active = 0
  for (const item of job.items) {
    if (item.status === 'succeeded') succeeded += 1
    else if (item.status === 'rolled_back') rolledBack += 1
    else if (item.status === 'failed') failed += 1
    else active += 1
  }
  return { succeeded, rolledBack, failed, active, total: job.items.length }
}

function progressStatus(item: UpgradeJobItem): 'default' | 'success' | 'warning' | 'error' {
  if (item.status === 'succeeded') return 'success'
  if (item.status === 'rolled_back') return 'warning'
  if (item.status === 'failed') return 'error'
  return 'default'
}

async function fetchJobs(silent = false) {
  if (!silent) loading.value = true
  error.value = null
  try {
    const res = await unwrap(
      api.GET('/upgrades', {
        params: {
          query: {
            page: page.value,
            page_size: pageSize.value,
          },
        },
      }),
    )
    jobs.value = res.items
    total.value = res.total
  } catch (err) {
    if (!silent) error.value = err
  } finally {
    if (!silent) loading.value = false
  }
}

async function refreshSingleJob(jobId: string) {
  refreshingId.value = jobId
  try {
    const updated = await unwrap(
      api.GET('/upgrades/{id}', {
        params: { path: { id: jobId } },
      }),
    )
    const idx = jobs.value.findIndex((j) => j.id === jobId)
    if (idx >= 0) {
      jobs.value[idx] = updated
    } else if (page.value === 1) {
      jobs.value = [updated, ...jobs.value]
    }
  } catch (err) {
    error.value = err
  } finally {
    refreshingId.value = null
  }
}

function ensurePolling() {
  if (activeJobs.value.length > 0 && pollTimer === null) {
    pollTimer = setInterval(() => {
      void fetchJobs(true)
    }, 3000)
  } else if (activeJobs.value.length === 0 && pollTimer !== null) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

watch(activeJobs, () => {
  ensurePolling()
})

watch(
  () => props.focusJobId,
  (id) => {
    if (!id) return
    page.value = 1
    void fetchJobs()
  },
)

useRealtimeSubscription(['upgrade.changed'], {
  onEvent(event) {
    if (event.entityId && jobs.value.some((j) => j.id === event.entityId)) {
      void refreshSingleJob(event.entityId)
    } else if (page.value === 1) {
      void fetchJobs(true)
    }
  },
  onResync() {
    void fetchJobs(true)
  },
})

onMounted(() => {
  void fetchJobs()
})

onUnmounted(() => {
  if (pollTimer !== null) {
    clearInterval(pollTimer)
    pollTimer = null
  }
})

defineExpose({ refresh: () => fetchJobs() })
</script>

<template>
  <div class="jobs-panel">
    <div class="jobs-toolbar">
      <span class="jobs-summary">
        共 {{ total }} 个版本切换任务
        <template v-if="activeJobs.length > 0">（{{ activeJobs.length }} 个进行中，自动刷新中）</template>
      </span>
      <NButton size="small" :loading="loading" @click="fetchJobs()">
        <template #icon>
          <NIcon :component="RefreshCw" />
        </template>
        刷新
      </NButton>
    </div>

    <ErrorAlert :error="error" retryable @retry="fetchJobs()" />

    <NSpin :show="loading">
      <EmptyState
        v-if="!loading && !error && jobs.length === 0"
        title="暂无版本切换任务"
        description="在「可用版本」中选中一个版本并选择实例后，可在此查看实时切换进度、回退结果与错误原因。"
        compact
      />

      <div v-else class="jobs-list">
        <NCard
          v-for="job in jobs"
          :key="job.id"
          size="small"
          class="job-card"
          :class="{ 'job-card-focus': focusJobId === job.id }"
        >
          <template #header>
            <div class="job-header">
              <div class="job-title-left">
                <StatusBadge kind="upgrade" :value="job.status" />
                <span class="mono job-target">目标版本 v{{ job.target_version }}</span>
                <span class="mono job-id">{{ job.id }}</span>
              </div>
              <div class="job-title-right">
                <NTag size="small" type="success" :bordered="false">
                  成功 {{ summarizeJob(job).succeeded }}
                </NTag>
                <NTag
                  v-if="summarizeJob(job).rolledBack > 0"
                  size="small"
                  type="warning"
                  :bordered="false"
                >
                  已自动回退 {{ summarizeJob(job).rolledBack }}
                </NTag>
                <NTag
                  v-if="summarizeJob(job).failed > 0"
                  size="small"
                  type="error"
                  :bordered="false"
                >
                  失败 {{ summarizeJob(job).failed }}
                </NTag>
                <NButton
                  size="small"
                  quaternary
                  :loading="refreshingId === job.id"
                  aria-label="刷新任务进度"
                  @click="refreshSingleJob(job.id)"
                >
                  <template #icon>
                    <NIcon :component="RefreshCw" />
                  </template>
                </NButton>
              </div>
            </div>
          </template>

          <div class="job-times mono">
            <span>创建时间：{{ formatDateTime(job.created_at) }}</span>
            <span>完成时间：{{ job.finished_at ? formatDateTime(job.finished_at) : '进行中' }}</span>
          </div>

          <div class="job-items">
            <div v-for="item in job.items" :key="item.instance_id" class="job-item-row">
              <div class="job-item-head">
                <div class="job-item-name">
                  <strong>{{ item.instance_name }}</strong>
                  <span class="job-item-node">（{{ item.node_name }}）</span>
                  <span class="mono job-item-ver">
                    {{ item.from_version || '未知' }} → v{{ job.target_version }}
                  </span>
                </div>
                <StatusBadge kind="upgrade" :value="item.status" />
              </div>

              <NProgress
                type="line"
                :percentage="UPGRADE_ITEM_STEP_PERCENT[item.status]"
                :status="progressStatus(item)"
                :processing="
                  item.status === 'downloading' ||
                    item.status === 'verifying' ||
                    item.status === 'switching' ||
                    item.status === 'checking'
                "
                :show-indicator="false"
                :height="6"
              />

              <div class="job-item-desc">
                {{ UPGRADE_ITEM_DESC[item.status] }}
              </div>

              <NAlert
                v-if="item.status === 'rolled_back'"
                type="warning"
                :show-icon="true"
                class="job-item-alert"
              >
                <template #icon>
                  <NIcon :component="RotateCcw" />
                </template>
                <div>
                  <strong>已自动回退至 {{ item.from_version || '原版本' }}：</strong>
                  <span>{{ item.error_message || '新版本校验或健康检查未通过，旧配置与隧道已恢复。' }}</span>
                  <span v-if="item.error_code" class="mono err-code">（{{ item.error_code }}）</span>
                </div>
              </NAlert>

              <NAlert
                v-else-if="item.status === 'failed' || item.error_message || item.error_code"
                type="error"
                class="job-item-alert"
              >
                <div>
                  <span>{{ item.error_message || '版本切换失败' }}</span>
                  <span v-if="item.error_code" class="mono err-code">（{{ item.error_code }}）</span>
                </div>
              </NAlert>
            </div>
          </div>
        </NCard>
      </div>
    </NSpin>

    <div v-if="total > pageSize" class="jobs-pagination">
      <NPagination
        :page="page"
        :page-size="pageSize"
        :item-count="total"
        :simple="isMobile"
        @update:page="(p) => { page = p; void fetchJobs() }"
      />
    </div>
  </div>
</template>

<style scoped>
.jobs-panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.jobs-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.jobs-summary {
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.jobs-list {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.job-card-focus {
  border-color: var(--zfrp-accent);
}

.job-header {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px 12px;
}

.job-title-left,
.job-title-right {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.job-target {
  font-size: 14px;
  font-weight: 600;
}

.job-id {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.job-times {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 16px;
  margin-bottom: 10px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.job-items {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.job-item-row {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 10px 12px;
  border: 1px solid var(--zfrp-border);
  border-radius: 6px;
  background-color: var(--zfrp-surface-muted);
}

.job-item-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.job-item-name {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 8px;
  font-size: 13.5px;
}

.job-item-node,
.job-item-ver {
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

.job-item-desc {
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

.job-item-alert {
  margin-top: 2px;
}

.err-code {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.jobs-pagination {
  display: flex;
  justify-content: flex-end;
}
</style>
