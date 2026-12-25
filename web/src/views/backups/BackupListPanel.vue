<script setup lang="ts">
import { AlertTriangle, Download, Plus, RefreshCw, Trash2 } from 'lucide-vue-next'
import { NAlert, NButton, NIcon, NTag, useMessage, type DataTableColumns } from 'naive-ui'
import { computed, h, onMounted, onUnmounted, ref, watch } from 'vue'
import { api, unwrap } from '@/api/client'
import { ConfirmDialog, ErrorAlert, ResponsiveTable, StatusBadge } from '@/components'
import { formatBytes, formatDateTime } from '@/utils/format'
import { getBackupDownloadUrl, TRIGGER_META, type BackupItem } from './backupApi'

const emit = defineEmits<{
  create: []
  inventoryChanged: []
}>()

const message = useMessage()

const loading = ref(false)
const loadError = ref<unknown>(null)
const items = ref<BackupItem[]>([])
const page = ref(1)
const pageSize = ref(20)
const total = ref(0)

const deleteTarget = ref<BackupItem | null>(null)
const showDeleteDialog = ref(false)
const deleteIsLastAvailable = ref(false)
const checkingLastBackup = ref(false)
const deleting = ref(false)
const deleteError = ref<unknown>(null)

let runningPollTimer: ReturnType<typeof setInterval> | null = null

const hasRunningBackup = computed(() => items.value.some((item) => item.status === 'running'))

function syncRunningPolling() {
  if (hasRunningBackup.value) {
    if (runningPollTimer === null) {
      runningPollTimer = setInterval(() => {
        void fetchBackups({ silent: true })
      }, 3000)
    }
  } else if (runningPollTimer !== null) {
    clearInterval(runningPollTimer)
    runningPollTimer = null
  }
}

watch(hasRunningBackup, () => {
  syncRunningPolling()
})

async function fetchBackups(options?: { silent?: boolean }) {
  if (!options?.silent) {
    loading.value = true
  }
  loadError.value = null
  try {
    const res = await unwrap(
      api.GET('/backups', {
        params: {
          query: {
            page: page.value,
            page_size: pageSize.value,
          },
        },
      }),
    )
    items.value = res.items
    page.value = res.page
    pageSize.value = res.page_size
    total.value = res.total
  } catch (err) {
    loadError.value = err
  } finally {
    if (!options?.silent) {
      loading.value = false
    }
  }
}

async function checkIsLastAvailableBackup(target: BackupItem): Promise<boolean> {
  if (target.status !== 'succeeded') return false

  const localSucceeded = items.value.filter((item) => item.status === 'succeeded').length
  if (localSucceeded > 1) return false

  // 当前页不足以涵盖全部记录时，额外检查第一页最多 100 条以确认全局可用备份数
  if (total.value > items.value.length) {
    try {
      const checkPage = await unwrap(
        api.GET('/backups', {
          params: {
            query: { page: 1, page_size: 100 },
          },
        }),
      )
      const totalSucceeded = checkPage.items.filter((item) => item.status === 'succeeded').length
      if (totalSucceeded > 1) return false
      if (checkPage.total > checkPage.items.length) {
        // 超过 100 条记录且前 100 条里仅此 1 份，仍可能存在更旧页，无法完全确定时也按保守强提醒处理
        return totalSucceeded <= 1
      }
      return totalSucceeded === 1
    } catch {
      // 查询失败时保守按最后一份强提醒处理
      return true
    }
  }

  return localSucceeded === 1
}

async function openDeleteConfirm(row: BackupItem) {
  if (row.status === 'running' || checkingLastBackup.value) return
  deleteTarget.value = row
  deleteError.value = null
  checkingLastBackup.value = true
  try {
    deleteIsLastAvailable.value = await checkIsLastAvailableBackup(row)
    showDeleteDialog.value = true
  } finally {
    checkingLastBackup.value = false
  }
}

async function confirmDelete() {
  if (!deleteTarget.value) return
  deleting.value = true
  deleteError.value = null
  try {
    await unwrap(
      api.DELETE('/backups/{id}', {
        params: { path: { id: deleteTarget.value.id } },
      }),
    )
    showDeleteDialog.value = false
    deleteTarget.value = null
    message.success('备份已删除')
    if (items.value.length <= 1 && page.value > 1) {
      page.value -= 1
    }
    await fetchBackups()
    emit('inventoryChanged')
  } catch (err) {
    deleteError.value = err
  } finally {
    deleting.value = false
  }
}

function formatBackupSize(row: BackupItem): string {
  if (row.status !== 'succeeded' && row.size_bytes <= 0) return '—'
  return formatBytes(row.size_bytes)
}

function formatUnavailableReason(row: BackupItem): string {
  if (row.error) return row.error
  if (row.status === 'running') return '备份生成中，完成后可下载'
  if (row.status === 'failed') return '备份未完成或生成失败'
  return '—'
}

const columns: DataTableColumns<BackupItem> = [
  {
    title: '类型',
    key: 'trigger',
    width: 96,
    render: (row) => {
      const meta = TRIGGER_META[row.trigger] ?? { label: row.trigger, tagType: 'default' as const }
      return h(NTag, { size: 'small', type: meta.tagType, bordered: true }, { default: () => meta.label })
    },
  },
  {
    title: '文件名与版本',
    key: 'file_name',
    minWidth: 210,
    ellipsis: { tooltip: true },
    render: (row) =>
      h('div', { class: 'backup-file-cell' }, [
        h('span', { class: 'mono backup-filename' }, row.file_name),
        row.app_version ? h('span', { class: 'backup-version mono' }, `v${row.app_version}`) : null,
      ]),
  },
  {
    title: '创建时间',
    key: 'created_at',
    width: 176,
    render: (row) => formatDateTime(row.created_at),
  },
  {
    title: '大小',
    key: 'size_bytes',
    width: 100,
    render: (row) => h('span', { class: 'mono' }, formatBackupSize(row)),
  },
  {
    title: '状态',
    key: 'status',
    width: 104,
    render: (row) => h(StatusBadge, { kind: 'backup', value: row.status }),
  },
  {
    title: '不可用原因',
    key: 'error',
    minWidth: 180,
    render: (row) =>
      row.status === 'succeeded' && !row.error
        ? h('span', { class: 'muted-text' }, '—')
        : h(
            'span',
            { class: row.status === 'failed' ? 'error-reason-text' : 'muted-text' },
            formatUnavailableReason(row),
          ),
  },
  {
    title: '操作',
    key: 'actions',
    width: 168,
    render: (row) =>
      h('div', { class: 'row-actions' }, [
        h(
          NButton,
          {
            size: 'small',
            secondary: true,
            tag: row.status === 'succeeded' ? 'a' : 'button',
            href: row.status === 'succeeded' ? getBackupDownloadUrl(row.id) : undefined,
            download: row.status === 'succeeded' ? row.file_name : undefined,
            disabled: row.status !== 'succeeded',
          },
          {
            icon: () => h(NIcon, { component: Download }),
            default: () => '下载',
          },
        ),
        h(
          NButton,
          {
            size: 'small',
            type: 'error',
            quaternary: true,
            disabled: row.status === 'running' || checkingLastBackup.value,
            onClick: () => openDeleteConfirm(row),
          },
          {
            icon: () => h(NIcon, { component: Trash2 }),
            default: () => '删除',
          },
        ),
      ]),
  },
]

function handlePageChange(nextPage: number) {
  page.value = nextPage
  void fetchBackups()
}

function handlePageSizeChange(nextSize: number) {
  pageSize.value = nextSize
  page.value = 1
  void fetchBackups()
}

onMounted(() => {
  void fetchBackups()
})

onUnmounted(() => {
  if (runningPollTimer !== null) {
    clearInterval(runningPollTimer)
    runningPollTimer = null
  }
})

defineExpose({
  refresh: () => fetchBackups(),
})
</script>

<template>
  <div class="backup-list-panel">
    <ErrorAlert :error="loadError" retryable @retry="fetchBackups" />

    <ResponsiveTable
      :columns="columns"
      :data="items"
      :row-key="(row) => row.id"
      :loading="loading"
      :scroll-x="1040"
      :pagination="{ page, pageSize, total }"
      empty-title="暂无备份记录"
      empty-description="点击“立即备份”创建第一份加密备份，或在“定时备份”中配置自动策略。"
      @update:page="handlePageChange"
      @update:page-size="handlePageSizeChange"
    >
      <template #toolbar>
        <span class="list-summary">共 {{ total }} 条备份记录</span>
        <div class="list-toolbar-actions">
          <NButton size="small" :loading="loading" @click="fetchBackups()">
            <template #icon>
              <NIcon :component="RefreshCw" />
            </template>
            刷新
          </NButton>
          <NButton size="small" type="primary" @click="emit('create')">
            <template #icon>
              <NIcon :component="Plus" />
            </template>
            立即备份
          </NButton>
        </div>
      </template>

      <template #card="{ item }">
        <div class="backup-card-body">
          <div class="backup-card-head">
            <div class="backup-card-tags">
              <NTag
                size="small"
                :type="(TRIGGER_META[item.trigger] ?? { tagType: 'default' }).tagType"
                bordered
              >
                {{ (TRIGGER_META[item.trigger] ?? { label: item.trigger }).label }}
              </NTag>
              <StatusBadge kind="backup" :value="item.status" />
            </div>
            <span v-if="item.app_version" class="mono backup-card-ver">v{{ item.app_version }}</span>
          </div>

          <p class="mono backup-card-filename">{{ item.file_name }}</p>

          <dl class="backup-card-meta">
            <div class="backup-card-row">
              <dt>创建时间</dt>
              <dd>{{ formatDateTime(item.created_at) }}</dd>
            </div>
            <div class="backup-card-row">
              <dt>文件大小</dt>
              <dd class="mono">{{ formatBackupSize(item) }}</dd>
            </div>
            <div v-if="item.status !== 'succeeded' || item.error" class="backup-card-row">
              <dt>不可用原因</dt>
              <dd :class="item.status === 'failed' ? 'error-reason-text' : 'muted-text'">
                {{ formatUnavailableReason(item) }}
              </dd>
            </div>
          </dl>
        </div>
      </template>

      <template #card-actions="{ item }">
        <NButton
          size="small"
          secondary
          :tag="item.status === 'succeeded' ? 'a' : 'button'"
          :href="item.status === 'succeeded' ? getBackupDownloadUrl(item.id) : undefined"
          :download="item.status === 'succeeded' ? item.file_name : undefined"
          :disabled="item.status !== 'succeeded'"
        >
          <template #icon>
            <NIcon :component="Download" />
          </template>
          下载
        </NButton>
        <NButton
          size="small"
          type="error"
          secondary
          :disabled="item.status === 'running' || checkingLastBackup"
          @click="openDeleteConfirm(item)"
        >
          <template #icon>
            <NIcon :component="Trash2" />
          </template>
          删除
        </NButton>
      </template>
    </ResponsiveTable>

    <ConfirmDialog
      v-model:show="showDeleteDialog"
      :title="deleteIsLastAvailable ? '确认删除最后一份可用备份' : '确认删除备份'"
      :description="
        deleteTarget
          ? `确定要永久删除备份文件 ${deleteTarget.file_name}（创建于 ${formatDateTime(deleteTarget.created_at)}）吗？此操作不可撤销。`
          : ''
      "
      confirm-text="确认删除"
      danger
      :loading="deleting"
      :error="deleteError"
      :require-input="deleteIsLastAvailable ? '确认删除' : undefined"
      :require-input-hint="
        deleteIsLastAvailable ? '为防止误删最后一份可用备份，请输入“确认删除”以继续：' : undefined
      "
      @confirm="confirmDelete"
    >
      <NAlert v-if="deleteIsLastAvailable" type="error" title="高风险提醒：最后一份可用备份">
        <template #icon>
          <NIcon :component="AlertTriangle" />
        </template>
        这是当前面板中<strong>最后一份状态为成功的可用备份</strong>。删除后若遇到数据库损坏或误操作，您将没有任何本地可用备份可用于恢复。
      </NAlert>
    </ConfirmDialog>
  </div>
</template>

<style scoped>
.backup-list-panel {
  display: flex;
  flex-direction: column;
  gap: 8px;
  min-width: 0;
}

.list-summary {
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.list-toolbar-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.backup-file-cell {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}

.backup-filename {
  overflow-wrap: anywhere;
}

.backup-version {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.row-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.muted-text {
  color: var(--zfrp-text-muted);
}

.error-reason-text {
  color: var(--zfrp-danger);
  overflow-wrap: anywhere;
}

.backup-card-body {
  display: flex;
  flex-direction: column;
  gap: 8px;
  min-width: 0;
}

.backup-card-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-wrap: wrap;
}

.backup-card-tags {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}

.backup-card-ver {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.backup-card-filename {
  margin: 0;
  font-size: 13px;
  font-weight: 600;
  overflow-wrap: anywhere;
}

.backup-card-meta {
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.backup-card-row {
  display: flex;
  justify-content: space-between;
  align-items: baseline;
  gap: 10px;
  font-size: 13px;
}

.backup-card-row dt {
  color: var(--zfrp-text-muted);
  flex-shrink: 0;
}

.backup-card-row dd {
  margin: 0;
  text-align: right;
  overflow-wrap: anywhere;
}
</style>
