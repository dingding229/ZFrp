<script setup lang="ts">
import { AlertTriangle, Download, Plus, RefreshCw, Trash2 } from 'lucide-vue-next'
import { NAlert, NButton, NIcon, NTag, useMessage, type DataTableColumns } from 'naive-ui'
import { computed, h, onMounted, onUnmounted, ref, watch } from 'vue'
import { api, unwrap } from '@/api/client'
import { ConfirmDialog, ErrorAlert, ResponsiveTable, StatusBadge } from '@/components'
import { formatBytes, formatDateTime } from '@/utils/format'
import {
  describeBackupError,
  getBackupDownloadUrl,
  TRIGGER_META,
  type BackupItem,
} from './backupApi'

const emit = defineEmits<{
  create: []
}>()

const message = useMessage()

const loading = ref(false)
const loadError = ref<unknown>(null)
const reloadingFromRestore = ref(false)
const items = ref<BackupItem[]>([])
const page = ref(1)
const pageSize = ref(20)
const total = ref(0)

const deleteTarget = ref<BackupItem | null>(null)
const showDeleteDialog = ref(false)
const deleting = ref(false)
const deleteError = ref<unknown>(null)

let runningPollTimer: ReturnType<typeof setInterval> | null = null

const hasRunningBackup = computed(() => items.value.some((item) => item.status === 'running'))

// 仅作补充提醒，不再作为是否放行删除的判断依据；每次永久删除均要求输入确认文字
const showSingleVisibleSucceededReminder = computed(() => {
  if (!deleteTarget.value || deleteTarget.value.status !== 'succeeded') return false
  const visibleSucceeded = items.value.filter((item) => item.status === 'succeeded').length
  return total.value <= items.value.length && visibleSucceeded <= 1
})

const isStaleList = computed(
  () => loadError.value !== null || (loading.value && reloadingFromRestore.value),
)

const staleListMessage = computed(() => {
  if (loadError.value !== null) {
    return items.value.length > 0
      ? '重新加载备份列表失败，下方当前显示的是之前缓存的记录，列表可能不是最新，请点击重试刷新。'
      : '未能从服务器获取最新备份列表，无法确认最新状态，请点击重试刷新。'
  }
  return '正在从服务器重新加载第 1 页最新备份列表，当前显示的是先前缓存的数据，列表可能不是最新…'
})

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

async function fetchBackups(options?: {
  silent?: boolean
  resetPage?: boolean
  fromRestore?: boolean
}) {
  if (options?.resetPage) {
    page.value = 1
  }
  if (!options?.silent) {
    loading.value = true
    reloadingFromRestore.value = Boolean(options?.fromRestore)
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
      reloadingFromRestore.value = false
    }
  }
}

function openDeleteConfirm(row: BackupItem) {
  if (row.status === 'running') return
  deleteTarget.value = row
  deleteError.value = null
  showDeleteDialog.value = true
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

function canAttemptDownload(row: BackupItem): boolean {
  return row.status !== 'running'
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
    title: '不可用原因 / 下载说明',
    key: 'error',
    minWidth: 220,
    render: (row) => {
      const desc = describeBackupError(row)
      if (row.status === 'succeeded' && !row.error) {
        return h('span', { class: 'muted-text' }, '—')
      }
      return h('div', { class: 'backup-reason-cell' }, [
        h(
          'span',
          { class: row.status === 'failed' ? 'error-reason-text' : 'muted-text' },
          desc.text,
        ),
        desc.downloadHint
          ? h('span', { class: 'download-hint-text' }, desc.downloadHint)
          : null,
      ])
    },
  },
  {
    title: '操作',
    key: 'actions',
    width: 168,
    render: (row) => {
      const downloadable = canAttemptDownload(row)
      return h('div', { class: 'row-actions' }, [
        h(
          NButton,
          {
            size: 'small',
            secondary: true,
            tag: downloadable ? 'a' : 'button',
            href: downloadable ? getBackupDownloadUrl(row.id) : undefined,
            download: downloadable ? row.file_name : undefined,
            disabled: !downloadable,
            title: describeBackupError(row).downloadHint || '下载加密备份文件',
          },
          {
            icon: () => h(NIcon, { component: Download, 'aria-hidden': 'true' }),
            default: () => '下载',
          },
        ),
        h(
          NButton,
          {
            size: 'small',
            type: 'error',
            quaternary: true,
            disabled: row.status === 'running',
            onClick: () => openDeleteConfirm(row),
          },
          {
            icon: () => h(NIcon, { component: Trash2, 'aria-hidden': 'true' }),
            default: () => '删除',
          },
        ),
      ])
    },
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
  refresh: (options?: { resetPage?: boolean; fromRestore?: boolean }) => fetchBackups(options),
})
</script>

<template>
  <div class="backup-list-panel">
    <NAlert
      v-if="isStaleList"
      type="warning"
      title="列表可能不是最新"
      class="list-stale-alert"
    >
      {{ staleListMessage }}
    </NAlert>

    <ErrorAlert :error="loadError" retryable @retry="fetchBackups" />

    <NAlert type="info" class="list-sensitive-notice">
      备份文件包含数据库快照及面板主密钥等敏感数据，下载后请妥善保管并加密存放。
    </NAlert>

    <ResponsiveTable
      :columns="columns"
      :data="items"
      :row-key="(row) => row.id"
      :loading="loading"
      :scroll-x="1100"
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
              <NIcon :component="RefreshCw" aria-hidden="true" />
            </template>
            刷新
          </NButton>
          <NButton size="small" type="primary" @click="emit('create')">
            <template #icon>
              <NIcon :component="Plus" aria-hidden="true" />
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
                {{ describeBackupError(item).text }}
              </dd>
            </div>
            <div v-if="describeBackupError(item).downloadHint" class="backup-card-row">
              <dt>下载说明</dt>
              <dd class="muted-text">{{ describeBackupError(item).downloadHint }}</dd>
            </div>
          </dl>
        </div>
      </template>

      <template #card-actions="{ item }">
        <NButton
          size="small"
          secondary
          :tag="canAttemptDownload(item) ? 'a' : 'button'"
          :href="canAttemptDownload(item) ? getBackupDownloadUrl(item.id) : undefined"
          :download="canAttemptDownload(item) ? item.file_name : undefined"
          :disabled="!canAttemptDownload(item)"
        >
          <template #icon>
            <NIcon :component="Download" aria-hidden="true" />
          </template>
          下载
        </NButton>
        <NButton
          size="small"
          type="error"
          secondary
          :disabled="item.status === 'running'"
          @click="openDeleteConfirm(item)"
        >
          <template #icon>
            <NIcon :component="Trash2" aria-hidden="true" />
          </template>
          删除
        </NButton>
      </template>
    </ResponsiveTable>

    <ConfirmDialog
      v-model:show="showDeleteDialog"
      title="确认永久删除备份"
      :description="
        deleteTarget
          ? `确定要永久删除备份文件 ${deleteTarget.file_name}（创建于 ${formatDateTime(deleteTarget.created_at)}）吗？此操作将删除服务器磁盘上的归档文件且不可撤销。`
          : ''
      "
      confirm-text="确认删除"
      danger
      :loading="deleting"
      :error="deleteError"
      require-input="确认删除"
      require-input-hint="为防止误删不可恢复的备份归档，请输入“确认删除”以继续："
      @confirm="confirmDelete"
    >
      <NAlert
        v-if="showSingleVisibleSucceededReminder"
        type="warning"
        title="额外提醒：当前列表仅见此一份成功备份"
      >
        <template #icon>
          <NIcon :component="AlertTriangle" aria-hidden="true" />
        </template>
        当前列表中仅此一份状态为成功的备份。删除前请确认您已将所需备份下载保存到离线位置。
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

.backup-reason-cell {
  display: flex;
  flex-direction: column;
  gap: 3px;
  min-width: 0;
}

.download-hint-text {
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
